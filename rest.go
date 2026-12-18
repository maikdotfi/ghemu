package ghemu

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	pathpkg "path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Handler serves the REST API under /api/v3, ghemu's control API under
// /_ghemu, git at /{owner}/{repo}.git, and the web UI everywhere else. On an
// API host, api.<host>, it serves the REST API at the root and GraphQL at
// /graphql, as api.github.com does.
func (e *Emulator) Handler() http.Handler {
	api := http.NewServeMux()
	e.routes(api)
	ctl := http.NewServeMux()
	e.controlRoutes(ctl)
	ui := http.NewServeMux()
	e.uiRoutes(ui)
	oauth := http.NewServeMux()
	e.oauthRoutes(oauth)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := e.apiHost(r.Host); ok {
			if r.URL.Path == "/graphql" && r.Method == http.MethodPost {
				e.serveGraphQL(w, r)
				return
			}
			r.URL.Path = "/api/v3" + r.URL.Path
			if r.URL.RawPath != "" {
				r.URL.RawPath = "/api/v3" + r.URL.RawPath
			}
			api.ServeHTTP(w, r)
			return
		}
		switch p := r.URL.Path; {
		case p == "/api/graphql" && r.Method == http.MethodPost:
			e.serveGraphQL(w, r)
		case p == "/api/v3" || strings.HasPrefix(p, "/api/v3/"):
			api.ServeHTTP(w, r)
		case strings.HasPrefix(p, "/_ghemu/"):
			ctl.ServeHTTP(w, r)
		case strings.HasPrefix(p, "/avatars/u/"):
			e.uiAvatar(w, r)
		case isOAuthPath(p):
			oauth.ServeHTTP(w, r)
		case gitPath.MatchString(p):
			e.serveGit(w, r)
		default:
			ui.ServeHTTP(w, r)
		}
	})
}

type authMode int

const (
	authToken authMode = iota // an installation token, GITHUB_TOKEN or personal token
	authJWT                   // an App JWT
)

// call is one REST request being served.
type call struct {
	e    *Emulator
	w    http.ResponseWriter
	r    *http.Request
	tok  *token
	app  *app
	repo *repo
}

func (c *call) actor() actor { return actor{user: c.tok.user, tok: c.tok} }

func (c *call) intParam(name string) (int64, *Error) {
	n, err := strconv.ParseInt(c.r.PathValue(name), 10, 64)
	if err != nil {
		return 0, errNotFound
	}
	return n, nil
}

func (c *call) decode(v any) *Error {
	b, err := io.ReadAll(c.r.Body)
	if err != nil {
		return &Error{Status: http.StatusBadRequest, Message: "Problems parsing JSON"}
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return &Error{Status: http.StatusBadRequest, Message: "Problems parsing JSON"}
	}
	return nil
}

// need checks the token has permission perm at level ("read" or "write").
func (c *call) need(perm, level string) *Error {
	if c.tok.perms.allows(perm, level) {
		return nil
	}
	return c.forbidden()
}

func (c *call) forbidden() *Error {
	if c.tok.kind == personalToken {
		return &Error{Status: http.StatusForbidden, Message: "Resource not accessible by personal access token"}
	}
	return &Error{Status: http.StatusForbidden, Message: "Resource not accessible by integration"}
}

type handlerFunc func(c *call) (int, any, *Error)

type routeOpts struct {
	auth    authMode
	gitLock bool // take the repo's git lock: the handler moves refs
}

func (e *Emulator) handle(mux *http.ServeMux, pattern string, o routeOpts, h handlerFunc) {
	method, path, _ := strings.Cut(pattern, " ")
	mux.HandleFunc(method+" /api/v3"+path, func(w http.ResponseWriter, r *http.Request) {
		c := &call{e: e, w: w, r: r}
		status, body, err := e.serve(c, o, h)
		e.respond(w, r, status, body, err)
	})
}

func (e *Emulator) serve(c *call, o routeOpts, h handlerFunc) (int, any, *Error) {
	e.mu.Lock()
	locked := true
	defer func() {
		if locked {
			e.mu.Unlock()
		}
	}()
	cred := credential(c.r)
	if cred == "" {
		return 0, nil, &Error{Status: http.StatusUnauthorized, Message: "Requires authentication"}
	}
	switch o.auth {
	case authJWT:
		if !looksLikeJWT(cred) {
			return 0, nil, jwtError("A JSON web token could not be decoded")
		}
		a, err := e.appFromJWT(cred)
		if err != nil {
			return 0, nil, err
		}
		c.app = a
	case authToken:
		if looksLikeJWT(cred) {
			if _, err := e.appFromJWT(cred); err != nil {
				return 0, nil, err
			}
			return 0, nil, &Error{Status: http.StatusForbidden, Message: "Resource not accessible by integration"}
		}
		t, err := e.tokenFromRequest(c.r, false)
		if err != nil {
			return 0, nil, err
		}
		c.tok = t
	}
	if owner := c.r.PathValue("owner"); owner != "" {
		r := e.repoFor(owner, c.r.PathValue("repo"))
		if r == nil || (c.tok != nil && !c.tok.canSee(r)) {
			return 0, nil, errNotFound
		}
		c.repo = r
		if c.tok != nil {
			c.tok = c.tok.on(r)
		}
	}
	if err := e.apiFault(c); err != nil {
		return 0, nil, err
	}
	if o.gitLock && c.repo != nil {
		e.mu.Unlock()
		c.repo.gitMu.Lock()
		defer c.repo.gitMu.Unlock()
		e.mu.Lock()
	}
	status, body, err := h(c)
	e.mu.Unlock()
	locked = false
	return status, body, err
}

func (e *Emulator) respond(w http.ResponseWriter, r *http.Request, status int, body any, err *Error) {
	h := w.Header()
	h.Set("X-GitHub-Media-Type", "github.v3; format=json")
	h.Set("X-GitHub-Api-Version-Selected", "2022-11-28")
	h.Set("X-RateLimit-Limit", "5000")
	h.Set("X-RateLimit-Remaining", "4999")
	h.Set("X-RateLimit-Used", "1")
	h.Set("X-RateLimit-Resource", "core")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(e.clock.Now().Unix()+3600, 10))
	// Handlers build URLs in the configured layout; give the client its own.
	rw := newRewriter(e.clientBases(r))
	for _, k := range []string{"Link", "Location"} {
		if v := h.Get(k); v != "" {
			h.Set(k, rw.apply(v))
		}
	}
	if err != nil {
		status = err.Status
		doc := err.doc
		if doc == "" {
			doc = "https://docs.github.com/rest"
		}
		eb := obj{"message": err.Message, "documentation_url": doc, "status": strconv.Itoa(err.Status)}
		if len(err.Errors) > 0 {
			eb["errors"] = err.Errors
		}
		body = eb
	}
	if status == http.StatusNoContent || body == nil {
		w.WriteHeader(status)
		return
	}
	if raw, ok := body.(rawBody); ok {
		h.Set("Content-Type", raw.contentType)
		w.WriteHeader(status)
		_, _ = w.Write(raw.b)
		return
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	b, _ := json.MarshalIndent(body, "", "  ")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(rw.apply(string(b))))
	_, _ = w.Write([]byte("\n"))
}

