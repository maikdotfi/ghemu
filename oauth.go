package ghemu

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GitHub App user authorization: the OAuth web flow that gives an App a
// user-to-server token (ghu_) and refresh token (ghr_), the pages that
// install and configure the App, and revoking an authorization. The OAuth
// security GitHub adds (consent beyond one click, PKCE, state checks) is not
// emulated: state is echoed back, and the web UI has no sign-in, so it acts
// as the user named by ?login=, remembered in a cookie, or else SignIn's.

const (
	userTokenTTL    = 8 * time.Hour
	refreshTokenTTL = 15897600 * time.Second // six months, as GitHub
	oauthCodeTTL    = 10 * time.Minute
)

type oauthCode struct {
	user        *user
	redirectURI string
	expires     time.Time
}

type refreshToken struct {
	user    *user
	expires time.Time
}

// userRole is u's role on r: its collaborator role, "read" on a public
// repo, or "" when u can't see r. Org membership is not modelled.
func userRole(u *user, r *repo) string {
	if role := r.collaborators[strings.ToLower(u.login)]; role != "" {
		return role
	}
	if !r.private {
		return "read"
	}
	return ""
}

// installFor returns the installation of a user token's App that covers r.
func (t *token) installFor(r *repo) *installation {
	for _, in := range t.app.installs {
		if in.covers(r) {
			return in
		}
	}
	return nil
}

// on returns the token as it acts on r. A user token there has its App
// installation's permissions, capped by the user's role on r: read access
// for read, write to issues and pull requests for triage, write for write
// and maintain, and everything for admin. Other tokens are unchanged.
func (t *token) on(r *repo) *token {
	if t.kind != userToken {
		return t
	}
	in := t.installFor(r)
	if in == nil {
		return t
	}
	lvl := collaboratorLevels[userRole(t.user, r)]
	x := *t
	x.perms = Permissions{}
	for k, v := range in.perms {
		switch {
		case lvl >= collaboratorLevels["admin"]:
		case lvl >= collaboratorLevels["write"] || (lvl >= collaboratorLevels["triage"] && (k == "issues" || k == "pull_requests")):
			if v == "admin" {
				v = "write"
			}
		default:
			v = "read"
		}
		x.perms[k] = v
	}
	return &x
}

// UserTokens are what an App gets for exchanging an OAuth code or a refresh
// token.
type UserTokens struct {
	// AccessToken is a ghu_ user-to-server token, lasting 8 hours.
	AccessToken string
	ExpiresAt   time.Time
	// RefreshToken is a ghr_ token that works once, for about six months.
	RefreshToken          string
	RefreshTokenExpiresAt time.Time
}

// mintUserTokens authorizes a for u and mints a token pair. e.mu must be
// held.
func (e *Emulator) mintUserTokens(a *app, u *user) UserTokens {
	a.auths[strings.ToLower(u.login)] = u
	now := e.clock.Now().Truncate(time.Second)
	t := &token{value: "ghu_" + e.randString(36), kind: userToken, expires: now.Add(userTokenTTL), user: u, perms: a.perms.clone(), app: a}
	e.tokens[t.value] = t
	e.maybeExpireEarly(t)
	rt := &refreshToken{user: u, expires: now.Add(refreshTokenTTL)}
	rv := "ghr_" + e.randString(76)
	a.refresh[rv] = rt
	return UserTokens{AccessToken: t.value, ExpiresAt: t.expires, RefreshToken: rv, RefreshTokenExpiresAt: rt.expires}
}

// appUser finds an App and a user (not an organization or bot). e.mu must
// be held.
func (e *Emulator) appUser(appID int64, login string) (*app, *user, error) {
	a := e.apps[appID]
	if a == nil {
		return nil, nil, fmt.Errorf("ghemu: no App %d", appID)
	}
	u := e.users[strings.ToLower(login)]
	if u == nil || u.typ != "User" {
		return nil, nil, fmt.Errorf("ghemu: no user %q", login)
	}
	return a, u, nil
}

// SignIn picks who the web UI's authorize and install pages act as when a
// request names nobody with ?login= and has no cookie from one that did.
func (e *Emulator) SignIn(login string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if u := e.users[strings.ToLower(login)]; u == nil || u.typ != "User" {
		return fmt.Errorf("ghemu: no user %q", login)
	}
	e.signedIn = login
	return nil
}

