package ghemu

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type app struct {
	id        int64
	slug      string
	name      string
	clientID  string
	secret    string
	pub       *rsa.PublicKey
	perms     Permissions
	bot       *user
	owner     *user
	createdAt time.Time

	hookURL    string
	hookSecret string
	hookID     int64
	events     []string // nil: every event ghemu sends
	deliveries []*hookDelivery

	callbackURL   string
	setupURL      string
	setupOnUpdate bool
	installs      map[int64]*installation  // the App's installations, by id
	auths         map[string]*user         // users who authorized the App, by lower-case login
	codes         map[string]*oauthCode    // OAuth codes not exchanged yet
	refresh       map[string]*refreshToken // refresh tokens not used yet
}

type installation struct {
	id        int64
	app       *app
	account   *user
	repos     []string // lower-case repo names; nil means all of the account's repos
	perms     Permissions
	createdAt time.Time
}

func (in *installation) covers(r *repo) bool {
	if !strings.EqualFold(r.owner.login, in.account.login) {
		return false
	}
	if in.repos == nil {
		return true
	}
	for _, n := range in.repos {
		if n == strings.ToLower(r.name) {
			return true
		}
	}
	return false
}

type tokenKind int

const (
	installationToken tokenKind = iota
	workflowToken
	personalToken
	userToken // a GitHub App user-to-server token (ghu_)
)

type token struct {
	value   string
	kind    tokenKind
	expires time.Time // zero: never
	// revokeAt is when the ExpireToken fault makes the token stop working
	// before expires; zero: never.
	revokeAt time.Time
	user     *user // who the token acts as
	perms    Permissions
	install  *installation
	repos    map[string]bool // lower-case full names; nil means no limit beyond the installation
	runID    int64
	app      *app // a user token's App
}

func (t *token) canSee(r *repo) bool {
	if t.kind == userToken {
		return t.installFor(r) != nil && userRole(t.user, r) != ""
	}
	if t.install != nil && !t.install.covers(r) {
		return false
	}
	if t.repos != nil && !t.repos[strings.ToLower(r.fullName())] {
		return false
	}
	return true
}

// AppOptions describe a GitHub App.
type AppOptions struct {
	// Slug names the App; its bot user is "<slug>[bot]". Default "sofa".
	Slug string
	// Permissions default to DefaultAppPermissions.
	Permissions Permissions
	// PrivateKeyPEM is the App's key (PKCS#1 or PKCS#8). Empty means a new
	// 2048-bit key.
	PrivateKeyPEM []byte
	// WebhookURL, if set, gets the events of the repos the App is installed
	// on, POSTed as GitHub does, signed with WebhookSecret.
	WebhookURL    string
	WebhookSecret string
	// ClientID is the App's OAuth client ID. Empty means a new random one.
	ClientID string
	// ClientSecret is the App's OAuth client secret. Empty means a new
	// random one.
	ClientSecret string
	// CallbackURL is where GET /login/oauth/authorize sends the user back
	// with a code. SetupURL is where installing the App sends them, with
	// installation_id and setup_action=install; with SetupOnUpdate, changing
	// an installation's repos does too, with setup_action=update.
	CallbackURL   string
	SetupURL      string
	SetupOnUpdate bool
	// Events are the events the App subscribes to, such as "issues" and
	// "check_suite". Nil means every event ghemu sends. installation and
	// installation_repositories always go to the App.
	Events []string
}

// App is a created App: what Sofa is configured with.
type App struct {
	ID       int64
	Slug     string
	ClientID string
	// ClientSecret is the App's OAuth client secret.
	ClientSecret string
	// PrivateKeyPEM is the App's private key, PKCS#1, as GitHub hands it out.
	PrivateKeyPEM []byte
}