// paginate picks the page of n items the request asks for and sets the Link
// header. It returns the bounds of the page.
func (c *call) paginate(n int) (lo, hi int) {
	q := c.r.URL.Query()
	per := 30
	if v, err := strconv.Atoi(q.Get("per_page")); err == nil && v > 0 {
		per = v
	}
	per = min(per, 100)
	if m := c.e.opts.MaxPerPage; m > 0 {
		per = min(per, m)
	}
	page := 1
	if v, err := strconv.Atoi(q.Get("page")); err == nil && v > 0 {
		page = v
	}
	last := max(1, (n+per-1)/per)
	link := func(p int, rel string) string {
		qq := c.r.URL.Query()
		qq.Set("page", strconv.Itoa(p))
		if qq.Get("per_page") != "" || c.e.opts.MaxPerPage > 0 {
			qq.Set("per_page", strconv.Itoa(per))
		}
		return fmt.Sprintf("<%s%s?%s>; rel=%q", c.e.api(), strings.TrimPrefix(c.r.URL.Path, "/api/v3"), qq.Encode(), rel)
	}
	var links []string
	if page > 1 {
		links = append(links, link(page-1, "prev"))
	}
	if page < last {
		links = append(links, link(page+1, "next"), link(last, "last"))
	}
	if page > 1 {
		links = append(links, link(1, "first"))
	}
	if len(links) > 0 {
		c.w.Header().Set("Link", strings.Join(links, ", "))
	}
	lo = min((page-1)*per, n)
	return lo, min(lo+per, n)
}

func (e *Emulator) routes(mux *http.ServeMux) {
	tok := routeOpts{auth: authToken}
	jwt := routeOpts{auth: authJWT}

	e.handle(mux, "GET /{$}", tok, func(c *call) (int, any, *Error) {
		return http.StatusOK, obj{"current_user_url": e.api() + "/user"}, nil
	})
	// GitHub answers a path or method it does not serve with a JSON 404.
	mux.HandleFunc("/api/v3/", func(w http.ResponseWriter, r *http.Request) {
		e.respond(w, r, 0, nil, errNotFound)
	})
	// gh reads the GitHub Enterprise Server version to pick its features.
	e.handle(mux, "GET /meta", tok, func(c *call) (int, any, *Error) {
		return http.StatusOK, obj{"installed_version": "3.19.0", "verifiable_password_authentication": false}, nil
	})

	// Users
	e.handle(mux, "GET /user", tok, func(c *call) (int, any, *Error) {
		return http.StatusOK, e.userJSON(c.tok.user), nil
	})
	e.handle(mux, "GET /users/{login}", tok, func(c *call) (int, any, *Error) {
		u := e.users[strings.ToLower(c.r.PathValue("login"))]
		if u == nil {
			return 0, nil, errNotFound
		}
		return http.StatusOK, e.userJSON(u), nil
	})

	// Apps
	e.handle(mux, "GET /app", jwt, e.getApp)
	e.handle(mux, "GET /repos/{owner}/{repo}/installation", jwt, e.getRepoInstallation)
	e.handle(mux, "POST /app/installations/{id}/access_tokens", jwt, e.createAccessToken)
	e.handle(mux, "GET /app/installations", jwt, e.listInstallations)
	e.handle(mux, "GET /installation/repositories", tok, e.installationRepos)
	e.handle(mux, "GET /user/installations", tok, e.userInstallations)
	e.handle(mux, "GET /user/installations/{id}/repositories", tok, e.userInstallationRepos)
	e.handle(mux, "GET /app/hook/config", jwt, e.hookConfig)
	e.handle(mux, "GET /app/hook/deliveries", jwt, e.listDeliveries)
	e.handle(mux, "GET /app/hook/deliveries/{id}", jwt, e.getDelivery)
	e.handle(mux, "POST /app/hook/deliveries/{id}/attempts", jwt, e.redeliver)

	// Repos
	e.handle(mux, "GET /repos/{owner}/{repo}", tok, func(c *call) (int, any, *Error) {
		return http.StatusOK, e.repoJSON(c.repo), nil
	})
	e.handle(mux, "GET /repos/{owner}/{repo}/collaborators/{user}/permission", tok, e.getPermission)

	// Branches and refs
	gitTok := routeOpts{auth: authToken, gitLock: true}
	e.handle(mux, "GET /repos/{owner}/{repo}/branches", tok, e.listBranches)
	e.handle(mux, "GET /repos/{owner}/{repo}/branches/{branch...}", tok, e.getBranch)
	e.handle(mux, "GET /repos/{owner}/{repo}/git/ref/{ref...}", tok, e.getRef)
	e.handle(mux, "GET /repos/{owner}/{repo}/git/matching-refs/{ref...}", tok, e.matchingRefs)
	e.handle(mux, "POST /repos/{owner}/{repo}/git/refs", gitTok, e.createRef)
	e.handle(mux, "PATCH /repos/{owner}/{repo}/git/refs/{ref...}", gitTok, e.updateRefREST)
	e.handle(mux, "DELETE /repos/{owner}/{repo}/git/refs/{ref...}", gitTok, e.deleteRef)

	// Issues, labels, comments
	e.handle(mux, "GET /repos/{owner}/{repo}/issues", tok, e.listIssues)
	e.handle(mux, "POST /repos/{owner}/{repo}/issues", tok, e.createIssue)
	e.handle(mux, "GET /repos/{owner}/{repo}/issues/{number}", tok, e.getIssue)
	e.handle(mux, "PATCH /repos/{owner}/{repo}/issues/{number}", tok, e.patchIssue)
	e.handle(mux, "POST /repos/{owner}/{repo}/issues/{number}/labels", tok, e.postLabels)
	e.handle(mux, "DELETE /repos/{owner}/{repo}/issues/{number}/labels/{name}", tok, e.deleteLabel)
	e.handle(mux, "GET /repos/{owner}/{repo}/issues/{number}/comments", tok, e.listComments)
	e.handle(mux, "POST /repos/{owner}/{repo}/issues/{number}/comments", tok, e.postComment)
	e.handle(mux, "GET /repos/{owner}/{repo}/labels", tok, e.listLabels)
	e.handle(mux, "POST /repos/{owner}/{repo}/labels", tok, e.createLabel)
	e.handle(mux, "GET /repos/{owner}/{repo}/labels/{name}", tok, e.getLabel)
	e.handle(mux, "PATCH /repos/{owner}/{repo}/labels/{name}", tok, e.updateLabel)
	e.handle(mux, "DELETE /repos/{owner}/{repo}/labels/{name}", tok, e.deleteRepoLabel)

	// Pull requests
	e.handle(mux, "GET /repos/{owner}/{repo}/pulls", tok, e.listPulls)
	e.handle(mux, "POST /repos/{owner}/{repo}/pulls", tok, e.createPull)
	e.handle(mux, "GET /repos/{owner}/{repo}/pulls/{number}", tok, e.getPull)
	e.handle(mux, "PATCH /repos/{owner}/{repo}/pulls/{number}", tok, e.patchPull)
	e.handle(mux, "GET /repos/{owner}/{repo}/pulls/{number}/files", tok, e.pullFiles)
	e.handle(mux, "GET /repos/{owner}/{repo}/pulls/{number}/requested_reviewers", tok, e.listReviewRequests)
	e.handle(mux, "POST /repos/{owner}/{repo}/pulls/{number}/requested_reviewers", tok, e.postReviewRequests)
	e.handle(mux, "DELETE /repos/{owner}/{repo}/pulls/{number}/requested_reviewers", tok, e.deleteReviewRequests)
	e.handle(mux, "PUT /repos/{owner}/{repo}/pulls/{number}/merge", routeOpts{auth: authToken, gitLock: true}, e.mergePull)
	e.moreRoutes(mux) // reviews, reactions, commits, compare, search: rest_reviews.go

	// Checks
	e.handle(mux, "GET /repos/{owner}/{repo}/commits/{ref}/check-runs", tok, e.listCheckRuns)
	e.handle(mux, "GET /repos/{owner}/{repo}/commits/{ref}/status", tok, e.combinedStatus)

	// Actions
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/workflows/{workflow}/dispatches", tok, e.dispatchWorkflow)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}", tok, e.getRun)
	e.handle(mux, "DELETE /repos/{owner}/{repo}/actions/runs/{id}", tok, e.deleteRunREST)
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/runs/{id}/cancel", tok, e.cancelRunREST)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}/jobs", tok, e.listJobs)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/workflows", tok, e.listWorkflows)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/workflows/{workflow}", tok, e.getWorkflow)
	e.handle(mux, "PUT /repos/{owner}/{repo}/actions/workflows/{workflow}/enable", tok, e.enableWorkflow)
	e.handle(mux, "PUT /repos/{owner}/{repo}/actions/workflows/{workflow}/disable", tok, e.enableWorkflow)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/workflows/{workflow}/runs", tok, e.listRuns)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs", tok, e.listRuns)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}/attempts/{attempt}", tok, e.getRun)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}/attempts/{attempt}/jobs", tok, e.listJobs)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}/logs", tok, e.runLogs)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}/attempts/{attempt}/logs", tok, e.runLogs)
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/runs/{id}/force-cancel", tok, e.cancelRunREST)
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/runs/{id}/rerun", tok, e.rerunREST)
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/runs/{id}/rerun-failed-jobs", tok, e.rerunREST)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/jobs/{job}", tok, e.getJob)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/jobs/{job}/logs", tok, e.jobLogs)
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/jobs/{job}/rerun", tok, e.rerunJobREST)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}/artifacts", tok, e.noArtifacts)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/artifacts", tok, e.noArtifacts)
	e.handle(mux, "GET /repos/{owner}/{repo}/check-runs/{id}/annotations", tok, func(c *call) (int, any, *Error) {
		return http.StatusOK, []any{}, nil
	})

	// Contents
	e.handle(mux, "GET /repos/{owner}/{repo}/contents", tok, e.getContents)
	e.handle(mux, "GET /repos/{owner}/{repo}/contents/{path...}", tok, e.getContents)
	e.handle(mux, "POST /repos/{owner}/{repo}/dispatches", tok, e.postRepositoryDispatch)
}