// Authorize records that login authorized the App, as clicking Authorize
// on GET /login/oauth/authorize does. The authorize page then sends login
// straight back to the App with a code.
func (e *Emulator) Authorize(appID int64, login string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, u, err := e.appUser(appID, login)
	if err != nil {
		return err
	}
	a.auths[strings.ToLower(u.login)] = u
	return nil
}

// UserToken authorizes the App for login and mints a user-to-server token
// and refresh token, as exchanging an OAuth code does. The token acts as
// login and reaches only the repos that both an installation of the App and
// login can reach.
func (e *Emulator) UserToken(appID int64, login string) (UserTokens, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, u, err := e.appUser(appID, login)
	if err != nil {
		return UserTokens{}, err
	}
	return e.mintUserTokens(a, u), nil
}

// RevokeAuthorization revokes login's authorization of the App, as the user
// does in their settings: the App's user tokens, refresh tokens and codes
// for login stop working, and the App gets github_app_authorization.revoked.
func (e *Emulator) RevokeAuthorization(appID int64, login string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, u, err := e.appUser(appID, login)
	if err != nil {
		return err
	}
	key := strings.ToLower(u.login)
	if a.auths[key] == nil {
		return fmt.Errorf("ghemu: %s has not authorized App %d", login, appID)
	}
	delete(a.auths, key)
	now := e.clock.Now()
	for _, t := range e.tokens {
		if t.kind == userToken && t.app == a && t.user == u && (t.expires.IsZero() || t.expires.After(now)) {
			t.expires = now
		}
	}
	for v, rt := range a.refresh {
		if rt.user == u {
			delete(a.refresh, v)
		}
	}
	for v, c := range a.codes {
		if c.user == u {
			delete(a.codes, v)
		}
	}
	b, _ := json.Marshal(obj{"action": "revoked", "sender": e.userJSON(u)})
	e.deliverTo(a, 0, 0, "github_app_authorization", "revoked", b)
	return nil
}

// SetAppPermissions changes the permissions the App asks for. New
// installations get them; existing ones keep theirs until AcceptPermissions.
func (e *Emulator) SetAppPermissions(appID int64, perms Permissions) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.apps[appID]
	if a == nil {
		return fmt.Errorf("ghemu: no App %d", appID)
	}
	a.perms = perms.clone()
	return nil
}

// AcceptPermissions gives an installation its App's current permissions,
// as the account accepting the App's request for new permissions does. The
// App gets installation.new_permissions_accepted; tokens minted before keep
// the permissions they had.
func (e *Emulator) AcceptPermissions(installationID int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	in := e.installs[installationID]
	if in == nil {
		return fmt.Errorf("ghemu: no installation %d", installationID)
	}
	in.perms = in.app.perms.clone()
	e.deliverApp(in, "installation", "new_permissions_accepted", obj{})
	return nil
}

// ---- REST: /user/installations ----

func userTokenOnly(c *call) *Error {
	if c.tok.kind != userToken {
		return &Error{Status: http.StatusForbidden, Message: "You must authenticate with an access token authorized to a GitHub App in order to list installations"}
	}
	return nil
}

// userInstalls are the installations of a user token's App that its user
// can reach: on the user's own account, or covering a repo they can see.
// e.mu must be held.
func (e *Emulator) userInstalls(t *token) []*installation {
	var out []*installation
	for _, id := range sortedInstallIDs(t.app.installs) {
		in := t.app.installs[id]
		ok := in.account == t.user
		for _, r := range e.installedRepos(in) {
			ok = ok || userRole(t.user, r) != ""
		}
		if ok {
			out = append(out, in)
		}
	}
	return out
}

func (e *Emulator) userInstallations(c *call) (int, any, *Error) {
	if err := userTokenOnly(c); err != nil {
		return 0, nil, err
	}
	ins := e.userInstalls(c.tok)
	lo, hi := c.paginate(len(ins))
	out := []any{}
	for _, in := range ins[lo:hi] {
		out = append(out, e.installationJSON(in))
	}
	return http.StatusOK, obj{"total_count": len(ins), "installations": out}, nil
}