// CreateApp registers a GitHub App.
func (e *Emulator) CreateApp(opts AppOptions) (App, error) {
	if opts.Slug == "" {
		opts.Slug = "sofa"
	}
	if opts.Permissions == nil {
		opts.Permissions = DefaultAppPermissions()
	}
	keyPEM := opts.PrivateKeyPEM
	var pub *rsa.PublicKey
	if len(keyPEM) == 0 {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return App{}, err
		}
		keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
		pub = &key.PublicKey
	} else {
		key, err := ParsePrivateKey(keyPEM)
		if err != nil {
			return App{}, err
		}
		pub = &key.PublicKey
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, a := range e.apps {
		if a.slug == opts.Slug {
			return App{}, fmt.Errorf("ghemu: an App %q exists", opts.Slug)
		}
	}
	a := &app{
		id:         e.newID(),
		slug:       opts.Slug,
		name:       opts.Slug,
		pub:        pub,
		perms:      opts.Permissions.clone(),
		bot:        e.ensureUser(opts.Slug+"[bot]", "Bot"),
		createdAt:  e.clock.Now(),
		hookURL:    opts.WebhookURL,
		hookSecret: opts.WebhookSecret,
		events:     slices.Clone(opts.Events),

		callbackURL:   opts.CallbackURL,
		setupURL:      opts.SetupURL,
		setupOnUpdate: opts.SetupOnUpdate,
		installs:      map[int64]*installation{},
		auths:         map[string]*user{},
		codes:         map[string]*oauthCode{},
		refresh:       map[string]*refreshToken{},
	}
	if a.hookURL != "" {
		a.hookID = e.newID()
	}
	a.clientID = "Iv1." + e.randString(16)
	if opts.ClientID != "" {
		a.clientID = opts.ClientID
	}
	for _, x := range e.apps {
		if x.clientID == a.clientID {
			return App{}, fmt.Errorf("ghemu: an App has client ID %q", a.clientID)
		}
	}
	a.secret = opts.ClientSecret
	if a.secret == "" {
		a.secret = e.randString(40)
	}
	e.apps[a.id] = a
	return App{ID: a.id, Slug: a.slug, ClientID: a.clientID, ClientSecret: a.secret, PrivateKeyPEM: keyPEM}, nil
}

// ParsePrivateKey reads an RSA private key in PEM, PKCS#1 or PKCS#8.
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	b, _ := pem.Decode(pemBytes)
	if b == nil {
		return nil, fmt.Errorf("ghemu: no PEM block in private key")
	}
	if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("ghemu: private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("ghemu: private key is not RSA")
	}
	return rk, nil
}

// Install installs an App on an account (user or organization), for the
// named repos of that account, or for all of them when none are named. It
// returns the installation id.
func (e *Emulator) Install(appID int64, account string, repos ...string) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.apps[appID]
	if a == nil {
		return 0, fmt.Errorf("ghemu: no App %d", appID)
	}
	acct := e.users[strings.ToLower(account)]
	if acct == nil {
		return 0, fmt.Errorf("ghemu: no account %q", account)
	}
	for _, in := range e.installs {
		if in.app == a && in.account == acct {
			return 0, fmt.Errorf("ghemu: App %d is already installed on %s", appID, account)
		}
	}
	in := &installation{id: e.newID(), app: a, account: acct, perms: a.perms.clone(), createdAt: e.clock.Now()}
	if len(repos) > 0 {
		in.repos = []string{}
		for _, r := range repos {
			in.repos = append(in.repos, strings.ToLower(r))
		}
	}
	e.installs[in.id] = in
	a.installs[in.id] = in
	e.installationEvent(in, "created", e.installedRepos(in))
	return in.id, nil
}