// ---- Apps ----

func (e *Emulator) getApp(c *call) (int, any, *Error) {
	a := c.app
	return http.StatusOK, obj{
		"id": a.id, "slug": a.slug, "node_id": nodeID("A", a.id), "client_id": a.clientID, "name": a.name,
		"owner": nil, "description": "", "external_url": e.html(), "html_url": e.html() + "/apps/" + a.slug,
		"created_at": ts(a.createdAt), "updated_at": ts(a.createdAt), "permissions": a.perms, "events": a.eventsJSON(),
	}, nil
}

func (e *Emulator) listInstallations(c *call) (int, any, *Error) {
	var ins []*installation
	for _, id := range sortedInstallIDs(e.installs) {
		if in := e.installs[id]; in.app == c.app {
			ins = append(ins, in)
		}
	}
	lo, hi := c.paginate(len(ins))
	out := []any{}
	for _, in := range ins[lo:hi] {
		out = append(out, e.installationJSON(in))
	}
	return http.StatusOK, out, nil
}

// installationRepos lists the repos an installation token sees.
func (e *Emulator) installationRepos(c *call) (int, any, *Error) {
	in := c.tok.install
	if in == nil {
		return 0, nil, &Error{Status: http.StatusForbidden, Message: "You must authenticate with an installation access token in order to list repositories for an installation."}
	}
	var rs []*repo
	for _, r := range e.installedRepos(in) {
		if c.tok.canSee(r) {
			rs = append(rs, r)
		}
	}
	lo, hi := c.paginate(len(rs))
	out := []any{}
	for _, r := range rs[lo:hi] {
		out = append(out, e.repoJSON(r))
	}
	sel := "all"
	if in.repos != nil || c.tok.repos != nil {
		sel = "selected"
	}
	return http.StatusOK, obj{"total_count": len(rs), "repository_selection": sel, "repositories": out}, nil
}

func (e *Emulator) getRepoInstallation(c *call) (int, any, *Error) {
	for _, id := range sortedInstallIDs(e.installs) {
		in := e.installs[id]
		if in.app == c.app && in.covers(c.repo) {
			return http.StatusOK, e.installationJSON(in), nil
		}
	}
	return 0, nil, errNotFound
}

func sortedInstallIDs(m map[int64]*installation) []int64 {
	ids := make([]int64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (e *Emulator) createAccessToken(c *call) (int, any, *Error) {
	id, err := c.intParam("id")
	if err != nil {
		return 0, nil, err
	}
	in := e.installs[id]
	if in == nil || in.app != c.app {
		return 0, nil, errNotFound
	}
	var body struct {
		Repositories  []string    `json:"repositories"`
		RepositoryIDs []int64     `json:"repository_ids"`
		Permissions   Permissions `json:"permissions"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	notAccessible := &Error{Status: http.StatusUnprocessableEntity, Message: "There is at least one repository that does not exist or is not accessible to the parent installation."}
	var repos map[string]bool
	var repoObjs []any
	if len(body.Repositories) > 0 || len(body.RepositoryIDs) > 0 {
		repos = map[string]bool{}
		add := func(r *repo) *Error {
			if r == nil || !in.covers(r) {
				return notAccessible
			}
			if !repos[strings.ToLower(r.fullName())] {
				repos[strings.ToLower(r.fullName())] = true
				repoObjs = append(repoObjs, e.repoJSON(r))
			}
			return nil
		}
		for _, n := range body.Repositories {
			if err := add(e.repoFor(in.account.login, n)); err != nil {
				return 0, nil, err
			}
		}
		for _, rid := range body.RepositoryIDs {
			var found *repo
			for _, r := range e.repos {
				if r.id == rid {
					found = r
				}
			}
			if err := add(found); err != nil {
				return 0, nil, err
			}
		}
	}
	perms := in.perms.clone()
	if body.Permissions != nil {
		perms = Permissions{"metadata": "read"}
		for k, v := range body.Permissions {
			if !in.perms.allows(k, v) {
				return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "The permissions requested are not granted to this installation."}
			}
			perms[k] = v
		}
	}
	t := e.mintInstallationToken(in, repos, perms)
	out := obj{"token": t.value, "expires_at": ts(t.expires), "permissions": t.perms, "repository_selection": "all"}
	if in.repos != nil || repos != nil {
		out["repository_selection"] = "selected"
	}
	if repoObjs != nil {
		out["repositories"] = repoObjs
	}
	return http.StatusCreated, out, nil
}

// ---- repos ----

func (e *Emulator) getPermission(c *call) (int, any, *Error) {
	u := e.users[strings.ToLower(c.r.PathValue("user"))]
	if u == nil {
		return 0, nil, &Error{Status: http.StatusNotFound, Message: c.r.PathValue("user") + " is not a user"}
	}
	// A user who isn't a collaborator is 200 with permission "none" and
	// role_name "", as on real GitHub.
	role := c.repo.collaborators[strings.ToLower(u.login)]
	legacy := map[string]string{"admin": "admin", "maintain": "write", "write": "write", "triage": "read", "read": "read", "": "none"}[role]
	uj := e.userJSON(u).(obj)
	lvl := collaboratorLevels[role]
	uj["permissions"] = obj{"admin": lvl >= 5, "maintain": lvl >= 4, "push": lvl >= 3, "triage": lvl >= 2, "pull": lvl >= 1}
	uj["role_name"] = role
	return http.StatusOK, obj{"permission": legacy, "role_name": role, "user": uj}, nil
}

// ---- issues ----

func (c *call) issue() (*issue, *Error) {
	n, err := c.intParam("number")
	if err != nil {
		return nil, err
	}
	iss := c.repo.issue(int(n))
	if iss == nil {
		return nil, errNotFound
	}
	return iss, nil
}

// needIssue checks the token may act on iss: Issues, or for a PR either
// Issues or Pull requests.
func (c *call) needIssue(iss *issue, level string) *Error {
	if c.tok.perms.allows("issues", level) || (iss.pr != nil && c.tok.perms.allows("pull_requests", level)) {
		return nil
	}
	return c.forbidden()
}

func (e *Emulator) createIssue(c *call) (int, any, *Error) {
	if err := c.need("issues", "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		Title  any             `json:"title"`
		Body   string          `json:"body"`
		Labels json.RawMessage `json:"labels"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	labels, err := parseLabels(body.Labels)
	if err != nil {
		return 0, nil, err
	}
	title := ""
	if body.Title != nil {
		title = fmt.Sprint(body.Title)
	}
	iss, err := e.openIssue(c.repo, c.actor(), title, body.Body, labels)
	if err != nil {
		return 0, nil, err
	}
	c.w.Header().Set("Location", fmt.Sprintf("%s/repos/%s/issues/%d", e.api(), c.repo.fullName(), iss.number))
	return http.StatusCreated, e.issueJSON(c.repo, iss), nil
}

func (e *Emulator) getIssue(c *call) (int, any, *Error) {
	iss, err := c.issue()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "read"); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.issueJSON(c.repo, iss), nil
}

// listIssues lists issues and pull requests, newest first, as GitHub does.
func (e *Emulator) listIssues(c *call) (int, any, *Error) {
	if err := c.need("issues", "read"); err != nil {
		return 0, nil, err
	}
	q := c.r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	if state != "open" && state != "closed" && state != "all" {
		return 0, nil, validationFailed(map[string]any{"resource": "Issue", "field": "state", "code": "invalid"})
	}
	var since time.Time
	if s := q.Get("since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return 0, nil, validationFailed(map[string]any{"resource": "Issue", "field": "since", "code": "invalid"})
		}
		since = t
	}
	var want []string
	for _, l := range strings.Split(q.Get("labels"), ",") {
		if l = strings.TrimSpace(l); l != "" {
			want = append(want, l)
		}
	}
	var out []*issue
	for _, iss := range c.repo.issues {
		if state != "all" && iss.state != state || iss.updatedAt.Before(since) || !hasLabels(iss, want) {
			continue
		}
		switch a := q.Get("assignee"); a {
		case "":
		case "*", "none":
			if (len(iss.assignees) > 0) != (a == "*") {
				continue
			}
		default:
			if !hasAssignee(iss, a) {
				continue
			}
		}
		if a := q.Get("creator"); a != "" && !strings.EqualFold(iss.user.login, a) {
			continue
		}
		if a := q.Get("mentioned"); a != "" && !mentions(iss, a) {
			continue
		}
		out = append(out, iss)
	}
	sortBy := q.Get("sort")
	asc := q.Get("direction") == "asc"
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		less := a.number < b.number
		switch sortBy {
		case "updated":
			if !a.updatedAt.Equal(b.updatedAt) {
				less = a.updatedAt.Before(b.updatedAt)
			}
		case "comments":
			if len(a.comments) != len(b.comments) {
				less = len(a.comments) < len(b.comments)
			}
		}
		return less == asc
	})
	lo, hi := c.paginate(len(out))
	res := []any{}
	for _, iss := range out[lo:hi] {
		res = append(res, e.issueJSON(c.repo, iss))
	}
	return http.StatusOK, res, nil
}

