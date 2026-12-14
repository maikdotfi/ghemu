package ghemu

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Handler serves the REST API under /api/v3, ghemu's control API under
// /_ghemu, git at /{owner}/{repo}.git, and the web UI everywhere else.
func (e *Emulator) Handler() http.Handler {
	api := http.NewServeMux()
	e.routes(api)
	ctl := http.NewServeMux()
	e.controlRoutes(ctl)
	ui := http.NewServeMux()
	e.uiRoutes(ui)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/api/v3" || strings.HasPrefix(p, "/api/v3/"):
			api.ServeHTTP(w, r)
		case strings.HasPrefix(p, "/_ghemu/"):
			ctl.ServeHTTP(w, r)
		case strings.HasPrefix(p, "/avatars/u/"):
			e.uiAvatar(w, r)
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
	h.Set("Content-Type", "application/json; charset=utf-8")
	b, _ := json.MarshalIndent(body, "", "  ")
	w.WriteHeader(status)
	_, _ = w.Write(b)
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
		return fmt.Sprintf("<%s%s?%s>; rel=%q", c.e.url, c.r.URL.Path, qq.Encode(), rel)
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

	e.handle(mux, "GET /", tok, func(c *call) (int, any, *Error) {
		return http.StatusOK, obj{"current_user_url": e.api() + "/user"}, nil
	})

	// Apps
	e.handle(mux, "GET /app", jwt, e.getApp)
	e.handle(mux, "GET /repos/{owner}/{repo}/installation", jwt, e.getRepoInstallation)
	e.handle(mux, "POST /app/installations/{id}/access_tokens", jwt, e.createAccessToken)

	// Repos
	e.handle(mux, "GET /repos/{owner}/{repo}", tok, func(c *call) (int, any, *Error) {
		return http.StatusOK, e.repoJSON(c.repo), nil
	})
	e.handle(mux, "GET /repos/{owner}/{repo}/collaborators/{user}/permission", tok, e.getPermission)

	// Issues, labels, comments
	e.handle(mux, "POST /repos/{owner}/{repo}/issues", tok, e.createIssue)
	e.handle(mux, "GET /repos/{owner}/{repo}/issues/{number}", tok, e.getIssue)
	e.handle(mux, "PATCH /repos/{owner}/{repo}/issues/{number}", tok, e.patchIssue)
	e.handle(mux, "POST /repos/{owner}/{repo}/issues/{number}/labels", tok, e.postLabels)
	e.handle(mux, "DELETE /repos/{owner}/{repo}/issues/{number}/labels/{name}", tok, e.deleteLabel)
	e.handle(mux, "POST /repos/{owner}/{repo}/issues/{number}/comments", tok, e.postComment)

	// Pull requests
	e.handle(mux, "GET /repos/{owner}/{repo}/pulls", tok, e.listPulls)
	e.handle(mux, "POST /repos/{owner}/{repo}/pulls", tok, e.createPull)
	e.handle(mux, "GET /repos/{owner}/{repo}/pulls/{number}", tok, e.getPull)
	e.handle(mux, "GET /repos/{owner}/{repo}/pulls/{number}/files", tok, e.pullFiles)
	e.handle(mux, "PUT /repos/{owner}/{repo}/pulls/{number}/merge", routeOpts{auth: authToken, gitLock: true}, e.mergePull)

	// Checks
	e.handle(mux, "GET /repos/{owner}/{repo}/commits/{ref}/check-runs", tok, e.listCheckRuns)
	e.handle(mux, "GET /repos/{owner}/{repo}/commits/{ref}/status", tok, e.combinedStatus)

	// Actions
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/workflows/{workflow}/dispatches", tok, e.dispatchWorkflow)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}", tok, e.getRun)
	e.handle(mux, "DELETE /repos/{owner}/{repo}/actions/runs/{id}", tok, e.deleteRunREST)
	e.handle(mux, "POST /repos/{owner}/{repo}/actions/runs/{id}/cancel", tok, e.cancelRunREST)
	e.handle(mux, "GET /repos/{owner}/{repo}/actions/runs/{id}/jobs", tok, e.listJobs)
	e.handle(mux, "POST /repos/{owner}/{repo}/dispatches", tok, e.postRepositoryDispatch)
}

// ---- Apps ----

func (e *Emulator) getApp(c *call) (int, any, *Error) {
	a := c.app
	return http.StatusOK, obj{
		"id": a.id, "slug": a.slug, "node_id": nodeID("A", a.id), "client_id": a.clientID, "name": a.name,
		"owner": nil, "description": "", "external_url": e.html(), "html_url": e.html() + "/apps/" + a.slug,
		"created_at": ts(a.createdAt), "updated_at": ts(a.createdAt), "permissions": a.perms, "events": []any{},
	}, nil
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
		keep := map[string]bool{}
		for _, n := range want {
			keep[strings.ToLower(n)] = true
		}
		for _, l := range append([]*label(nil), iss.labels...) {
			if !keep[strings.ToLower(l.name)] {
				_ = e.removeLabel(c.repo, iss, act, l.name)
			}
		}
		e.addLabels(c.repo, iss, act, want)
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

func (e *Emulator) getPull(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.pullJSON(c.repo, iss, true), nil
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
