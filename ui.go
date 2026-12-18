package ghemu

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The web UI: pages laid out like GitHub's, at GitHub's URLs, so
// the html_url of everything ghemu returns opens in a browser. The templates
// are embedded and the pages use no JavaScript. The pages only read, except
// for the label forms on issues and PRs.

//go:embed ui/*.html
var uiFS embed.FS

// uiPages holds one template per page, each with the layout and partials.
var uiPages = func() map[string]*template.Template {
	base := template.Must(template.New("").Funcs(template.FuncMap{
		"icon": icon, "statusIcon": statusIcon, "statusText": statusText,
		"stateText": stateText, "plural": plural, "inc": func(i int) int { return i + 1 },
	}).ParseFS(uiFS, "ui/layout.html"))
	pages := map[string]*template.Template{}
	names, _ := fs.Glob(uiFS, "ui/*.html")
	for _, n := range names {
		if n != "ui/layout.html" {
			pages[strings.TrimSuffix(path.Base(n), ".html")] = template.Must(template.Must(base.Clone()).ParseFS(uiFS, n))
		}
	}
	return pages
}()

func (e *Emulator) uiRoutes(mux *http.ServeMux) {
	for p, h := range map[string]http.HandlerFunc{
		"/{$}":                                        e.uiHome,
		"/{owner}":                                    e.uiHome,
		"/{owner}/{repo}":                             e.uiTree,
		"/{owner}/{repo}/tree/{rest...}":              e.uiTree,
		"/{owner}/{repo}/blob/{rest...}":              e.uiBlob,
		"/{owner}/{repo}/commits":                     e.uiCommits,
		"/{owner}/{repo}/commits/{rest...}":           e.uiCommits,
		"/{owner}/{repo}/commit/{sha}":                e.uiCommit,
		"/{owner}/{repo}/compare/{rest...}":           e.uiCompare,
		"/{owner}/{repo}/issues":                      e.uiIssues,
		"/{owner}/{repo}/pulls":                       e.uiIssues,
		"/{owner}/{repo}/issues/{n}":                  e.uiIssue,
		"/{owner}/{repo}/pull/{n}":                    e.uiIssue,
		"/{owner}/{repo}/pull/{n}/files":              e.uiIssue,
		"/{owner}/{repo}/actions":                     e.uiActions,
		"/{owner}/{repo}/actions/runs/{id}":           e.uiRun,
		"/{owner}/{repo}/actions/runs/{id}/job/{job}": e.uiRun,
		"/{owner}/{repo}/runs/{id}":                   e.uiCheckRun,
	} {
		mux.HandleFunc("GET "+p, h)
	}
	mux.HandleFunc("POST /{owner}/{repo}/issues/{n}/labels", e.uiLabel)
	mux.HandleFunc("POST /{owner}/{repo}/pull/{n}/labels", e.uiLabel)
}

// uiLabel adds the form's "add" label to an issue or PR, or removes its
// "remove" label, as the repo owner (the UI has no signed-in user), then
// goes back to the page.
func (e *Emulator) uiLabel(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	e.mu.Lock()
	rp := e.repoFor(r.PathValue("owner"), r.PathValue("repo"))
	var iss *issue
	if rp != nil {
		iss = rp.issue(n)
	}
	if iss == nil {
		e.mu.Unlock()
		e.uiNotFound(w)
		return
	}
	act := actor{user: rp.owner}
	if name := strings.TrimSpace(r.FormValue("add")); name != "" {
		e.addLabels(rp, iss, act, []string{name})
	}
	if name := r.FormValue("remove"); name != "" {
		_ = e.removeLabel(rp, iss, act, name) // already gone: nothing to do
	}
	kind := "/issues/"
	if iss.pr != nil {
		kind = "/pull/"
	}
	url := "/" + rp.fullName() + kind + strconv.Itoa(n)
	e.mu.Unlock()
	http.Redirect(w, r, url, http.StatusSeeOther)
}

// ---- rendering ----

type page struct {
	Title string
	Repo  *repoNav // nil outside a repo
	Tab   string   // code, issues, pulls, actions
	Now   time.Time
	D     any
}

// repoNav is what the repo header and its tabs show.
type repoNav struct {
	Owner, Name, FullName, DefaultBranch, CloneURL string
	Private                                        bool
	OpenIssues, OpenPulls, ActiveRuns              int
}

func (e *Emulator) render(w http.ResponseWriter, status int, name string, p page) {
	var buf bytes.Buffer
	if err := uiPages[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (e *Emulator) uiNotFound(w http.ResponseWriter) {
	e.render(w, http.StatusNotFound, "notfound", page{Title: "Page not found · ghemu", Now: e.clock.Now()})
}

// uiRepo finds the request's repo and fills its header. e.mu must be held.
func (e *Emulator) uiRepo(r *http.Request) (*repo, *repoNav) {
	rp := e.repoFor(r.PathValue("owner"), r.PathValue("repo"))
	if rp == nil {
		return nil, nil
	}
	nav := &repoNav{
		Owner: rp.owner.login, Name: rp.name, FullName: rp.fullName(), DefaultBranch: rp.defaultBranch,
		CloneURL: e.url + "/" + rp.fullName() + ".git", Private: rp.private,
	}
	nav.OpenIssues, nav.OpenPulls = openCounts(rp)
	for _, ru := range rp.runs {
		if ru.status != "completed" {
			nav.ActiveRuns++
		}
	}
	return rp, nav
}

func openCounts(rp *repo) (issues, pulls int) {
	for _, i := range rp.issues {
		if i.state != "open" {
			continue
		}
		if i.pr == nil {
			issues++
		} else {
			pulls++
		}
	}
	return issues, pulls
}

// ago prints a time as GitHub does, relative to the emulator's clock.
type ago struct{ T, Now time.Time }

func (a ago) String() string {
	if a.T.IsZero() {
		return ""
	}
	d := a.Now.Sub(a.T)
	n := func(v time.Duration, unit string) string { return plural(int(v), unit) + " ago" }
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return n(d/time.Minute, "minute")
	case d < 24*time.Hour:
		return n(d/time.Hour, "hour")
	case d < 30*24*time.Hour:
		return n(d/(24*time.Hour), "day")
	}
	return "on " + a.T.UTC().Format("Jan 2, 2006")
}

// Full is the exact time, for a tooltip.
func (a ago) Full() string { return a.T.UTC().Format("Jan 2, 2006, 15:04:05 UTC") }

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

func duration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d <= 0:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", d/time.Second)
	case d < time.Hour:
		return fmt.Sprintf("%dm %ds", d/time.Minute, d%time.Minute/time.Second)
	}
	return fmt.Sprintf("%dh %dm", d/time.Hour, d%time.Hour/time.Minute)
}