func (e *Emulator) patchIssue(c *call) (int, any, *Error) {
	iss, err := c.issue()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		Title       *string         `json:"title"`
		Body        *string         `json:"body"`
		State       *string         `json:"state"`
		StateReason *string         `json:"state_reason"`
		Labels      json.RawMessage `json:"labels"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	act := c.actor()
	if err := e.editIssue(c.repo, iss, act, issueEdit{title: body.Title, body: body.Body, state: body.State, stateReason: body.StateReason}); err != nil {
		return 0, nil, err
	}
	if body.Labels != nil {
		want, err := parseLabels(body.Labels)
		if err != nil {
			return 0, nil, err
		}
		e.setLabels(c.repo, iss, act, want)
	}
	return http.StatusOK, e.issueJSON(c.repo, iss), nil
}

// parseLabels reads labels as ["a"], {"labels": ["a"]} or [{"name": "a"}].
func parseLabels(raw json.RawMessage) ([]string, *Error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var names []string
	if json.Unmarshal(raw, &names) == nil {
		return names, nil
	}
	var objs []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &objs) == nil {
		for _, o := range objs {
			names = append(names, o.Name)
		}
		return names, nil
	}
	var wrapped struct {
		Labels json.RawMessage `json:"labels"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && wrapped.Labels != nil {
		return parseLabels(wrapped.Labels)
	}
	return nil, validationFailed(map[string]any{"resource": "Label", "field": "labels", "code": "invalid"})
}

func (e *Emulator) postLabels(c *call) (int, any, *Error) {
	iss, err := c.issue()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "write"); err != nil {
		return 0, nil, err
	}
	raw, rerr := io.ReadAll(c.r.Body)
	if rerr != nil {
		return 0, nil, &Error{Status: http.StatusBadRequest, Message: "Problems parsing JSON"}
	}
	if !json.Valid(raw) {
		return 0, nil, &Error{Status: http.StatusBadRequest, Message: "Problems parsing JSON"}
	}
	names, err := parseLabels(raw)
	if err != nil {
		return 0, nil, err
	}
	e.addLabels(c.repo, iss, c.actor(), names)
	return http.StatusOK, e.labelsJSON(c.repo, iss.labels), nil
}

func (e *Emulator) deleteLabel(c *call) (int, any, *Error) {
	iss, err := c.issue()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "write"); err != nil {
		return 0, nil, err
	}
	if err := e.removeLabel(c.repo, iss, c.actor(), c.r.PathValue("name")); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.labelsJSON(c.repo, iss.labels), nil
}

// listComments lists an issue's or PR's comments, oldest first.
func (e *Emulator) listComments(c *call) (int, any, *Error) {
	iss, err := c.issue()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "read"); err != nil {
		return 0, nil, err
	}
	var since time.Time
	if s := c.r.URL.Query().Get("since"); s != "" {
		t, perr := time.Parse(time.RFC3339, s)
		if perr != nil {
			return 0, nil, validationFailed(map[string]any{"resource": "IssueComment", "field": "since", "code": "invalid"})
		}
		since = t
	}
	var cms []*comment
	for _, cm := range iss.comments {
		if !cm.updatedAt.Before(since) {
			cms = append(cms, cm)
		}
	}
	lo, hi := c.paginate(len(cms))
	res := []any{}
	for _, cm := range cms[lo:hi] {
		res = append(res, e.commentJSON(c.repo, iss, cm))
	}
	return http.StatusOK, res, nil
}

func (e *Emulator) postComment(c *call) (int, any, *Error) {
	iss, err := c.issue()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	cm, err := e.addComment(c.repo, iss, c.actor(), body.Body)
	if err != nil {
		return 0, nil, err
	}
	c.w.Header().Set("Location", fmt.Sprintf("%s/repos/%s/issues/comments/%d", e.api(), c.repo.fullName(), cm.id))
	return http.StatusCreated, e.commentJSON(c.repo, iss, cm), nil
}

// ---- branches and refs ----

func (e *Emulator) branchObj(c *call, name, sha string) obj {
	ra := e.api() + "/repos/" + c.repo.fullName()
	return obj{
		"name": name, "protected": false,
		"commit": obj{"sha": sha, "url": ra + "/commits/" + sha},
	}
}

func (e *Emulator) listBranches(c *call) (int, any, *Error) {
	refs := e.refs(c.repo.gitDir)
	names := make([]string, 0, len(refs))
	for b := range refs {
		names = append(names, b)
	}
	sort.Strings(names)
	lo, hi := c.paginate(len(names))
	out := []any{}
	for _, b := range names[lo:hi] {
		out = append(out, e.branchObj(c, b, refs[b]))
	}
	return http.StatusOK, out, nil
}