// installedRepos returns the repos an installation covers, oldest first.
// e.mu must be held.
func (e *Emulator) installedRepos(in *installation) []*repo {
	var out []*repo
	for _, r := range e.repos {
		if in.covers(r) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func installedRepoJSON(rs []*repo) []any {
	out := []any{}
	for _, r := range rs {
		out = append(out, obj{"id": r.id, "node_id": nodeID("R", r.id), "name": r.name, "full_name": r.fullName(), "private": r.private})
	}
	return out
}

// installationEvent sends installation.created or deleted to the App. Like
// installation_repositories, it goes only to the App's webhook. e.mu must
// be held.
func (e *Emulator) installationEvent(in *installation, action string, repos []*repo) {
	e.deliverApp(in, "installation", action, obj{"repositories": installedRepoJSON(repos)})
}

// reposEvent sends installation_repositories.added or removed to the App.
// e.mu must be held.
func (e *Emulator) reposEvent(in *installation, action string, repos []*repo) {
	added, removed := []any{}, []any{}
	if action == "added" {
		added = installedRepoJSON(repos)
	} else {
		removed = installedRepoJSON(repos)
	}
	sel := "all"
	if in.repos != nil {
		sel = "selected"
	}
	e.deliverApp(in, "installation_repositories", action, obj{"repository_selection": sel, "repositories_added": added, "repositories_removed": removed})
}

func (e *Emulator) deliverApp(in *installation, event, action string, p obj) {
	p["action"] = action
	p["installation"] = e.installationJSON(in)
	p["requester"] = nil
	p["sender"] = e.userJSON(in.account)
	b, err := json.Marshal(p)
	if err != nil {
		panic(fmt.Sprintf("ghemu: marshal payload: %v", err))
	}
	e.deliver(in, 0, event, action, b)
}

// Uninstall removes an installation, as uninstalling the App does: its
// tokens stop working and the App gets installation.deleted.
func (e *Emulator) Uninstall(installationID int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	in := e.installs[installationID]
	if in == nil {
		return fmt.Errorf("ghemu: no installation %d", installationID)
	}
	repos := e.installedRepos(in)
	delete(e.installs, installationID)
	delete(in.app.installs, installationID)
	now := e.clock.Now()
	for _, t := range e.tokens {
		if t.install == in {
			t.expires = now
		}
	}
	e.installationEvent(in, "deleted", repos)
	return nil
}

// SetInstallationRepos changes the repos of an installation: the named
// repos of its account, or all of them when none are named. The App gets
// installation_repositories.added and removed for what changed.
func (e *Emulator) SetInstallationRepos(installationID int64, repos ...string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	in := e.installs[installationID]
	if in == nil {
		return fmt.Errorf("ghemu: no installation %d", installationID)
	}
	var names []string
	for _, n := range repos {
		n = strings.ToLower(n)
		if e.repoFor(in.account.login, n) == nil {
			return fmt.Errorf("ghemu: no repo %s/%s", in.account.login, n)
		}
		names = append(names, n)
	}
	before := e.installedRepos(in)
	if len(names) == 0 {
		in.repos = nil
	} else {
		in.repos = names
	}
	after := e.installedRepos(in)
	if added := missing(after, before); len(added) > 0 {
		e.reposEvent(in, "added", added)
	}
	if removed := missing(before, after); len(removed) > 0 {
		e.reposEvent(in, "removed", removed)
	}
	return nil
}

// missing returns the repos of a that are not in b.
func missing(a, b []*repo) []*repo {
	var out []*repo
	for _, r := range a {
		if !slices.Contains(b, r) {
			out = append(out, r)
		}
	}
	return out
}

// repoCreated adds a new repo to the installations of all its owner's
// repos, as GitHub does, telling their Apps. e.mu must be held.
func (e *Emulator) repoCreated(r *repo) {
	for _, id := range sortedInstallIDs(e.installs) {
		if in := e.installs[id]; in.repos == nil && in.covers(r) {
			e.reposEvent(in, "added", []*repo{r})
		}
	}
}

// InstallationToken mints an installation token, as POST
// /app/installations/{id}/access_tokens does.
func (e *Emulator) InstallationToken(installationID int64) (string, time.Time, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	in := e.installs[installationID]
	if in == nil {
		return "", time.Time{}, fmt.Errorf("ghemu: no installation %d", installationID)
	}
	t := e.mintInstallationToken(in, nil, in.perms)
	return t.value, t.expires, nil
}

func (e *Emulator) mintInstallationToken(in *installation, repos map[string]bool, perms Permissions) *token {
	ttl := e.opts.TokenTTL
	if ttl == 0 {
		ttl = time.Hour
	}
	t := &token{
		value:   "ghs_" + e.randString(36),
		kind:    installationToken,
		expires: e.clock.Now().Add(ttl).Truncate(time.Second),
		user:    in.app.bot,
		perms:   perms,
		install: in,
		repos:   repos,
	}
	e.tokens[t.value] = t
	e.maybeExpireEarly(t)
	return t
}

// WorkflowToken mints a GITHUB_TOKEN for a run in repo ("owner/name"): it
// acts as github-actions[bot], sees only that repo, has
// DefaultWorkflowPermissions (or perms), and lasts until the job would time
// out (24 hours). The tokens of jobs ghemu runs end with their job.
func (e *Emulator) WorkflowToken(repo string, runID int64, perms Permissions) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return "", fmt.Errorf("ghemu: no repo %q", repo)
	}
	return e.mintWorkflowToken(r, runID, perms).value, nil
}

func (e *Emulator) mintWorkflowToken(r *repo, runID int64, perms Permissions) *token {
	if perms == nil {
		perms = DefaultWorkflowPermissions()
	}
	t := &token{
		value:   "ghs_" + e.randString(36),
		kind:    workflowToken,
		expires: e.clock.Now().Add(24 * time.Hour).Truncate(time.Second),
		user:    e.users["github-actions[bot]"],
		perms:   perms.clone(),
		repos:   map[string]bool{strings.ToLower(r.fullName()): true},
		runID:   runID,
	}
	e.tokens[t.value] = t
	e.maybeExpireEarly(t)
	return t
}

// PersonalToken returns a personal access token for login, creating the
// user if needed. It sees every repo and has every permission, workflows
// included, like a developer's SOFA_GITHUB_TOKEN. value names the token;
// empty means a new random one.
func (e *Emulator) PersonalToken(login, value string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if value == "" {
		value = "ghp_" + e.randString(36)
	}
	e.tokens[value] = &token{value: value, kind: personalToken, user: e.ensureUser(login, "User"), perms: allPermissions()}
	return value
}

// ExpireToken makes a token expire now.
func (e *Emulator) ExpireToken(value string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t := e.tokens[value]; t != nil {
		t.expires = e.clock.Now().Add(-time.Second)
	}
}

// ---- request authentication ----