// ---- views ----

type labelView struct{ Name, Color, FG string }

func newLabel(name, color string) labelView {
	fg := "#1f2328"
	if v, err := strconv.ParseUint(color, 16, 32); err == nil && len(color) == 6 {
		r, g, b := v>>16, v>>8&0xff, v&0xff
		if (r*299+g*587+b*114)/1000 < 150 {
			fg = "#ffffff"
		}
	} else {
		color = "ededed"
	}
	return labelView{Name: name, Color: "#" + color, FG: fg}
}

func labelViews(ls []*label) []labelView {
	var out []labelView
	for _, l := range ls {
		out = append(out, newLabel(l.name, l.color))
	}
	return out
}

type commitRow struct {
	SHA, Short, Subject, Author, URL string
	When                             ago
}

// uiLog returns up to n commits from rev, newest first, touching path if set.
func (e *Emulator) uiLog(dir, base, rev, p string, n int, now time.Time) []commitRow {
	args := []string{"log", "-n", strconv.Itoa(n), "--format=%H%x00%an%x00%at%x00%s%x1e", rev, "--"}
	if p != "" {
		args = append(args, p)
	}
	out, err := e.runGit(dir, nil, nil, args...)
	if err != nil {
		return nil
	}
	var rows []commitRow
	for _, rec := range strings.Split(out, "\x1e") {
		f := strings.SplitN(strings.TrimSpace(rec), "\x00", 4)
		if len(f) != 4 {
			continue
		}
		at, _ := strconv.ParseInt(f[2], 10, 64)
		rows = append(rows, commitRow{SHA: f[0], Short: f[0][:7], Author: f[1], Subject: f[3],
			URL: base + "/commit/" + f[0], When: ago{time.Unix(at, 0), now}})
	}
	return rows
}

// splitRef splits "feature/x/docs/a.md" into a branch and a path, preferring
// the longest branch that matches, as GitHub does. Otherwise the first
// segment is the ref (a commit sha).
func splitRef(branches map[string]string, rest string) (ref, p string) {
	rest = strings.Trim(rest, "/")
	for b := range branches {
		if (rest == b || strings.HasPrefix(rest, b+"/")) && len(b) > len(ref) {
			ref = b
		}
	}
	if ref == "" {
		ref, _, _ = strings.Cut(rest, "/")
	}
	return ref, strings.TrimPrefix(strings.TrimPrefix(rest, ref), "/")
}

func branchList(branches map[string]string, def string) []string {
	out := []string{def}
	for b := range branches {
		if b != def {
			out = append(out, b)
		}
	}
	sort.Strings(out[1:])
	return out
}

type crumb struct{ Name, URL string }

// crumbs links each directory of p; the last one is the page itself.
func crumbs(base, ref, repoName, p string) []crumb {
	out := []crumb{{repoName, base + "/tree/" + ref}}
	if p == "" {
		return out[:1:1]
	}
	parts := strings.Split(p, "/")
	for i, s := range parts {
		out = append(out, crumb{s, base + "/tree/" + ref + "/" + strings.Join(parts[:i+1], "/")})
	}
	out[len(out)-1].URL = ""
	return out
}

type fileView struct {
	Name, Previous, Status string
	Additions, Deletions   int
	Binary                 bool
	Lines                  []diffLine
}

type diffLine struct {
	Kind, Old, New, Text string
	Threads              []threadView // review threads on this line
}

// threadView is a review thread: its place, the diff it quotes, its comments.
type threadView struct {
	Path, Line         string
	Outdated, Resolved bool
	Hunk               []diffLine
	Comments           []threadComment
}