func (e *Emulator) getBranch(c *call) (int, any, *Error) {
	name := c.r.PathValue("branch")
	sha := e.branchSHA(c.repo.gitDir, name)
	if sha == "" {
		return 0, nil, &Error{Status: http.StatusNotFound, Message: "Branch not found"}
	}
	b := e.branchObj(c, name, sha)
	b["_links"] = obj{"self": e.api() + "/repos/" + c.repo.fullName() + "/branches/" + name, "html": e.html() + "/" + c.repo.fullName() + "/tree/" + name}
	return http.StatusOK, b, nil
}

func (e *Emulator) refJSON(c *call, ref, sha string) obj {
	ra := e.api() + "/repos/" + c.repo.fullName()
	return obj{
		"ref": ref, "node_id": base64.StdEncoding.EncodeToString([]byte("0REF" + c.repo.fullName() + ":" + ref)),
		"url":    ra + "/git/" + ref,
		"object": obj{"type": "commit", "sha": sha, "url": ra + "/git/commits/" + sha},
	}
}

// refParam is the URL's ref as a branch: "heads/x" or "refs/heads/x".
func (c *call) refParam() (string, *Error) {
	ref := strings.TrimPrefix(c.r.PathValue("ref"), "refs/")
	b, ok := strings.CutPrefix(ref, "heads/")
	if !ok || b == "" {
		return "", &Error{Status: http.StatusUnprocessableEntity, Message: "Reference does not exist"}
	}
	return b, nil
}

func (e *Emulator) getRef(c *call) (int, any, *Error) {
	b, err := c.refParam()
	if err != nil {
		return 0, nil, errNotFound
	}
	sha := e.branchSHA(c.repo.gitDir, b)
	if sha == "" {
		return 0, nil, errNotFound
	}
	return http.StatusOK, e.refJSON(c, "refs/heads/"+b, sha), nil
}

func (e *Emulator) matchingRefs(c *call) (int, any, *Error) {
	prefix := strings.TrimPrefix(c.r.PathValue("ref"), "refs/")
	refs := e.refs(c.repo.gitDir)
	var names []string
	for b := range refs {
		if strings.HasPrefix("heads/"+b, prefix) {
			names = append(names, b)
		}
	}
	sort.Strings(names)
	out := []any{}
	for _, b := range names {
		out = append(out, e.refJSON(c, "refs/heads/"+b, refs[b]))
	}
	return http.StatusOK, out, nil
}

// moveRef moves branch b from old ("" to create) to sha, or deletes it
// when sha is "", and updates PRs. c.repo's git lock must be held.
func (e *Emulator) moveRef(c *call, b, sha, old string) *Error {
	before := e.refs(c.repo.gitDir)
	var err error
	if sha == "" {
		_, err = e.runGit(c.repo.gitDir, nil, nil, "update-ref", "-d", "refs/heads/"+b, old)
	} else {
		err = e.updateRef(c.repo.gitDir, b, sha, old)
	}
	if err != nil {
		return &Error{Status: http.StatusUnprocessableEntity, Message: "Reference update failed"}
	}
	e.refsChanged(c.repo, c.actor(), before, e.refs(c.repo.gitDir))
	return nil
}