func (e *Emulator) userInstallationRepos(c *call) (int, any, *Error) {
	if err := userTokenOnly(c); err != nil {
		return 0, nil, err
	}
	id, err := c.intParam("id")
	if err != nil {
		return 0, nil, err
	}
	var in *installation
	for _, x := range e.userInstalls(c.tok) {
		if x.id == id {
			in = x
		}
	}
	if in == nil {
		return 0, nil, errNotFound
	}
	var rs []*repo
	for _, r := range e.installedRepos(in) {
		if userRole(c.tok.user, r) != "" {
			rs = append(rs, r)
		}
	}
	lo, hi := c.paginate(len(rs))
	out := []any{}
	for _, r := range rs[lo:hi] {
		rj := e.repoJSON(r)
		lvl := collaboratorLevels[userRole(c.tok.user, r)]
		rj["permissions"] = obj{"admin": lvl >= 5, "maintain": lvl >= 4, "push": lvl >= 3, "triage": lvl >= 2, "pull": lvl >= 1}
		out = append(out, rj)
	}
	sel := "all"
	if in.repos != nil {
		sel = "selected"
	}
	return http.StatusOK, obj{"total_count": len(rs), "repository_selection": sel, "repositories": out}, nil
}

// ---- OAuth web flow ----

// isOAuthPath tells the paths oauthRoutes serves from the repo pages,
// whose patterns would otherwise overlap theirs.
func isOAuthPath(p string) bool {
	if strings.HasPrefix(p, "/login/oauth/") || strings.HasPrefix(p, "/settings/installations/") {
		return true
	}
	parts := strings.Split(p, "/")
	if len(parts) >= 4 && parts[1] == "apps" && parts[3] == "installations" {
		return true
	}
	return len(parts) >= 5 && parts[1] == "organizations" && parts[3] == "settings" && parts[4] == "installations"
}

func (e *Emulator) oauthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /login/oauth/authorize", e.oauthAuthorize)
	mux.HandleFunc("POST /login/oauth/authorize", e.oauthAuthorize)
	mux.HandleFunc("POST /login/oauth/access_token", e.oauthAccessToken)
	mux.HandleFunc("GET /apps/{slug}/installations/new", e.uiInstallNew)
	mux.HandleFunc("GET /apps/{slug}/installations/select_target", e.uiInstallNew)
	mux.HandleFunc("POST /apps/{slug}/installations/new", e.uiInstallCreate)
	mux.HandleFunc("GET /settings/installations/{id}", e.uiInstallSettings)
	mux.HandleFunc("GET /organizations/{org}/settings/installations/{id}", e.uiInstallSettings)
	mux.HandleFunc("POST /settings/installations/{id}", e.uiInstallUpdate)
	mux.HandleFunc("POST /settings/installations/{id}/permissions", e.uiAcceptPermissions)
}

// signedInUser is who the web UI acts as: the user ?login= (or a form
// field) names, remembered in a cookie, else the cookie's, else SignIn's.
// e.mu must be held.
func (e *Emulator) signedInUser(w http.ResponseWriter, r *http.Request) *user {
	find := func(login string) *user {
		if u := e.users[strings.ToLower(login)]; u != nil && u.typ == "User" {
			return u
		}
		return nil
	}
	if login := r.FormValue("login"); login != "" {
		u := find(login)
		if u != nil {
			http.SetCookie(w, &http.Cookie{Name: "ghemu_login", Value: u.login, Path: "/", HttpOnly: true})
		}
		return u
	}
	if c, err := r.Cookie("ghemu_login"); err == nil {
		if u := find(c.Value); u != nil {
			return u
		}
	}
	return find(e.signedIn)
}

// field is a hidden form field.
type field struct{ Name, Value string }

type choice struct{ Label, Note, URL string }

type choosePage struct {
	Heading, Lead string
	Choices       []choice
}

// uiSignIn asks who to act as, linking back to the same page with ?login=.
// e.mu must be held.
func (e *Emulator) uiSignIn(w http.ResponseWriter, r *http.Request) {
	var logins []string
	for _, u := range e.users {
		if u.typ == "User" {
			logins = append(logins, u.login)
		}
	}
	sort.Strings(logins)
	p := choosePage{Heading: "Sign in to ghemu", Lead: "ghemu has no passwords: pick who you are."}
	for _, l := range logins {
		q := r.URL.Query()
		q.Set("login", l)
		p.Choices = append(p.Choices, choice{Label: l, URL: r.URL.Path + "?" + q.Encode()})
	}
	e.render(w, http.StatusOK, "choose", page{Title: "Sign in · ghemu", Now: e.clock.Now(), D: p})
}