type threadComment struct {
	Author, Body string
	When         ago
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)`)

func fileViews(fcs []fileChange) []fileView {
	var out []fileView
	for _, f := range fcs {
		fv := fileView{Name: f.filename, Previous: f.previous, Status: f.status, Additions: f.additions, Deletions: f.deletions, Binary: f.binary}
		var o, n int
		num := func(p *int) string { *p++; return strconv.Itoa(*p - 1) }
		for _, l := range strings.Split(strings.TrimSuffix(f.patch, "\n"), "\n") {
			switch {
			case l == "" && f.patch == "":
			case strings.HasPrefix(l, "@@"):
				if m := hunkHeader.FindStringSubmatch(l); m != nil {
					o, _ = strconv.Atoi(m[1])
					n, _ = strconv.Atoi(m[2])
				}
				fv.Lines = append(fv.Lines, diffLine{Kind: "hunk", Text: l})
			case strings.HasPrefix(l, "+"):
				fv.Lines = append(fv.Lines, diffLine{Kind: "add", New: num(&n), Text: l})
			case strings.HasPrefix(l, "-"):
				fv.Lines = append(fv.Lines, diffLine{Kind: "del", Old: num(&o), Text: l})
			case strings.HasPrefix(l, `\`):
				fv.Lines = append(fv.Lines, diffLine{Kind: "ctx", Text: l})
			default:
				fv.Lines = append(fv.Lines, diffLine{Kind: "ctx", Old: num(&o), New: num(&n), Text: l})
			}
		}
		out = append(out, fv)
	}
	return out
}

// eventFields are the parts of an event payload the UI reads.
type eventFields struct {
	Number int `json:"number"`
	Issue  *struct {
		Number      int `json:"number"`
		PullRequest any `json:"pull_request"`
	} `json:"issue"`
	PullRequest *struct {
		Number         int    `json:"number"`
		Merged         bool   `json:"merged"`
		MergeCommitSHA string `json:"merge_commit_sha"`
	} `json:"pull_request"`
	Label   *struct{ Name, Color string } `json:"label"`
	Comment *struct {
		Body string `json:"body"`
	} `json:"comment"`
	Review *struct {
		ID int64 `json:"id"`
	} `json:"review"`
	After string `json:"after"`
}

func parseEvent(ev Event) eventFields {
	var f eventFields
	_ = json.Unmarshal(ev.Payload, &f)
	if f.Number == 0 && f.Issue != nil {
		f.Number = f.Issue.Number
	}
	if f.Number == 0 && f.PullRequest != nil {
		f.Number = f.PullRequest.Number
	}
	return f
}

// ---- home and owner pages ----

type homeView struct {
	Owner  string
	Repos  []repoRow
	Events []eventRow
}

type repoRow struct {
	FullName, DefaultBranch string
	Private                 bool
	Updated                 ago
	OpenIssues, OpenPulls   int
}

type eventRow struct {
	Seq                            int64
	Repo, Name, Action, Actor, URL string
	Number                         int
	ByGitHubToken                  bool
	When                           ago
}

func (e *Emulator) uiHome(w http.ResponseWriter, r *http.Request) {
	owner := r.PathValue("owner")
	e.mu.Lock()
	now := e.clock.Now()
	v := homeView{}
	if owner != "" {
		u := e.users[strings.ToLower(owner)]
		if u == nil {
			e.mu.Unlock()
			e.uiNotFound(w)
			return
		}
		v.Owner = u.login
	}
	for _, rp := range e.repos {
		if owner != "" && !strings.EqualFold(rp.owner.login, owner) {
			continue
		}
		row := repoRow{FullName: rp.fullName(), DefaultBranch: rp.defaultBranch, Private: rp.private, Updated: ago{rp.pushedAt, now}}
		row.OpenIssues, row.OpenPulls = openCounts(rp)
		v.Repos = append(v.Repos, row)
	}
	for i := len(e.events) - 1; i >= 0 && len(v.Events) < 50; i-- {
		ev := e.events[i]
		if owner != "" && !strings.HasPrefix(strings.ToLower(ev.Repo), strings.ToLower(owner)+"/") {
			continue
		}
		f := parseEvent(ev)
		row := eventRow{Seq: ev.Seq, Repo: ev.Repo, Name: ev.Name, Action: ev.Action, Actor: ev.Actor,
			ByGitHubToken: ev.ByGitHubToken, When: ago{ev.At, now}, URL: "/" + ev.Repo}
		switch {
		case f.Number > 0:
			row.Number = f.Number
			row.URL += "/issues/" + strconv.Itoa(f.Number)
		case ev.RunID > 0:
			row.URL += "/actions/runs/" + strconv.FormatInt(ev.RunID, 10)
		}
		v.Events = append(v.Events, row)
	}
	e.mu.Unlock()
	sort.Slice(v.Repos, func(i, j int) bool {
		return strings.ToLower(v.Repos[i].FullName) < strings.ToLower(v.Repos[j].FullName)
	})
	title := "ghemu"
	if v.Owner != "" {
		title = v.Owner + " · ghemu"
	}
	e.render(w, http.StatusOK, "home", page{Title: title, Now: now, D: v})
}

// ---- code ----

type treeView struct {
	Ref, Path, Up      string
	BranchURL          string // where the branch menu's links go
	Branches           []string
	Crumbs             []crumb
	Entries            []treeEntry
	Last               commitRow
	Commits            int
	ReadmeName, Readme string
}

type treeEntry struct {
	Name, URL string
	Dir       bool
}

// uiCode looks up the repo, ref and path of a tree or blob page.
func (e *Emulator) uiCode(w http.ResponseWriter, r *http.Request) (rp *repo, nav *repoNav, branches map[string]string, ref, p, sha string, now time.Time, ok bool) {
	e.mu.Lock()
	rp, nav = e.uiRepo(r)
	now = e.clock.Now()
	e.mu.Unlock()
	if rp == nil {
		e.uiNotFound(w)
		return
	}
	branches = e.refs(rp.gitDir)
	ref = nav.DefaultBranch
	if rest := r.PathValue("rest"); rest != "" {
		ref, p = splitRef(branches, rest)
	}
	if sha = e.resolve(rp.gitDir, ref); sha == "" {
		e.uiNotFound(w)
		return
	}
	return rp, nav, branches, ref, p, sha, now, true
}

func (e *Emulator) uiTree(w http.ResponseWriter, r *http.Request) {
	rp, nav, branches, ref, p, sha, now, ok := e.uiCode(w, r)
	if !ok {
		return
	}
	base := "/" + nav.FullName
	treeish := sha
	if p != "" {
		treeish = sha + ":" + p
		typ, err := e.runGit(rp.gitDir, nil, nil, "cat-file", "-t", treeish)
		if err != nil {
			e.uiNotFound(w)
			return
		}
		if typ == "blob" {
			http.Redirect(w, r, base+"/blob/"+ref+"/"+p, http.StatusFound)
			return
		}
	}
	out, err := e.runGitRaw(rp.gitDir, nil, nil, "ls-tree", "-z", treeish)
	if err != nil {
		e.uiNotFound(w)
		return
	}
	v := treeView{Ref: ref, Path: p, BranchURL: base + "/tree", Branches: branchList(branches, nav.DefaultBranch), Crumbs: crumbs(base, ref, nav.Name, p)}
	if p != "" {
		v.Up = base + "/tree/" + ref
		if d := path.Dir(p); d != "." {
			v.Up += "/" + d
		}
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, name, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) < 2 {
			continue
		}
		full := path.Join(p, name)
		ent := treeEntry{Name: name, Dir: f[1] == "tree", URL: base + "/blob/" + ref + "/" + full}
		if ent.Dir {
			ent.URL = base + "/tree/" + ref + "/" + full
		}
		if f[1] == "blob" && v.Readme == "" && strings.HasPrefix(strings.ToLower(name), "readme") {
			b, _ := e.showFile(rp.gitDir, sha, full)
			v.ReadmeName, v.Readme = name, string(b)
		}
		v.Entries = append(v.Entries, ent)
	}
	sort.SliceStable(v.Entries, func(i, j int) bool { return v.Entries[i].Dir && !v.Entries[j].Dir })
	if log := e.uiLog(rp.gitDir, base, sha, p, 1, now); len(log) > 0 {
		v.Last = log[0]
	}
	n, _ := e.runGit(rp.gitDir, nil, nil, "rev-list", "--count", sha)
	v.Commits, _ = strconv.Atoi(n)
	title := nav.FullName
	if p != "" {
		title = nav.FullName + "/" + p + " at " + ref
	}
	e.render(w, http.StatusOK, "tree", page{Title: title + " · ghemu", Repo: nav, Tab: "code", Now: now, D: v})
}

type blobView struct {
	Ref, Path, Size string
	BranchURL       string
	Branches        []string
	Crumbs          []crumb
	Last            commitRow
	Binary          bool
	Lines           []string
}

func (e *Emulator) uiBlob(w http.ResponseWriter, r *http.Request) {
	rp, nav, branches, ref, p, sha, now, ok := e.uiCode(w, r)
	if !ok {
		return
	}
	base := "/" + nav.FullName
	if p == "" {
		http.Redirect(w, r, base+"/tree/"+ref, http.StatusFound)
		return
	}
	b, ok := e.showFile(rp.gitDir, sha, p)
	if !ok {
		e.uiNotFound(w)
		return
	}
	v := blobView{Ref: ref, Path: p, BranchURL: base + "/tree", Branches: branchList(branches, nav.DefaultBranch), Crumbs: crumbs(base, ref, nav.Name, p),
		Binary: bytes.IndexByte(b, 0) >= 0, Size: plural(len(b), "byte")}
	if !v.Binary && len(b) > 0 {
		v.Lines = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	if log := e.uiLog(rp.gitDir, base, sha, p, 1, now); len(log) > 0 {
		v.Last = log[0]
	}
	e.render(w, http.StatusOK, "blob", page{Title: nav.FullName + "/" + p + " at " + ref + " · ghemu", Repo: nav, Tab: "code", Now: now, D: v})
}

type commitsView struct {
	Ref       string
	BranchURL string
	Branches  []string
	Days      []commitDay
}

type commitDay struct {
	Day     string
	Commits []commitRow
}

func (e *Emulator) uiCommits(w http.ResponseWriter, r *http.Request) {
	rp, nav, branches, ref, _, sha, now, ok := e.uiCode(w, r)
	if !ok {
		return
	}
	v := commitsView{Ref: ref, BranchURL: "/" + nav.FullName + "/commits", Branches: branchList(branches, nav.DefaultBranch)}
	for _, c := range e.uiLog(rp.gitDir, "/"+nav.FullName, sha, "", 100, now) {
		day := c.When.T.UTC().Format("Jan 2, 2006")
		if len(v.Days) == 0 || v.Days[len(v.Days)-1].Day != day {
			v.Days = append(v.Days, commitDay{Day: day})
		}
		d := &v.Days[len(v.Days)-1]
		d.Commits = append(d.Commits, c)
	}
	e.render(w, http.StatusOK, "commits", page{Title: "Commits · " + nav.FullName + " · ghemu", Repo: nav, Tab: "code", Now: now, D: v})
}

type commitView struct {
	SHA, Subject, Body, Author string
	When                       ago
	Parents                    []crumb
	Files                      []fileView
	Additions, Deletions       int
}

func (e *Emulator) uiCommit(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	rp, nav := e.uiRepo(r)
	now := e.clock.Now()
	e.mu.Unlock()
	var sha string
	if rp != nil {
		sha = e.resolve(rp.gitDir, r.PathValue("sha"))
	}
	if sha == "" {
		e.uiNotFound(w)
		return
	}
	ci, err := e.commitInfo(rp.gitDir, sha)
	if err != nil {
		e.uiNotFound(w)
		return
	}
	from := emptyTree
	if len(ci.parents) > 0 {
		from = ci.parents[0]
	}
	fcs, _ := e.diffFiles(rp.gitDir, from, sha)
	v := commitView{SHA: sha, Subject: ci.subject, Body: strings.TrimSpace(strings.TrimPrefix(ci.message, ci.subject)),
		Author: ci.author.name, When: ago{ci.author.when, now}, Files: fileViews(fcs)}
	for _, p := range ci.parents {
		v.Parents = append(v.Parents, crumb{p[:7], "/" + nav.FullName + "/commit/" + p})
	}
	for _, f := range v.Files {
		v.Additions += f.Additions
		v.Deletions += f.Deletions
	}
	e.render(w, http.StatusOK, "commit", page{Title: ci.subject + " · " + nav.FullName + "@" + sha[:7] + " · ghemu", Repo: nav, Tab: "code", Now: now, D: v})
}

// ---- issues and pull requests ----

// issueKind names an issue's state for its icon and badge.
func issueKind(iss *issue) string {
	if p := iss.pr; p != nil {
		switch {
		case p.merged:
			return "pr-merged"
		case iss.state == "closed":
			return "pr-closed"
		case p.draft:
			return "pr-draft"
		}
		return "pr-open"
	}
	switch {
	case iss.state == "open":
		return "issue-open"
	case iss.stateReason == "not_planned":
		return "issue-notplanned"
	}
	return "issue-closed"
}

type issuesView struct {
	Pulls        bool
	State        string
	Open, Closed int
	Items        []issueRow
}

type issueRow struct {
	Number         int
	Title, Author  string
	Kind, URL      string
	Labels         []labelView
	Comments       int
	Opened, Closed ago
}

func (e *Emulator) uiIssues(w http.ResponseWriter, r *http.Request) {
	pulls := strings.HasSuffix(r.URL.Path, "/pulls")
	state := r.URL.Query().Get("state")
	if state != "closed" {
		state = "open"
	}
	e.mu.Lock()
	rp, nav := e.uiRepo(r)
	if rp == nil {
		e.mu.Unlock()
		e.uiNotFound(w)
		return
	}
	now := e.clock.Now()
	v := issuesView{Pulls: pulls, State: state}
	for i := len(rp.issues) - 1; i >= 0; i-- {
		iss := rp.issues[i]
		if (iss.pr != nil) != pulls {
			continue
		}
		if iss.state == "open" {
			v.Open++
		} else {
			v.Closed++
		}
		if iss.state != state {
			continue
		}
		row := issueRow{Number: iss.number, Title: iss.title, Author: iss.user.login, Kind: issueKind(iss),
			Labels: labelViews(iss.labels), Comments: len(iss.comments), Opened: ago{iss.createdAt, now}}
		row.URL = fmt.Sprintf("/%s/issues/%d", nav.FullName, iss.number)
		if iss.pr != nil {
			row.URL = fmt.Sprintf("/%s/pull/%d", nav.FullName, iss.number)
			if iss.pr.mergedAt != nil {
				row.Closed = ago{*iss.pr.mergedAt, now}
			}
		}
		if iss.closedAt != nil && row.Closed.T.IsZero() {
			row.Closed = ago{*iss.closedAt, now}
		}
		v.Items = append(v.Items, row)
	}
	e.mu.Unlock()
	tab, title := "issues", "Issues"
	if pulls {
		tab, title = "pulls", "Pull requests"
	}
	e.render(w, http.StatusOK, "issues", page{Title: title + " · " + nav.FullName + " · ghemu", Repo: nav, Tab: tab, Now: now, D: v})
}

type issueView struct {
	Number              int
	Title, Author, Body string
	Kind, URL           string
	Opened              ago
	Comments            int
	Labels              []labelView
	Participants        []string
	Timeline            []timelineItem
	PR                  *prView
}

type timelineItem struct {
	Kind, Actor, Body string // Kind: comment, labeled, unlabeled, closed, reopened, merged, pushed, reviewed
	When              ago
	Label             labelView
	SHA, Short, URL   string
	State             string       // a review's
	Threads           []threadView // the threads a review started
}

type prView struct {
	Head, Base, HeadSHA string
	Open, Merged        bool
	MergedBy            string
	MergedAt            ago
	Commits             int
	Files               []fileView
	Checks              []checkView
	ChecksState         string // pending, success, failure
	Blocking            string // the first check that is not passing
	ShowFiles           bool
}

type checkView struct{ Name, Status, Conclusion, Description, URL string }

func (e *Emulator) uiIssue(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	wantPull := strings.Contains(r.URL.Path, "/pull/")
	e.mu.Lock()
	rp, nav := e.uiRepo(r)
	var iss *issue
	if rp != nil {
		iss = rp.issue(n)
	}
	if iss == nil {
		e.mu.Unlock()
		e.uiNotFound(w)
		return
	}
	base := "/" + nav.FullName
	if (iss.pr != nil) != wantPull {
		e.mu.Unlock()
		kind := "/issues/"
		if iss.pr != nil {
			kind = "/pull/"
		}
		http.Redirect(w, r, base+kind+strconv.Itoa(n), http.StatusFound)
		return
	}
	now := e.clock.Now()
	v := issueView{Number: n, Title: iss.title, Author: iss.user.login, Body: iss.body, Kind: issueKind(iss),
		Opened: ago{iss.createdAt, now}, Comments: len(iss.comments), Labels: labelViews(iss.labels), Participants: []string{iss.user.login}}
	v.URL = fmt.Sprintf("%s/issues/%d", base, n)
	seen := map[string]bool{iss.user.login: true}
	byReview, byLine := e.uiThreads(rp, iss, now)
	for _, ev := range e.events {
		if !strings.EqualFold(ev.Repo, nav.FullName) || (ev.Name != "issues" && ev.Name != "pull_request" && ev.Name != "issue_comment" && ev.Name != "pull_request_review") {
			continue
		}
		f := parseEvent(ev)
		if f.Number != n {
			continue
		}
		it := timelineItem{Kind: ev.Action, Actor: ev.Actor, When: ago{ev.At, now}}
		switch {
		case ev.Name == "issue_comment" && ev.Action == "created" && f.Comment != nil:
			it.Kind, it.Body = "comment", f.Comment.Body
		case ev.Name == "pull_request_review":
			rv := iss.pr.review(f.Review.ID)
			if rv == nil || (rv.body == "" && rv.state == "COMMENTED" && len(byReview[rv]) == 0) {
				continue // a reply, shown in its thread
			}
			it.Kind, it.State, it.Body, it.Threads = "reviewed", rv.state, rv.body, byReview[rv]
		case (ev.Action == "labeled" || ev.Action == "unlabeled") && f.Label != nil:
			it.Label = newLabel(f.Label.Name, f.Label.Color)
		case ev.Action == "closed" && f.PullRequest != nil && f.PullRequest.Merged:
			it.Kind, it.SHA = "merged", f.PullRequest.MergeCommitSHA
		case ev.Action == "closed", ev.Action == "reopened":
		case ev.Action == "synchronize":
			it.Kind, it.SHA = "pushed", f.After
		default:
			continue
		}
		if len(it.SHA) >= 7 {
			it.Short, it.URL = it.SHA[:7], base+"/commit/"+it.SHA
		}
		if !seen[ev.Actor] {
			seen[ev.Actor] = true
			v.Participants = append(v.Participants, ev.Actor)
		}
		v.Timeline = append(v.Timeline, it)
	}
	var baseSHA string
	if p := iss.pr; p != nil {
		v.URL = fmt.Sprintf("%s/pull/%d", base, n)
		pv := &prView{Head: p.headRef, Base: p.baseRef, HeadSHA: p.headSHA, Open: iss.state == "open", Merged: p.merged,
			ShowFiles: strings.HasSuffix(r.URL.Path, "/files")}
		if p.mergedBy != nil {
			pv.MergedBy = p.mergedBy.login
		}
		if p.mergedAt != nil {
			pv.MergedAt = ago{*p.mergedAt, now}
		}
		for _, c := range latestCheckRuns(rp, p.headSHA) {
			cv := checkView{Name: c.name, Status: c.status, Conclusion: c.conclusion, Description: c.title}
			if c.runID != 0 {
				cv.URL = fmt.Sprintf("%s/actions/runs/%d", base, c.runID)
			}
			pv.Checks = append(pv.Checks, cv)
		}
		for _, s := range latestStatuses(rp, p.headSHA) {
			cv := checkView{Name: s.context, Status: "completed", Conclusion: s.state, Description: s.description, URL: s.targetURL}
			switch s.state {
			case "pending":
				cv.Status, cv.Conclusion = "pending", ""
			case "error":
				cv.Conclusion = "failure"
			}
			pv.Checks = append(pv.Checks, cv)
		}
		state, blocking := e.mergeChecks(rp, p.headSHA)
		pv.ChecksState, pv.Blocking = string(state), blocking
		v.PR = pv
		baseSHA = p.baseAtMerge
	}
	e.mu.Unlock()

	tab := "issues"
	if pv := v.PR; pv != nil {
		tab = "pulls"
		if baseSHA == "" {
			baseSHA = e.branchSHA(rp.gitDir, pv.Base)
		}
		if mb := e.mergeBase(rp.gitDir, baseSHA, pv.HeadSHA); mb != "" {
			c, _ := e.runGit(rp.gitDir, nil, nil, "rev-list", "--count", mb+".."+pv.HeadSHA)
			pv.Commits, _ = strconv.Atoi(c)
			fcs, _ := e.diffFiles(rp.gitDir, mb, pv.HeadSHA)
			pv.Files = fileViews(fcs)
			for i := range pv.Files {
				for j, l := range pv.Files[i].Lines {
					side, n := "RIGHT", l.New
					if l.Kind == "del" {
						side, n = "LEFT", l.Old
					}
					pv.Files[i].Lines[j].Threads = byLine[pv.Files[i].Name+"\x00"+side+n]
				}
			}
		}
	}
	e.render(w, http.StatusOK, "issue", page{Title: fmt.Sprintf("%s · #%d · %s · ghemu", v.Title, n, nav.FullName), Repo: nav, Tab: tab, Now: now, D: v})
}

// uiThreads are the PR's submitted review threads, by the review that
// started each, and by the line of the current diff each is on
// ("path\x00SIDE<line>") unless outdated. e.mu must be held.
func (e *Emulator) uiThreads(rp *repo, iss *issue, now time.Time) (map[*review][]threadView, map[string][]threadView) {
	byReview, byLine := map[*review][]threadView{}, map[string][]threadView{}
	if iss.pr == nil {
		return byReview, byLine
	}
	for _, t := range prThreads(iss.pr, nil) {
		root := t.root
		a := e.anchorOf(rp, iss.pr, root)
		tv := threadView{Path: root.path, Outdated: a.outdated, Resolved: root.resolvedBy != nil}
		if root.line > 0 {
			tv.Line = strconv.Itoa(root.line)
		}
		hunk := strings.Split(root.diffHunk, "\n")
		for _, l := range hunk[max(0, len(hunk)-4):] {
			kind := "ctx"
			switch {
			case l == "":
				continue
			case strings.HasPrefix(l, "@@"):
				kind = "hunk"
			case strings.HasPrefix(l, "+"):
				kind = "add"
			case strings.HasPrefix(l, "-"):
				kind = "del"
			}
			tv.Hunk = append(tv.Hunk, diffLine{Kind: kind, Text: l})
		}
		for _, rc := range t.comments {
			tv.Comments = append(tv.Comments, threadComment{Author: rc.user.login, Body: rc.body, When: ago{rc.createdAt, now}})
		}
		byReview[root.review] = append(byReview[root.review], tv)
		if !a.outdated && root.subject == "line" {
			k := root.path + "\x00" + root.side + strconv.Itoa(a.line)
			byLine[k] = append(byLine[k], tv)
		}
	}
	return byReview, byLine
}

type compareView struct {
	Base, Head, Status   string
	Ahead, Behind        int
	Commits              []commitRow
	Files                []fileView
	Additions, Deletions int
}

// uiCompare is /compare/{base}...{head}: the commits of head not in base,
// and the diff from where they diverged.
func (e *Emulator) uiCompare(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	rp, nav := e.uiRepo(r)
	now := e.clock.Now()
	var cmp comparison
	ok := false
	spec := strings.TrimSuffix(strings.TrimSuffix(r.PathValue("rest"), ".diff"), ".patch")
	if rp != nil {
		cmp, ok = e.compareRefs(rp, spec)
	}
	e.mu.Unlock()
	if !ok {
		e.uiNotFound(w)
		return
	}
	base, head, _ := strings.Cut(spec, "...")
	if head == "" {
		base, head, _ = strings.Cut(spec, "..")
	}
	v := compareView{Base: base, Head: head, Status: cmp.status, Ahead: cmp.ahead, Behind: cmp.behind}
	rows := e.uiLog(rp.gitDir, "/"+nav.FullName, cmp.mergeBase+".."+cmp.head, "", 250, now)
	for i := len(rows) - 1; i >= 0; i-- {
		v.Commits = append(v.Commits, rows[i])
	}
	fcs, _ := e.diffFiles(rp.gitDir, cmp.mergeBase, cmp.head)
	v.Files = fileViews(fcs)
	for _, f := range v.Files {
		v.Additions += f.Additions
		v.Deletions += f.Deletions
	}
	e.render(w, http.StatusOK, "compare", page{Title: "Comparing " + spec + " · " + nav.FullName + " · ghemu", Repo: nav, Tab: "code", Now: now, D: v})
}

// ---- Actions ----

type actionsView struct {
	Workflow  string // the selected workflow's path; "" for all
	Workflows []crumb
	Runs      []runRow
}

type runRow struct {
	ID                                int64
	Number                            int
	Title, Name, Event, Branch, Actor string
	Status, Conclusion, URL, Duration string
	Created                           ago
}

func (e *Emulator) runRow(base string, ru *run, now time.Time) runRow {
	end := now
	if ru.status == "completed" {
		end = ru.updatedAt
	}
	return runRow{ID: ru.id, Number: ru.runNumber, Title: ru.displayTitle, Name: ru.name, Event: ru.event,
		Branch: ru.headBranch, Actor: ru.actor.login, Status: ru.status, Conclusion: ru.conclusion,
		URL: fmt.Sprintf("%s/actions/runs/%d", base, ru.id), Duration: duration(end.Sub(ru.createdAt)), Created: ago{ru.createdAt, now}}
}

func (e *Emulator) uiActions(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	rp, nav := e.uiRepo(r)
	if rp == nil {
		e.mu.Unlock()
		e.uiNotFound(w)
		return
	}
	now := e.clock.Now()
	base := "/" + nav.FullName
	v := actionsView{Workflow: r.URL.Query().Get("workflow")}
	names := map[string]string{}
	var paths []string
	add := func(p, name string) {
		if _, ok := names[p]; !ok {
			names[p] = name
			paths = append(paths, p)
		}
	}
	for _, d := range e.workflowsAt(rp, e.branchSHA(rp.gitDir, rp.defaultBranch)) {
		add(d.path, d.name)
	}
	for i := len(rp.runs) - 1; i >= 0; i-- {
		ru := rp.runs[i]
		add(ru.path, ru.name)
		if v.Workflow == "" || ru.path == v.Workflow {
			v.Runs = append(v.Runs, e.runRow(base, ru, now))
		}
	}
	e.mu.Unlock()
	sort.Slice(paths, func(i, j int) bool { return strings.ToLower(names[paths[i]]) < strings.ToLower(names[paths[j]]) })
	for _, p := range paths {
		v.Workflows = append(v.Workflows, crumb{names[p], p})
	}
	e.render(w, http.StatusOK, "actions", page{Title: "Actions · " + nav.FullName + " · ghemu", Repo: nav, Tab: "actions", Now: now, D: v})
}

type runView struct {
	runRow
	Workflow, SHA, Group string
	Attempt              int
	Jobs                 []jobView
	Job                  *jobView // the job whose steps are shown
}

type jobView struct {
	ID                                  int64
	Name, Status, Conclusion, URL, Took string
	Steps                               []stepView
}

type stepView struct {
	N                              int
	Name, Status, Conclusion, Took string
}

func took(status string, start, end, now time.Time) string {
	switch status {
	case "completed":
		return duration(end.Sub(start))
	case "in_progress":
		return duration(now.Sub(start))
	}
	return ""
}

func (e *Emulator) uiRun(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	jobID, _ := strconv.ParseInt(r.PathValue("job"), 10, 64)
	e.mu.Lock()
	rp, nav := e.uiRepo(r)
	var ru *run
	if rp != nil {
		ru = rp.run(id)
	}
	if ru == nil {
		e.mu.Unlock()
		e.uiNotFound(w)
		return
	}
	now := e.clock.Now()
	base := "/" + nav.FullName
	v := runView{runRow: e.runRow(base, ru, now), Workflow: ru.path, SHA: ru.headSHA, Group: ru.group, Attempt: ru.attempt}
	for _, j := range ru.jobs {
		jv := jobView{ID: j.id, Name: j.name, Status: j.status, Conclusion: j.conclusion,
			URL: fmt.Sprintf("%s/job/%d", v.URL, j.id), Took: took(j.status, j.startedAt, j.completedAt, now)}
		for i, s := range j.steps {
			jv.Steps = append(jv.Steps, stepView{N: i + 1, Name: s.name, Status: s.status, Conclusion: s.conclusion,
				Took: took(s.status, s.startedAt, s.completedAt, now)})
		}
		v.Jobs = append(v.Jobs, jv)
	}
	e.mu.Unlock()
	for i := range v.Jobs {
		if v.Jobs[i].ID == jobID || (jobID == 0 && i == 0) {
			v.Job = &v.Jobs[i]
		}
	}
	if jobID != 0 && v.Job == nil {
		e.uiNotFound(w)
		return
	}
	e.render(w, http.StatusOK, "run", page{Title: v.Title + " · " + nav.FullName + " · ghemu", Repo: nav, Tab: "actions", Now: now, D: v})
}

// uiCheckRun opens a check run's html_url: its stand-in CI run, if it has one.
func (e *Emulator) uiCheckRun(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	e.mu.Lock()
	rp, nav := e.uiRepo(r)
	var runID int64
	if rp != nil {
		for _, c := range rp.checkRuns {
			if c.id == id {
				runID = c.runID
			}
		}
	}
	e.mu.Unlock()
	if runID == 0 {
		e.uiNotFound(w)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/%s/actions/runs/%d", nav.FullName, runID), http.StatusFound)
}

// ---- avatars ----

// uiAvatar draws the avatar at a user's avatar_url (/avatars/u/{id}), or
// /avatars/u/{login}: their initial on a colour of their own.
func (e *Emulator) uiAvatar(w http.ResponseWriter, r *http.Request) {
	login := strings.TrimPrefix(r.URL.Path, "/avatars/u/")
	if id, err := strconv.ParseInt(login, 10, 64); err == nil {
		e.mu.Lock()
		for _, u := range e.users {
			if u.id == id {
				login = u.login
			}
		}
		e.mu.Unlock()
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(login)))
	letter := "?"
	if login != "" {
		letter = strings.ToUpper(string([]rune(login)[:1]))
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "max-age=3600")
	fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64" viewBox="0 0 64 64">`+
		`<rect width="64" height="64" fill="hsl(%d,45%%,52%%)"/>`+
		`<text x="32" y="43" font-family="-apple-system,Segoe UI,Helvetica,Arial,sans-serif" font-size="30" font-weight="600" fill="#fff" text-anchor="middle">%s</text></svg>`,
		h.Sum32()%360, html.EscapeString(letter))
}