func (e *Emulator) createRef(c *call) (int, any, *Error) {
	if err := c.need("contents", "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	b, ok := strings.CutPrefix(body.Ref, "refs/heads/")
	if !ok || b == "" {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Reference name must start with 'refs/' and have at least two slashes."}
	}
	if e.branchSHA(c.repo.gitDir, b) != "" {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Reference already exists"}
	}
	if !hexSHA.MatchString(body.SHA) || e.resolve(c.repo.gitDir, body.SHA) == "" {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Object does not exist"}
	}
	if err := e.moveRef(c, b, body.SHA, ""); err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, e.refJSON(c, body.Ref, body.SHA), nil
}

func (e *Emulator) updateRefREST(c *call) (int, any, *Error) {
	if err := c.need("contents", "write"); err != nil {
		return 0, nil, err
	}
	b, err := c.refParam()
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	old := e.branchSHA(c.repo.gitDir, b)
	if old == "" {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Reference does not exist"}
	}
	if e.resolve(c.repo.gitDir, body.SHA) == "" {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Object does not exist"}
	}
	if !body.Force && e.mergeBase(c.repo.gitDir, old, body.SHA) != old {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Update is not a fast forward"}
	}
	if err := e.moveRef(c, b, body.SHA, old); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.refJSON(c, "refs/heads/"+b, body.SHA), nil
}

func (e *Emulator) deleteRef(c *call) (int, any, *Error) {
	if err := c.need("contents", "write"); err != nil {
		return 0, nil, err
	}
	b, err := c.refParam()
	if err != nil {
		return 0, nil, err
	}
	old := e.branchSHA(c.repo.gitDir, b)
	if old == "" {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Reference does not exist"}
	}
	if b == c.repo.defaultBranch {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Cannot delete the default branch"}
	}
	if err := e.moveRef(c, b, "", old); err != nil {
		return 0, nil, err
	}
	return http.StatusNoContent, nil, nil
}

// ---- labels ----

func (e *Emulator) listLabels(c *call) (int, any, *Error) {
	ls := make([]*label, 0, len(c.repo.labels))
	for _, l := range c.repo.labels {
		ls = append(ls, l)
	}
	sort.Slice(ls, func(i, j int) bool { return strings.ToLower(ls[i].name) < strings.ToLower(ls[j].name) })
	lo, hi := c.paginate(len(ls))
	return http.StatusOK, e.labelsJSON(c.repo, ls[lo:hi]), nil
}

func (c *call) label() (*label, *Error) {
	name, _ := url.PathUnescape(c.r.PathValue("name"))
	l := c.repo.labels[strings.ToLower(name)]
	if l == nil {
		return nil, errNotFound
	}
	return l, nil
}

func (e *Emulator) getLabel(c *call) (int, any, *Error) {
	l, err := c.label()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, labelJSON(e, c.repo, l), nil
}

type labelBody struct {
	Name        *string `json:"name"`
	NewName     *string `json:"new_name"`
	Color       *string `json:"color"`
	Description *string `json:"description"`
}

func (b labelBody) apply(l *label) {
	if b.Color != nil {
		l.color = strings.TrimPrefix(*b.Color, "#")
	}
	if b.Description != nil {
		l.description = *b.Description
	}
}

func (e *Emulator) createLabel(c *call) (int, any, *Error) {
	if err := c.need("issues", "write"); err != nil {
		return 0, nil, err
	}
	var b labelBody
	if err := c.decode(&b); err != nil {
		return 0, nil, err
	}
	if b.Name == nil || strings.TrimSpace(*b.Name) == "" {
		return 0, nil, validationFailed(map[string]any{"resource": "Label", "field": "name", "code": "missing_field"})
	}
	if c.repo.labels[strings.ToLower(*b.Name)] != nil {
		return 0, nil, validationFailed(map[string]any{"resource": "Label", "field": "name", "code": "already_exists"})
	}
	l := e.repoLabel(c.repo, *b.Name)
	b.apply(l)
	c.w.Header().Set("Location", labelJSON(e, c.repo, l)["url"].(string))
	return http.StatusCreated, labelJSON(e, c.repo, l), nil
}

func (e *Emulator) updateLabel(c *call) (int, any, *Error) {
	if err := c.need("issues", "write"); err != nil {
		return 0, nil, err
	}
	l, err := c.label()
	if err != nil {
		return 0, nil, err
	}
	var b labelBody
	if err := c.decode(&b); err != nil {
		return 0, nil, err
	}
	if b.NewName != nil && *b.NewName != "" && *b.NewName != l.name {
		if x := c.repo.labels[strings.ToLower(*b.NewName)]; x != nil && x != l {
			return 0, nil, validationFailed(map[string]any{"resource": "Label", "field": "name", "code": "already_exists"})
		}
		delete(c.repo.labels, strings.ToLower(l.name))
		l.name = *b.NewName
		c.repo.labels[strings.ToLower(l.name)] = l
	}
	b.apply(l)
	return http.StatusOK, labelJSON(e, c.repo, l), nil
}

func (e *Emulator) deleteRepoLabel(c *call) (int, any, *Error) {
	if err := c.need("issues", "write"); err != nil {
		return 0, nil, err
	}
	l, err := c.label()
	if err != nil {
		return 0, nil, err
	}
	for _, iss := range c.repo.issues {
		for i, x := range iss.labels {
			if x == l {
				iss.labels = append(iss.labels[:i:i], iss.labels[i+1:]...)
				break
			}
		}
	}
	delete(c.repo.labels, strings.ToLower(l.name))
	return http.StatusNoContent, nil, nil
}

// ---- pull requests ----

func (c *call) pull() (*issue, *Error) {
	iss, err := c.issue()
	if err != nil {
		return nil, err
	}
	if iss.pr == nil {
		return nil, errNotFound
	}
	return iss, nil
}

func (e *Emulator) listPulls(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	q := c.r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	if state != "open" && state != "closed" && state != "all" {
		return 0, nil, validationFailed(map[string]any{"resource": "PullRequest", "field": "state", "code": "invalid"})
	}
	head := q.Get("head")
	headOwner, headRef := "", head
	if o, b, ok := strings.Cut(head, ":"); ok {
		headOwner, headRef = o, b
	}
	base := q.Get("base")
	var prs []*issue
	for _, iss := range c.repo.issues {
		if iss.pr == nil || (state != "all" && iss.state != state) {
			continue
		}
		if head != "" {
			if headOwner != "" && !strings.EqualFold(headOwner, c.repo.owner.login) {
				continue
			}
			if headRef != "" && iss.pr.headRef != headRef {
				continue
			}
		}
		if base != "" && iss.pr.baseRef != base {
			continue
		}
		prs = append(prs, iss)
	}
	sortBy := q.Get("sort")
	if sortBy == "" {
		sortBy = "created"
	}
	// GitHub: desc by default when sorting by created, asc otherwise.
	desc := q.Get("direction") == "desc" || (q.Get("direction") == "" && sortBy == "created")
	sort.SliceStable(prs, func(i, j int) bool {
		a, b := prs[i], prs[j]
		var less bool
		switch sortBy {
		case "updated":
			less = a.updatedAt.Before(b.updatedAt) || (a.updatedAt.Equal(b.updatedAt) && a.number < b.number)
		default:
			less = a.number < b.number
		}
		if desc {
			return !less
		}
		return less
	})
	lo, hi := c.paginate(len(prs))
	out := []any{}
	for _, iss := range prs[lo:hi] {
		out = append(out, e.pullJSON(c.repo, iss, false))
	}
	return http.StatusOK, out, nil
}

func (e *Emulator) createPull(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Draft bool   `json:"draft"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	iss, err := e.openPR(c.repo, c.actor(), body.Title, body.Body, body.Head, body.Base, body.Draft)
	if err != nil {
		return 0, nil, err
	}
	c.w.Header().Set("Location", fmt.Sprintf("%s/repos/%s/pulls/%d", e.api(), c.repo.fullName(), iss.number))
	return http.StatusCreated, e.pullJSON(c.repo, iss, true), nil
}

// rawBody is a response that is not JSON, such as a PR's diff.
type rawBody struct {
	contentType string
	b           []byte
}

func (e *Emulator) getPull(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	// Accept: application/vnd.github.v3.diff or .patch asks for the PR as
	// text, as gh pr diff does.
	accept := c.r.Header.Get("Accept")
	if strings.Contains(accept, ".diff") || strings.Contains(accept, ".patch") {
		mb := e.prMergeBase(c.repo, iss.pr)
		args := []string{"diff", "--full-index", mb, iss.pr.headSHA}
		ctype := "text/x-diff; charset=utf-8"
		if strings.Contains(accept, ".patch") {
			args = []string{"format-patch", "--stdout", mb + ".." + iss.pr.headSHA}
			ctype = "text/x-patch; charset=utf-8"
		}
		out, gerr := e.runGitRaw(c.repo.gitDir, nil, nil, args...)
		if mb == "" || gerr != nil {
			return 0, nil, &Error{Status: http.StatusInternalServerError, Message: "could not compute the diff"}
		}
		return http.StatusOK, rawBody{ctype, out}, nil
	}
	return http.StatusOK, e.pullJSON(c.repo, iss, true), nil
}

// patchPull edits a PR's title, body, state or base, as PATCH /pulls/{n}
// does.
func (e *Emulator) patchPull(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		State *string `json:"state"`
		Base  string  `json:"base"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	act := c.actor()
	if err := e.setBase(c.repo, iss, act, body.Base); err != nil {
		return 0, nil, err
	}
	if err := e.editIssue(c.repo, iss, act, issueEdit{title: body.Title, body: body.Body, state: body.State}); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.pullJSON(c.repo, iss, true), nil
}

func (e *Emulator) listReviewRequests(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, obj{"users": e.usersJSON(iss.pr.requested), "teams": []any{}}, nil
}

// reviewers reads the reviewers of a requested_reviewers call. Each must be
// able to see the repo.
func (e *Emulator) reviewers(c *call) (*issue, []*user, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return nil, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return nil, nil, err
	}
	var body struct {
		Reviewers []string `json:"reviewers"`
	}
	if err := c.decode(&body); err != nil {
		return nil, nil, err
	}
	var us []*user
	for _, login := range body.Reviewers {
		u := e.users[strings.ToLower(login)]
		if u == nil || (c.repo.collaborators[strings.ToLower(login)] == "" && !strings.EqualFold(login, c.repo.owner.login)) {
			return nil, nil, &Error{Status: http.StatusUnprocessableEntity, Message: fmt.Sprintf("Reviews may only be requested from collaborators. One or more of the users or teams you specified is not a collaborator of the %s repository.", c.repo.fullName())}
		}
		us = append(us, u)
	}
	return iss, us, nil
}

func (e *Emulator) postReviewRequests(c *call) (int, any, *Error) {
	iss, us, err := e.reviewers(c)
	if err != nil {
		return 0, nil, err
	}
	for _, u := range us {
		if err := e.requestReview(c.repo, iss, c.actor(), u); err != nil {
			return 0, nil, err
		}
	}
	return http.StatusCreated, e.pullJSON(c.repo, iss, false), nil
}

func (e *Emulator) deleteReviewRequests(c *call) (int, any, *Error) {
	iss, us, err := e.reviewers(c)
	if err != nil {
		return 0, nil, err
	}
	for _, u := range us {
		e.unrequestReview(c.repo, iss, c.actor(), u)
	}
	return http.StatusOK, e.pullJSON(c.repo, iss, false), nil
}

func (e *Emulator) pullFiles(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	files, ferr := e.prFiles(c.repo, iss.pr)
	if ferr != nil {
		return 0, nil, &Error{Status: http.StatusInternalServerError, Message: ferr.Error()}
	}
	lo, hi := c.paginate(len(files))
	out := []any{}
	for _, f := range files[lo:hi] {
		out = append(out, e.fileJSON(c.repo, iss.pr.headSHA, f))
	}
	return http.StatusOK, out, nil
}