func (e *Emulator) uiMessage(w http.ResponseWriter, status int, title, msg string) {
	e.render(w, status, "message", page{Title: title + " · ghemu", Now: e.clock.Now(), D: struct{ Heading, Text string }{title, msg}})
}

// redirectFor checks a redirect_uri against the App's callback URL: same
// scheme and host, and a path under the callback's, as GitHub allows. An
// empty one means the callback URL.
func (a *app) redirectFor(raw string) (string, bool) {
	if a.callbackURL == "" {
		return "", false
	}
	if raw == "" {
		return a.callbackURL, true
	}
	cb, err1 := url.Parse(a.callbackURL)
	ru, err2 := url.Parse(raw)
	if err1 != nil || err2 != nil || cb.Scheme != ru.Scheme || cb.Host != ru.Host {
		return "", false
	}
	cbPath := strings.TrimSuffix(cb.Path, "/")
	if ru.Path != cbPath && !strings.HasPrefix(ru.Path, cbPath+"/") {
		return "", false
	}
	return raw, true
}

func withQuery(raw string, kv ...string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			q.Set(kv[i], kv[i+1])
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// oauthAuthorize is GET /login/oauth/authorize: it asks the signed-in user
// to authorize the App once, then sends them to the callback URL with a
// code and the request's state. POST is the Authorize button.
func (e *Emulator) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	e.mu.Lock()
	defer e.mu.Unlock()
	var a *app
	for _, x := range e.apps {
		if x.clientID == r.Form.Get("client_id") {
			a = x
		}
	}
	if a == nil {
		e.uiNotFound(w)
		return
	}
	state := r.Form.Get("state")
	redirect, ok := a.redirectFor(r.Form.Get("redirect_uri"))
	if !ok {
		if a.callbackURL == "" {
			e.uiMessage(w, http.StatusBadRequest, "Redirect URI mismatch", a.name+" has no callback URL.")
			return
		}
		http.Redirect(w, r, withQuery(a.callbackURL, "error", "redirect_uri_mismatch",
			"error_description", "The redirect_uri MUST match the registered callback URL for this application.", "state", state), http.StatusFound)
		return
	}
	u := e.signedInUser(w, r)
	if u == nil {
		e.uiSignIn(w, r)
		return
	}
	if r.Method == http.MethodGet && a.auths[strings.ToLower(u.login)] == nil {
		var hidden []field
		for k, vs := range r.URL.Query() {
			if k != "login" && len(vs) > 0 {
				hidden = append(hidden, field{k, vs[0]})
			}
		}
		sort.Slice(hidden, func(i, j int) bool { return hidden[i].Name < hidden[j].Name })
		e.render(w, http.StatusOK, "authorize", page{Title: "Authorize " + a.name + " · ghemu", Now: e.clock.Now(), D: struct {
			App, User, Redirect string
			Perms               []string
			Hidden              []field
		}{a.name, u.login, redirect, permLines(a.perms), hidden}})
		return
	}
	a.auths[strings.ToLower(u.login)] = u
	code := e.randString(20)
	a.codes[code] = &oauthCode{user: u, redirectURI: redirect, expires: e.clock.Now().Add(oauthCodeTTL)}
	http.Redirect(w, r, withQuery(redirect, "code", code, "state", state), http.StatusFound)
}

// oauthAccessToken is POST /login/oauth/access_token. It takes its
// parameters as a form, JSON or the query, and answers JSON when the
// request accepts it, otherwise urlencoded, as GitHub does. Errors are 200s
// with an "error" field.
func (e *Emulator) oauthAccessToken(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query()
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		for k, v := range m {
			p.Set(k, fmt.Sprint(v))
		}
	} else if r.ParseForm() == nil {
		for k, v := range r.PostForm {
			p[k] = v
		}
	}
	if id, secret, ok := r.BasicAuth(); ok && p.Get("client_id") == "" {
		p.Set("client_id", id)
		p.Set("client_secret", secret)
	}
	out := e.exchange(p)
	if strings.Contains(r.Header.Get("Accept"), "json") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	v := url.Values{}
	for k, x := range out {
		v.Set(k, fmt.Sprint(x))
	}
	w.Header().Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	_, _ = w.Write([]byte(v.Encode()))
}