// ---- icons (GitHub's Octicons, 16px) ----

var octicons = map[string]string{
	"repo":             `<path d="M2 2.5A2.5 2.5 0 0 1 4.5 0h8.75a.75.75 0 0 1 .75.75v12.5a.75.75 0 0 1-.75.75h-2.5a.75.75 0 0 1 0-1.5h1.75v-2h-8a1 1 0 0 0-.714 1.7.75.75 0 1 1-1.072 1.05A2.495 2.495 0 0 1 2 11.5Zm10.5-1h-8a1 1 0 0 0-1 1v6.708A2.486 2.486 0 0 1 4.5 9h8ZM5 12.25a.25.25 0 0 1 .25-.25h3.5a.25.25 0 0 1 .25.25v3.25a.25.25 0 0 1-.4.2l-1.45-1.087a.249.249 0 0 0-.3 0L5.4 15.7a.25.25 0 0 1-.4-.2Z"/>`,
	"code":             `<path d="m11.28 3.22 4.25 4.25a.75.75 0 0 1 0 1.06l-4.25 4.25a.749.749 0 0 1-1.275-.326.749.749 0 0 1 .215-.734L13.94 8l-3.72-3.72a.749.749 0 0 1 .326-1.275.749.749 0 0 1 .734.215Zm-6.56 0a.751.751 0 0 1 1.042.018.751.751 0 0 1 .018 1.042L2.06 8l3.72 3.72a.749.749 0 0 1-.326 1.275.749.749 0 0 1-.734-.215L.47 8.53a.75.75 0 0 1 0-1.06Z"/>`,
	"issue-opened":     `<path d="M8 9.5a1.5 1.5 0 1 0 0-3 1.5 1.5 0 0 0 0 3Z"/><path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0Z"/>`,
	"issue-closed":     `<path d="M11.28 6.78a.75.75 0 0 0-1.06-1.06L7.25 8.69 5.78 7.22a.75.75 0 0 0-1.06 1.06l2 2a.75.75 0 0 0 1.06 0l3.5-3.5Z"/><path d="M16 8A8 8 0 1 1 0 8a8 8 0 0 1 16 0Zm-1.5 0a6.5 6.5 0 1 0-13 0 6.5 6.5 0 0 0 13 0Z"/>`,
	"skip":             `<path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 0 0 10.535 5.096l-9.131-9.131A6.472 6.472 0 0 0 1.5 8Zm6.5-6.5a6.472 6.472 0 0 0-4.035 1.404l9.131 9.131A6.5 6.5 0 0 0 8 1.5Z"/>`,
	"git-pull-request": `<path d="M1.5 3.25a2.25 2.25 0 1 1 3 2.122v5.256a2.251 2.251 0 1 1-1.5 0V5.372A2.25 2.25 0 0 1 1.5 3.25Zm5.677-.177L9.573.677A.25.25 0 0 1 10 .854V2.5h1A2.5 2.5 0 0 1 13.5 5v5.628a2.251 2.251 0 1 1-1.5 0V5a1 1 0 0 0-1-1h-1v1.646a.25.25 0 0 1-.427.177L7.177 3.427a.25.25 0 0 1 0-.354ZM3.75 2.5a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm0 9.5a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Zm8.25.75a.75.75 0 1 0 1.5 0 .75.75 0 0 0-1.5 0Z"/>`,
	"git-merge":        `<path d="M5.45 5.154A4.25 4.25 0 0 0 9.25 7.5h1.378a2.251 2.251 0 1 1 0 1.5H9.25A5.734 5.734 0 0 1 5 7.123v3.505a2.25 2.25 0 1 1-1.5 0V5.372a2.25 2.25 0 1 1 1.95-.218ZM4.25 13.5a.75.75 0 1 0 0-1.5.75.75 0 0 0 0 1.5Zm8.5-4.5a.75.75 0 1 0 0-1.5.75.75 0 0 0 0 1.5ZM5 3.25a.75.75 0 1 0 0 .005V3.25Z"/>`,
	"play":             `<path d="M8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0ZM1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0Zm4.879-2.773 4.264 2.559a.25.25 0 0 1 0 .428l-4.264 2.559A.25.25 0 0 1 6 10.559V5.442a.25.25 0 0 1 .379-.215Z"/>`,
	"file":             `<path d="M2 1.75C2 .784 2.784 0 3.75 0h6.586c.464 0 .909.184 1.237.513l2.914 2.914c.329.328.513.773.513 1.237v9.586A1.75 1.75 0 0 1 13.25 16h-9.5A1.75 1.75 0 0 1 2 14.25Zm1.75-.25a.25.25 0 0 0-.25.25v12.5c0 .138.112.25.25.25h9.5a.25.25 0 0 0 .25-.25V6h-2.75A1.75 1.75 0 0 1 9 4.25V1.5Zm6.75.062V4.25c0 .138.112.25.25.25h2.688l-.011-.013-2.914-2.914-.013-.011Z"/>`,
	"file-directory":   `<path d="M1.75 1A1.75 1.75 0 0 0 0 2.75v10.5C0 14.216.784 15 1.75 15h12.5A1.75 1.75 0 0 0 16 13.25v-8.5A1.75 1.75 0 0 0 14.25 3H7.5a.25.25 0 0 1-.2-.1l-.9-1.2C6.07 1.26 5.55 1 5 1H1.75Z"/>`,
	"check":            `<path d="M13.78 4.22a.75.75 0 0 1 0 1.06l-7.25 7.25a.75.75 0 0 1-1.06 0L2.22 9.28a.751.751 0 0 1 .018-1.042.751.751 0 0 1 1.042-.018L6 10.94l6.72-6.72a.75.75 0 0 1 1.06 0Z"/>`,
	"x":                `<path d="M3.72 3.72a.75.75 0 0 1 1.06 0L8 6.94l3.22-3.22a.749.749 0 0 1 1.275.326.749.749 0 0 1-.215.734L9.06 8l3.22 3.22a.749.749 0 0 1-.326 1.275.749.749 0 0 1-.734-.215L8 9.06l-3.22 3.22a.751.751 0 0 1-1.042-.018.751.751 0 0 1-.018-1.042L6.94 8 3.72 4.78a.75.75 0 0 1 0-1.06Z"/>`,
	"dot-fill":         `<path d="M8 4a4 4 0 1 1 0 8 4 4 0 0 1 0-8Z"/>`,
	"git-branch":       `<path d="M9.5 3.25a2.25 2.25 0 1 1 3 2.122V6A2.5 2.5 0 0 1 10 8.5H6a1 1 0 0 0-1 1v1.128a2.251 2.251 0 1 1-1.5 0V5.372a2.25 2.25 0 1 1 1.5 0v1.836A2.493 2.493 0 0 1 6 7h4a1 1 0 0 0 1-1v-.628A2.25 2.25 0 0 1 9.5 3.25Zm-6 0a.75.75 0 1 0 1.5 0 .75.75 0 0 0-1.5 0Zm8.25-.75a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5ZM4.25 12a.75.75 0 1 0 0 1.5.75.75 0 0 0 0-1.5Z"/>`,
	"history":          `<path d="m.427 1.927 1.215 1.215a8.002 8.002 0 1 1-1.6 5.685.75.75 0 1 1 1.493-.154 6.5 6.5 0 1 0 1.18-4.458l1.358 1.358A.25.25 0 0 1 3.896 6H.25A.25.25 0 0 1 0 5.75V2.104a.25.25 0 0 1 .427-.177ZM7.75 4a.75.75 0 0 1 .75.75v2.992l2.028.812a.75.75 0 0 1-.557 1.392l-2.5-1A.751.751 0 0 1 7 8.25v-3.5A.75.75 0 0 1 7.75 4Z"/>`,
	"git-commit":       `<path d="M11.93 8.5a4.002 4.002 0 0 1-7.86 0H.75a.75.75 0 0 1 0-1.5h3.32a4.002 4.002 0 0 1 7.86 0h3.32a.75.75 0 0 1 0 1.5Zm-1.43-.75a2.5 2.5 0 1 0-5 0 2.5 2.5 0 0 0 5 0Z"/>`,
	"comment":          `<path d="M1 2.75C1 1.784 1.784 1 2.75 1h10.5c.966 0 1.75.784 1.75 1.75v7.5A1.75 1.75 0 0 1 13.25 12H9.06l-2.573 2.573A1.458 1.458 0 0 1 4 13.543V12H2.75A1.75 1.75 0 0 1 1 10.25Zm1.75-.25a.25.25 0 0 0-.25.25v7.5c0 .138.112.25.25.25h2a.75.75 0 0 1 .75.75v2.19l2.72-2.72a.749.749 0 0 1 .53-.22h4.5a.25.25 0 0 0 .25-.25v-7.5a.25.25 0 0 0-.25-.25Z"/>`,
	"tag":              `<path d="M1 7.775V2.75C1 1.784 1.784 1 2.75 1h5.025c.464 0 .91.184 1.238.513l6.25 6.25a1.75 1.75 0 0 1 0 2.474l-5.026 5.026a1.75 1.75 0 0 1-2.474 0l-6.25-6.25A1.752 1.752 0 0 1 1 7.775Zm1.5 0c0 .066.026.13.073.177l6.25 6.25a.25.25 0 0 0 .354 0l5.025-5.025a.25.25 0 0 0 0-.354l-6.25-6.25a.25.25 0 0 0-.177-.073H2.75a.25.25 0 0 0-.25.25ZM6 5a1 1 0 1 1 0 2 1 1 0 0 1 0-2Z"/>`,
	"triangle-down":    `<path d="m4.427 7.427 3.396 3.396a.25.25 0 0 0 .354 0l3.396-3.396A.25.25 0 0 0 11.396 7H4.604a.25.25 0 0 0-.177.427Z"/>`,
}