func (e *Emulator) mergePull(c *call) (int, any, *Error) {
	if err := c.need("contents", "write"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		CommitTitle   string `json:"commit_title"`
		CommitMessage string `json:"commit_message"`
		SHA           string `json:"sha"`
		MergeMethod   string `json:"merge_method"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	e.pushRace(c.repo, iss)
	sha, err := e.mergePR(c.repo, iss, c.actor(), body.SHA, body.MergeMethod, body.CommitTitle, body.CommitMessage)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, obj{"sha": sha, "merged": true, "message": "Pull Request successfully merged"}, nil
}

// ---- checks ----

func (c *call) commit() (string, *Error) {
	ref, _ := url.PathUnescape(c.r.PathValue("ref"))
	sha := c.e.resolveCommit(c.repo, ref)
	if sha == "" {
		return "", &Error{Status: http.StatusUnprocessableEntity, Message: "No commit found for SHA: " + ref}
	}
	return sha, nil
}

func (e *Emulator) listCheckRuns(c *call) (int, any, *Error) {
	sha, err := c.commit()
	if err != nil {
		return 0, nil, err
	}
	q := c.r.URL.Query()
	var runs []*checkRun
	if q.Get("filter") == "all" {
		for _, cr := range c.repo.checkRuns {
			if cr.sha == sha {
				runs = append(runs, cr)
			}
		}
	} else {
		runs = latestCheckRuns(c.repo, sha)
	}
	var sel []*checkRun
	for _, cr := range runs {
		if n := q.Get("check_name"); n != "" && cr.name != n {
			continue
		}
		if s := q.Get("status"); s != "" && cr.status != s {
			continue
		}
		sel = append(sel, cr)
	}
	// GitHub lists newest first.
	sort.SliceStable(sel, func(i, j int) bool { return sel[i].id > sel[j].id })
	lo, hi := c.paginate(len(sel))
	out := []any{}
	for _, cr := range sel[lo:hi] {
		out = append(out, e.checkRunJSON(c.repo, cr))
	}
	return http.StatusOK, obj{"total_count": len(sel), "check_runs": out}, nil
}

func (e *Emulator) combinedStatus(c *call) (int, any, *Error) {
	sha, err := c.commit()
	if err != nil {
		return 0, nil, err
	}
	sts := latestStatuses(c.repo, sha)
	lo, hi := c.paginate(len(sts))
	out := []any{}
	for _, s := range sts[lo:hi] {
		out = append(out, e.statusJSON(c.repo, s))
	}
	ra := e.api() + "/repos/" + c.repo.fullName()
	return http.StatusOK, obj{
		"state": combinedStatus(sts), "statuses": out, "sha": sha, "total_count": len(sts),
		"repository": e.minimalRepoJSON(c.repo), "commit_url": ra + "/commits/" + sha, "url": ra + "/commits/" + sha + "/status",
	}, nil
}

// ---- actions ----

func (e *Emulator) dispatchWorkflow(c *call) (int, any, *Error) {
	if err := c.need("actions", "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		Ref        string         `json:"ref"`
		Inputs     map[string]any `json:"inputs"`
		RunDetails bool           `json:"return_run_details"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	ru, err := e.dispatch(c.repo, c.actor(), c.r.PathValue("workflow"), body.Ref, body.Inputs)
	if err != nil {
		return 0, nil, err
	}
	if body.RunDetails {
		return http.StatusOK, obj{
			"workflow_run_id": ru.id,
			"run_url":         fmt.Sprintf("%s/repos/%s/actions/runs/%d", e.api(), c.repo.fullName(), ru.id),
			"html_url":        fmt.Sprintf("%s/%s/actions/runs/%d", e.html(), c.repo.fullName(), ru.id),
		}, nil
	}
	return http.StatusNoContent, nil, nil
}

// runParam finds the run named in the URL; a deleted or unknown run is 404.
func (c *call) runParam() (*run, *Error) {
	id, err := c.intParam("id")
	if err != nil {
		return nil, err
	}
	ru := c.repo.run(id)
	if ru == nil {
		return nil, &Error{Status: http.StatusNotFound, Message: "Not Found", doc: "https://docs.github.com/rest/actions/workflow-runs#get-a-workflow-run"}
	}
	return ru, nil
}

func (e *Emulator) cancelRunREST(c *call) (int, any, *Error) {
	if err := c.need("actions", "write"); err != nil {
		return 0, nil, err
	}
	ru, err := c.runParam()
	if err != nil {
		return 0, nil, err
	}
	if err := e.cancelRun(c.repo, ru); err != nil {
		return 0, nil, err
	}
	return http.StatusAccepted, obj{}, nil
}

func (e *Emulator) deleteRunREST(c *call) (int, any, *Error) {
	if err := c.need("actions", "write"); err != nil {
		return 0, nil, err
	}
	ru, err := c.runParam()
	if err != nil {
		return 0, nil, err
	}
	e.deleteRun(c.repo, ru)
	return http.StatusNoContent, nil, nil
}

func (e *Emulator) listJobs(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	ru, err := c.runParam()
	if err != nil {
		return 0, nil, err
	}
	lo, hi := c.paginate(len(ru.jobs))
	out := []any{}
	for _, j := range ru.jobs[lo:hi] {
		out = append(out, e.jobJSON(c.repo, ru, j))
	}
	return http.StatusOK, obj{"total_count": len(ru.jobs), "jobs": out}, nil
}

func (e *Emulator) getRun(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	ru, err := c.runParam()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.runJSON(c.repo, e.lagged(ru)), nil
}

func (e *Emulator) postRepositoryDispatch(c *call) (int, any, *Error) {
	if err := c.need("contents", "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		EventType     string         `json:"event_type"`
		ClientPayload map[string]any `json:"client_payload"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	if err := e.repositoryDispatch(c.repo, c.actor(), body.EventType, body.ClientPayload); err != nil {
		return 0, nil, err
	}
	return http.StatusNoContent, nil, nil
}

// ---- Actions, as gh run and gh workflow read them ----

// repoWorkflows lists the workflows of the default branch, and those runs
// were made for without a file (the stand-in CI runs), by path.
func (e *Emulator) repoWorkflows(r *repo) (paths []string, names map[string]string) {
	names = map[string]string{}
	for _, def := range e.workflowsAt(r, e.branchSHA(r.gitDir, r.defaultBranch)) {
		names[def.path] = def.name
	}
	for _, ru := range r.runs {
		if _, ok := names[ru.path]; !ok {
			names[ru.path] = ru.name
		}
	}
	for p := range names {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, names
}

// workflowParam finds the workflow the URL names, by id or file name.
func (c *call) workflowParam() (string, string, *Error) {
	p := c.e.workflowPath(c.repo, c.r.PathValue("workflow"))
	_, names := c.e.repoWorkflows(c.repo)
	name, ok := names[p]
	if p == "" || !ok {
		return "", "", errNotFound
	}
	return p, name, nil
}

func (e *Emulator) listWorkflows(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	paths, names := e.repoWorkflows(c.repo)
	lo, hi := c.paginate(len(paths))
	out := []any{}
	for _, p := range paths[lo:hi] {
		out = append(out, e.workflowObj(c.repo, e.workflowID(c.repo, p), names[p], p))
	}
	return http.StatusOK, obj{"total_count": len(paths), "workflows": out}, nil
}

func (e *Emulator) getWorkflow(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	p, name, err := c.workflowParam()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.workflowObj(c.repo, e.workflowID(c.repo, p), name, p), nil
}

// enableWorkflow serves both .../enable and .../disable.
func (e *Emulator) enableWorkflow(c *call) (int, any, *Error) {
	if err := c.need("actions", "write"); err != nil {
		return 0, nil, err
	}
	p, _, err := c.workflowParam()
	if err != nil {
		return 0, nil, err
	}
	if c.repo.disabled == nil {
		c.repo.disabled = map[string]bool{}
	}
	if strings.HasSuffix(c.r.URL.Path, "/disable") {
		c.repo.disabled[p] = true
	} else {
		delete(c.repo.disabled, p)
	}
	return http.StatusNoContent, nil, nil
}

// listRuns lists runs newest first, filtered as GitHub filters them: status
// matches a status or a conclusion.
func (e *Emulator) listRuns(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	wf := ""
	if c.r.PathValue("workflow") != "" {
		p, _, err := c.workflowParam()
		if err != nil {
			return 0, nil, err
		}
		wf = p
	}
	q := c.r.URL.Query()
	var runs []*run
	for _, ru := range c.repo.runs {
		switch {
		case wf != "" && ru.path != wf,
			q.Get("branch") != "" && ru.headBranch != q.Get("branch"),
			q.Get("event") != "" && ru.event != q.Get("event"),
			q.Get("actor") != "" && !strings.EqualFold(ru.actor.login, q.Get("actor")),
			q.Get("head_sha") != "" && ru.headSHA != q.Get("head_sha"),
			q.Get("status") != "" && ru.status != q.Get("status") && ru.conclusion != q.Get("status"):
			continue
		}
		runs = append(runs, ru)
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].id > runs[j].id })
	lo, hi := c.paginate(len(runs))
	out := []any{}
	for _, ru := range runs[lo:hi] {
		out = append(out, e.runJSON(c.repo, ru))
	}
	return http.StatusOK, obj{"total_count": len(runs), "workflow_runs": out}, nil
}

func (e *Emulator) rerunREST(c *call) (int, any, *Error) {
	if err := c.need("actions", "write"); err != nil {
		return 0, nil, err
	}
	ru, err := c.runParam()
	if err != nil {
		return 0, nil, err
	}
	if err := e.rerunRun(c.repo, ru); err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, obj{}, nil
}

// jobParam finds the job the URL names, and its run.
func (c *call) jobParam() (*run, *job, *Error) {
	id, err := c.intParam("job")
	if err != nil {
		return nil, nil, err
	}
	for _, ru := range c.repo.runs {
		for _, j := range ru.jobs {
			if j.id == id {
				return ru, j, nil
			}
		}
	}
	return nil, nil, errNotFound
}

func (e *Emulator) getJob(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	ru, j, err := c.jobParam()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.jobJSON(c.repo, ru, j), nil
}

// rerunJobREST reruns the job's whole run: ghemu runs jobs only as a run.
func (e *Emulator) rerunJobREST(c *call) (int, any, *Error) {
	if err := c.need("actions", "write"); err != nil {
		return 0, nil, err
	}
	ru, _, err := c.jobParam()
	if err != nil {
		return 0, nil, err
	}
	if err := e.rerunRun(c.repo, ru); err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, obj{}, nil
}

func (e *Emulator) noArtifacts(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, obj{"total_count": 0, "artifacts": []any{}}, nil
}

// jobLog is a job's log: each step's output under a group header, with
// timestamps as GitHub writes them.
func (e *Emulator) jobLog(j *job) []byte {
	var b bytes.Buffer
	for _, s := range j.steps {
		e.stepLog(&b, s)
	}
	return b.Bytes()
}

func (e *Emulator) stepLog(b *bytes.Buffer, s *jobStep) {
	at := s.startedAt.UTC().Format("2006-01-02T15:04:05.0000000Z")
	fmt.Fprintf(b, "%s ##[group]%s\n", at, s.name)
	for _, line := range strings.SplitAfter(string(s.log), "\n") {
		if line != "" {
			fmt.Fprintf(b, "%s %s", at, strings.TrimSuffix(line, "\n")+"\n")
		}
	}
	fmt.Fprintf(b, "%s ##[endgroup]\n", at)
}

func (e *Emulator) jobLogs(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	_, j, err := c.jobParam()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, rawBody{"text/plain; charset=utf-8", e.jobLog(j)}, nil
}

// runLogs is the run's logs as GitHub zips them: "{n}_{job}.txt" for each
// job, and "{job}/{n}_{step}.txt" for each step.
func (e *Emulator) runLogs(c *call) (int, any, *Error) {
	if err := c.need("actions", "read"); err != nil {
		return 0, nil, err
	}
	ru, err := c.runParam()
	if err != nil {
		return 0, nil, err
	}
	if ru.status != "completed" {
		return 0, nil, errNotFound
	}
	clean := strings.NewReplacer("/", "", ":", "")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name string, b []byte) {
		f, _ := zw.Create(name)
		_, _ = f.Write(b)
	}
	for i, j := range ru.jobs {
		write(fmt.Sprintf("%d_%s.txt", i, clean.Replace(j.name)), e.jobLog(j))
		for n, s := range j.steps {
			var b bytes.Buffer
			e.stepLog(&b, s)
			write(fmt.Sprintf("%s/%d_%s.txt", clean.Replace(j.name), n+1, clean.Replace(s.name)), b.Bytes())
		}
	}
	if err := zw.Close(); err != nil {
		return 0, nil, &Error{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	return http.StatusOK, rawBody{"application/zip", buf.Bytes()}, nil
}

// ---- contents ----

// getContents serves a file (base64, or raw with Accept:
// application/vnd.github.raw) or a directory listing, at ?ref= or the
// default branch.
func (e *Emulator) getContents(c *call) (int, any, *Error) {
	if err := c.need("contents", "read"); err != nil {
		return 0, nil, err
	}
	ref := c.r.URL.Query().Get("ref")
	if ref == "" {
		ref = c.repo.defaultBranch
	}
	sha := e.resolveCommit(c.repo, ref)
	if sha == "" {
		return 0, nil, &Error{Status: http.StatusNotFound, Message: "No commit found for the ref " + ref}
	}
	p := strings.Trim(c.r.PathValue("path"), "/")
	ra := e.api() + "/repos/" + c.repo.fullName()
	entry := func(typ, path, objSHA string, size int) obj {
		u := ra + "/contents/" + path + "?ref=" + url.QueryEscape(ref)
		h := e.html() + "/" + c.repo.fullName() + "/" + map[bool]string{true: "blob", false: "tree"}[typ == "file"] + "/" + ref + "/" + path
		gitURL := ra + "/git/" + map[bool]string{true: "blobs", false: "trees"}[typ == "file"] + "/" + objSHA
		var dl any
		if typ == "file" {
			dl = e.html() + "/" + c.repo.fullName() + "/raw/" + ref + "/" + path
		}
		return obj{
			"type": typ, "name": pathpkg.Base(path), "path": path, "sha": objSHA, "size": size,
			"url": u, "html_url": h, "git_url": gitURL, "download_url": dl,
			"_links": obj{"self": u, "git": gitURL, "html": h},
		}
	}
	spec := sha + ":" + p
	typ, gerr := e.runGit(c.repo.gitDir, nil, nil, "cat-file", "-t", spec)
	if gerr != nil {
		return 0, nil, errNotFound
	}
	if typ == "tree" {
		out, _ := e.runGit(c.repo.gitDir, nil, nil, "ls-tree", "-l", "-z", spec)
		list := []any{}
		for _, line := range strings.Split(out, "\x00") {
			meta, name, ok := strings.Cut(line, "\t")
			f := strings.Fields(meta)
			if !ok || len(f) < 4 {
				continue
			}
			size, _ := strconv.Atoi(f[3])
			kind := map[string]string{"blob": "file", "tree": "dir", "commit": "submodule"}[f[1]]
			list = append(list, entry(kind, strings.TrimPrefix(p+"/"+name, "/"), f[2], size))
		}
		return http.StatusOK, list, nil
	}
	b, _ := e.runGitRaw(c.repo.gitDir, nil, nil, "cat-file", "blob", spec)
	if strings.Contains(c.r.Header.Get("Accept"), ".raw") {
		return http.StatusOK, rawBody{"application/octet-stream", b}, nil
	}
	objSHA, _ := e.runGit(c.repo.gitDir, nil, nil, "rev-parse", spec)
	enc := base64.StdEncoding.EncodeToString(b)
	var lines strings.Builder
	for len(enc) > 60 {
		lines.WriteString(enc[:60] + "\n")
		enc = enc[60:]
	}
	lines.WriteString(enc + "\n")
	o := entry("file", p, objSHA, len(b))
	o["encoding"], o["content"] = "base64", lines.String()
	return http.StatusOK, o, nil
}