func (e *Emulator) exchange(p url.Values) obj {
	oerr := func(code, desc string) obj {
		return obj{"error": code, "error_description": desc,
			"error_uri": "https://docs.github.com/apps/managing-oauth-apps/troubleshooting-oauth-app-access-token-request-errors/#" + strings.ReplaceAll(code, "_", "-")}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var a *app
	for _, x := range e.apps {
		if x.clientID == p.Get("client_id") {
			a = x
		}
	}
	if a == nil || p.Get("client_secret") != a.secret {
		return oerr("incorrect_client_credentials", "The client_id and/or client_secret passed are incorrect.")
	}
	now := e.clock.Now()
	var u *user
	switch p.Get("grant_type") {
	case "", "authorization_code":
		c := a.codes[p.Get("code")]
		delete(a.codes, p.Get("code"))
		if c == nil || !now.Before(c.expires) {
			return oerr("bad_verification_code", "The code passed is incorrect or expired.")
		}
		if ru := p.Get("redirect_uri"); ru != "" && ru != c.redirectURI {
			return oerr("redirect_uri_mismatch", "The redirect_uri MUST match the registered callback URL for this application.")
		}
		u = c.user
	case "refresh_token":
		rt := a.refresh[p.Get("refresh_token")]
		delete(a.refresh, p.Get("refresh_token"))
		if rt == nil || !now.Before(rt.expires) {
			return oerr("bad_refresh_token", "The refresh token passed is incorrect or expired.")
		}
		u = rt.user
	default:
		return oerr("unsupported_grant_type", "The grant type is not supported.")
	}
	t := e.mintUserTokens(a, u)
	return obj{
		"access_token": t.AccessToken, "expires_in": int(userTokenTTL.Seconds()),
		"refresh_token": t.RefreshToken, "refresh_token_expires_in": int(refreshTokenTTL.Seconds()),
		"scope": "", "token_type": "bearer",
	}
}

// ---- install and configure pages ----

// permLines describes permissions as GitHub's install page does.
func permLines(p Permissions) []string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		lvl := map[string]string{"read": "Read", "write": "Read and write", "admin": "Admin"}[p[k]]
		if lvl != "" {
			out = append(out, lvl+" access to "+strings.ReplaceAll(k, "_", " "))
		}
	}
	return out
}

type repoChoice struct {
	Name    string
	Checked bool
}

type installPage struct {
	Heading, Account, Action, Button string
	All                              bool
	Repos                            []repoChoice
	Perms, NewPerms                  []string
	Hidden                           []field
	PermsAction                      string
}

// accountRepos lists acct's repos, oldest first, checking those in names.
// e.mu must be held.
func (e *Emulator) accountRepos(acct *user, names []string) []repoChoice {
	var rs []*repo
	for _, r := range e.repos {
		if r.owner == acct {
			rs = append(rs, r)
		}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].id < rs[j].id })
	var out []repoChoice
	for _, r := range rs {
		checked := false
		for _, n := range names {
			checked = checked || n == strings.ToLower(r.name)
		}
		out = append(out, repoChoice{r.name, checked})
	}
	return out
}

func samePerms(a, b Permissions) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// uiInstallNew picks the account to install the App on, then its repos.
// Any organization can be picked: membership is not modelled.
func (e *Emulator) uiInstallNew(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var a *app
	for _, x := range e.apps {
		if x.slug == r.PathValue("slug") {
			a = x
		}
	}
	if a == nil {
		e.uiNotFound(w)
		return
	}
	u := e.signedInUser(w, r)
	if u == nil {
		e.uiSignIn(w, r)
		return
	}
	state := r.URL.Query().Get("state")
	installed := func(acct *user) *installation {
		for _, in := range a.installs {
			if in.account == acct {
				return in
			}
		}
		return nil
	}
	tid, _ := strconv.ParseInt(r.URL.Query().Get("target_id"), 10, 64)
	var acct *user
	for _, x := range e.users {
		if x.id == tid && (x == u || x.typ == "Organization") {
			acct = x
		}
	}
	if acct == nil {
		accts := []*user{u}
		var orgs []*user
		for _, x := range e.users {
			if x.typ == "Organization" {
				orgs = append(orgs, x)
			}
		}
		sort.Slice(orgs, func(i, j int) bool { return strings.ToLower(orgs[i].login) < strings.ToLower(orgs[j].login) })
		p := choosePage{Heading: "Install " + a.name, Lead: "Where do you want to install " + a.name + "?"}
		for _, x := range append(accts, orgs...) {
			c := choice{Label: x.login, URL: withQuery(r.URL.Path, "target_id", strconv.FormatInt(x.id, 10), "state", state)}
			if in := installed(x); in != nil {
				c.Note, c.URL = "Installed: configure", fmt.Sprintf("/settings/installations/%d", in.id)
			}
			p.Choices = append(p.Choices, c)
		}
		e.render(w, http.StatusOK, "choose", page{Title: "Install " + a.name + " · ghemu", Now: e.clock.Now(), D: p})
		return
	}
	if in := installed(acct); in != nil {
		http.Redirect(w, r, fmt.Sprintf("/settings/installations/%d", in.id), http.StatusFound)
		return
	}
	e.render(w, http.StatusOK, "install", page{Title: "Install " + a.name + " · ghemu", Now: e.clock.Now(), D: installPage{
		Heading: "Install " + a.name, Account: acct.login, Action: "/apps/" + a.slug + "/installations/new", Button: "Install",
		All: true, Repos: e.accountRepos(acct, nil), Perms: permLines(a.perms),
		Hidden: []field{{"target_id", strconv.FormatInt(acct.id, 10)}, {"state", state}},
	}})
}