func icon(name string) template.HTML {
	return template.HTML(`<svg class="octicon" width="16" height="16" viewBox="0 0 16 16" aria-hidden="true">` + octicons[name] + `</svg>`)
}

// statusIcon is the icon of a run, job, step or check: a status and, once
// completed, a conclusion.
func statusIcon(status, conclusion string) template.HTML {
	name, class := "dot-fill", "c-pending"
	if status == "completed" {
		switch conclusion {
		case "success":
			name, class = "check", "c-success"
		case "failure", "timed_out", "startup_failure", "action_required":
			name, class = "x", "c-failure"
		default:
			name, class = "skip", "c-muted"
		}
	}
	return template.HTML(`<span class="`+class+`">`) + icon(name) + "</span>"
}

func statusText(status, conclusion string) string {
	if status == "completed" {
		status = conclusion
	}
	if status == "" {
		return ""
	}
	return strings.ToUpper(status[:1]) + strings.ReplaceAll(status[1:], "_", " ")
}

func stateText(kind string) string {
	switch kind {
	case "issue-open", "pr-open":
		return "Open"
	case "pr-merged":
		return "Merged"
	case "pr-draft":
		return "Draft"
	}
	return "Closed"
}

// Each issue or PR state (issueKind) has its icon under the same name.
func init() {
	octicons["issue-notplanned"] = octicons["skip"]
	octicons["pr-open"] = octicons["git-pull-request"]
	octicons["pr-draft"] = octicons["git-pull-request"]
	octicons["pr-closed"] = octicons["git-pull-request"]
	octicons["pr-merged"] = octicons["git-merge"]
	octicons["issue-open"] = octicons["issue-opened"]
}