var errBadCredentials = &Error{Status: http.StatusUnauthorized, Message: "Bad credentials"}

// credential returns what the Authorization header carries, if anything.
func credential(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return ""
	}
	scheme, rest, _ := strings.Cut(h, " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(scheme) {
	case "bearer", "token":
		return rest
	case "basic":
		raw, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return ""
		}
		u, p, _ := strings.Cut(string(raw), ":")
		if p == "" {
			return u
		}
		return p
	}
	return ""
}

func looksLikeJWT(s string) bool {
	return strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2
}

// tokenFromRequest returns the request's token: nil without credentials, an
// error for unknown, expired or (for git) JWT credentials. e.mu must be held.
func (e *Emulator) tokenFromRequest(r *http.Request, git bool) (*token, *Error) {
	c := credential(r)
	if c == "" {
		return nil, nil
	}
	if looksLikeJWT(c) && git {
		return nil, errBadCredentials
	}
	t := e.tokens[c]
	if t == nil {
		return nil, errBadCredentials
	}
	if !t.expires.IsZero() && !e.clock.Now().Before(t.expires) {
		return nil, errBadCredentials
	}
	if !t.revokeAt.IsZero() && !e.clock.Now().Before(t.revokeAt) {
		return nil, errBadCredentials
	}
	return t, nil
}

func jwtError(msg string) *Error { return &Error{Status: http.StatusUnauthorized, Message: msg} }

// appFromJWT checks an App JWT as GitHub does: RS256, signed by the App
// named in iss, issued in the past, not expired, and expiring no more than
// ten minutes after it was issued. e.mu must be held.
func (e *Emulator) appFromJWT(raw string) (*app, *Error) {
	undecodable := jwtError("A JSON web token could not be decoded")
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, undecodable
	}
	dec := base64.RawURLEncoding
	hb, err1 := dec.DecodeString(parts[0])
	cb, err2 := dec.DecodeString(parts[1])
	sig, err3 := dec.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, undecodable
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	var claims struct {
		Iss json.RawMessage `json:"iss"`
		Iat *json.Number    `json:"iat"`
		Exp *json.Number    `json:"exp"`
	}
	if json.Unmarshal(hb, &hdr) != nil || json.Unmarshal(cb, &claims) != nil || hdr.Alg != "RS256" {
		return nil, undecodable
	}
	// iss is the App ID as a string or a number, or the App's client ID.
	var iss string
	if err := json.Unmarshal(claims.Iss, &iss); err != nil {
		var n json.Number
		if json.Unmarshal(claims.Iss, &n) != nil {
			return nil, jwtError("'Issuer' claim ('iss') must be an Integer")
		}
		iss = n.String()
	}
	var a *app
	if id, err := strconv.ParseInt(iss, 10, 64); err == nil {
		a = e.apps[id]
	} else {
		for _, x := range e.apps {
			if x.clientID == iss {
				a = x
			}
		}
	}
	if a == nil {
		return nil, jwtError("Integration not found")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(a.pub, crypto.SHA256, digest[:], sig) != nil {
		return nil, undecodable
	}
	if claims.Iat == nil {
		return nil, jwtError("'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued")
	}
	if claims.Exp == nil {
		return nil, jwtError("'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires")
	}
	iat, err1 := claims.Iat.Int64()
	exp, err2 := claims.Exp.Int64()
	if err1 != nil {
		return nil, jwtError("'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued")
	}
	if err2 != nil {
		return nil, jwtError("'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires")
	}
	now := e.clock.Now().Unix()
	if iat > now {
		return nil, jwtError("'Issued at' claim ('iat') must be an Integer representing the time that the assertion was issued")
	}
	if exp <= now {
		return nil, jwtError("'Expiration time' claim ('exp') must be a numeric value representing the future time at which the assertion expires")
	}
	if exp-iat > 600 {
		return nil, jwtError("'Expiration time' claim ('exp') is too far in the future")
	}
	return a, nil
}

// SignAppJWT makes an App JWT the way Sofa does: iat now−60 s, exp
// now+9 min. Tests use it to act as the App.
func SignAppJWT(appID int64, keyPEM []byte, now time.Time) (string, error) {
	return SignJWT(strconv.FormatInt(appID, 10), keyPEM, now.Add(-60*time.Second), now.Add(9*time.Minute))
}

// SignJWT makes an RS256 JWT with the given iss, iat and exp.
func SignJWT(iss string, keyPEM []byte, iat, exp time.Time) (string, error) {
	key, err := ParsePrivateKey(keyPEM)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	hdr := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	cl, _ := json.Marshal(map[string]any{"iss": iss, "iat": iat.Unix(), "exp": exp.Unix()})
	signing := hdr + "." + enc.EncodeToString(cl)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}