// selectedRepos reads the repo picker: nil for all repos, else the
// checked ones, at least one.
func selectedRepos(r *http.Request) ([]string, bool) {
	if r.PostFormValue("repository_selection") != "selected" {
		return nil, true
	}
	names := r.PostForm["repositories"]
	return names, len(names) > 0
}

func (e *Emulator) uiInstallCreate(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	e.mu.Lock()
	var a *app
	for _, x := range e.apps {
		if x.slug == r.PathValue("slug") {
			a = x
		}
	}
	tid, _ := strconv.ParseInt(r.PostFormValue("target_id"), 10, 64)
	var acct *user
	for _, x := range e.users {
		if x.id == tid {
			acct = x
		}
	}
	e.mu.Unlock()
	if a == nil || acct == nil {
		e.uiNotFound(w)
		return
	}
	repos, ok := selectedRepos(r)
	if !ok {
		e.uiMessage(w, http.StatusUnprocessableEntity, "Select repositories", "Pick at least one repository, or all of them.")
		return
	}
	id, err := e.Install(a.id, acct.login, repos...)
	if err != nil {
		e.uiMessage(w, http.StatusUnprocessableEntity, "Could not install "+a.name, err.Error())
		return
	}
	to := fmt.Sprintf("/settings/installations/%d", id)
	if a.setupURL != "" {
		to = withQuery(a.setupURL, "installation_id", strconv.FormatInt(id, 10), "setup_action", "install", "state", r.PostFormValue("state"))
	}
	http.Redirect(w, r, to, http.StatusFound)
}

func (e *Emulator) uiInstallSettings(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	e.mu.Lock()
	defer e.mu.Unlock()
	in := e.installs[id]
	if in == nil {
		e.uiNotFound(w)
		return
	}
	p := installPage{
		Heading: in.app.name, Account: in.account.login, Action: fmt.Sprintf("/settings/installations/%d", id), Button: "Save",
		All: in.repos == nil, Repos: e.accountRepos(in.account, in.repos), Perms: permLines(in.perms),
	}
	if !samePerms(in.perms, in.app.perms) {
		p.NewPerms, p.PermsAction = permLines(in.app.perms), p.Action+"/permissions"
	}
	e.render(w, http.StatusOK, "install", page{Title: in.app.name + " · ghemu", Now: e.clock.Now(), D: p})
}

func (e *Emulator) uiInstallUpdate(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	_ = r.ParseForm()
	repos, ok := selectedRepos(r)
	if !ok {
		e.uiMessage(w, http.StatusUnprocessableEntity, "Select repositories", "Pick at least one repository, or all of them.")
		return
	}
	if err := e.SetInstallationRepos(id, repos...); err != nil {
		e.uiNotFound(w)
		return
	}
	e.mu.Lock()
	a := e.installs[id].app
	e.mu.Unlock()
	to := fmt.Sprintf("/settings/installations/%d", id)
	if a.setupURL != "" && a.setupOnUpdate {
		to = withQuery(a.setupURL, "installation_id", strconv.FormatInt(id, 10), "setup_action", "update")
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (e *Emulator) uiAcceptPermissions(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := e.AcceptPermissions(id); err != nil {
		e.uiNotFound(w)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/settings/installations/%d", id), http.StatusSeeOther)
}
