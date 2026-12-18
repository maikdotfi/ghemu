package ghemu

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// REST for commits, comparing two commits, a commit's check suites and
// pull requests, and searching issues.

// emptyTree is git's empty tree, the parent a root commit is diffed against.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// gitUser is the user a commit's author or committer is, by login, as
// ghemu writes them.
func (e *Emulator) gitUser(id identity) *user { return e.users[strings.ToLower(id.name)] }

func commitNodeID(sha string) string { return base64.StdEncoding.EncodeToString([]byte("0C" + sha)) }

// commitJSON is a commit as REST lists it, or with full also its files and
// stats, as GET /commits/{sha} gives it.
func (e *Emulator) commitJSON(r *repo, sha string, full bool) (obj, error) {
	ci, err := e.commitInfo(r.gitDir, sha)
	if err != nil {
		return nil, err
	}
	ra := e.api() + "/repos/" + r.fullName()
	h := e.html() + "/" + r.fullName()
	person := func(id identity) obj { return obj{"name": id.name, "email": id.email, "date": ts(id.when)} }
	parents := []any{}
	for _, p := range ci.parents {
		parents = append(parents, obj{"sha": p, "url": ra + "/commits/" + p, "html_url": h + "/commit/" + p})
	}
	o := obj{
		"sha": ci.sha, "node_id": commitNodeID(ci.sha), "url": ra + "/commits/" + ci.sha, "html_url": h + "/commit/" + ci.sha,
		"comments_url": ra + "/commits/" + ci.sha + "/comments",
		"commit": obj{
			"url": ra + "/git/commits/" + ci.sha, "author": person(ci.author), "committer": person(ci.committer),
			"message": strings.TrimRight(ci.message, "\n"), "tree": obj{"sha": ci.tree, "url": ra + "/git/trees/" + ci.tree},
			"comment_count": 0, "verification": obj{"verified": false, "reason": "unsigned", "signature": nil, "payload": nil, "verified_at": nil},
		},
		"author": e.userJSON(e.gitUser(ci.author)), "committer": e.userJSON(e.gitUser(ci.committer)), "parents": parents,
	}
	if !full {
		return o, nil
	}
	from := emptyTree
	if len(ci.parents) > 0 {
		from = ci.parents[0]
	}
	fcs, err := e.diffFiles(r.gitDir, from, ci.sha)
	if err != nil {
		return nil, err
	}
	files := []any{}
	adds, dels := 0, 0
	for _, f := range fcs {
		adds, dels = adds+f.additions, dels+f.deletions
		files = append(files, e.fileJSON(r, ci.sha, f))
	}
	o["stats"] = obj{"additions": adds, "deletions": dels, "total": adds + dels}
	o["files"] = files
	return o, nil
}

// textDiff answers Accept: application/vnd.github.diff or .patch with
// git's diff or patch from..to; ok is false for JSON.
func (e *Emulator) textDiff(c *call, from, to string) (body rawBody, ok bool, err *Error) {
	accept := c.r.Header.Get("Accept")
	if !strings.Contains(accept, ".diff") && !strings.Contains(accept, ".patch") {
		return rawBody{}, false, nil
	}
	args, ctype := []string{"diff", "--full-index", from, to}, "text/x-diff; charset=utf-8"
	if strings.Contains(accept, ".patch") {
		args, ctype = []string{"format-patch", "--stdout", from + ".." + to}, "text/x-patch; charset=utf-8"
	}
	out, gerr := e.runGitRaw(c.repo.gitDir, nil, nil, args...)
	if gerr != nil {
		return rawBody{}, true, &Error{Status: http.StatusInternalServerError, Message: "could not compute the diff"}
	}
	return rawBody{ctype, out}, true, nil
}

// listCommits lists commits newest first from sha (a branch or commit,
// default the default branch), filtered by path, author, since and until.
func (e *Emulator) listCommits(c *call) (int, any, *Error) {
	q := c.r.URL.Query()
	rev := q.Get("sha")
	if rev == "" {
		rev = c.repo.defaultBranch
	}
	sha := e.resolveCommit(c.repo, rev)
	if sha == "" {
		return 0, nil, errNotFound
	}
	args := []string{"rev-list"}
	if a := q.Get("author"); a != "" {
		args = append(args, "--author="+regexp.QuoteMeta(a))
	}
	for _, k := range []string{"since", "until"} {
		if v := q.Get(k); v != "" {
			args = append(args, "--"+k+"="+v)
		}
	}
	args = append(args, sha, "--")
	if p := q.Get("path"); p != "" {
		args = append(args, p)
	}
	out, err := e.runGit(c.repo.gitDir, nil, nil, args...)
	if err != nil {
		return 0, nil, &Error{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	shas := strings.Fields(out)
	lo, hi := c.paginate(len(shas))
	res := []any{}
	for _, s := range shas[lo:hi] {
		if o, err := e.commitJSON(c.repo, s, false); err == nil {
			res = append(res, o)
		}
	}
	return http.StatusOK, res, nil
}

func (e *Emulator) getCommit(c *call) (int, any, *Error) {
	sha, err := c.commit()
	if err != nil {
		return 0, nil, err
	}
	ci, cerr := e.commitInfo(c.repo.gitDir, sha)
	if cerr != nil {
		return 0, nil, &Error{Status: http.StatusUnprocessableEntity, Message: "No commit found for SHA: " + c.r.PathValue("ref")}
	}
	from := emptyTree
	if len(ci.parents) > 0 {
		from = ci.parents[0]
	}
	if raw, ok, err := e.textDiff(c, from, sha); ok {
		if len(ci.parents) == 0 && err == nil && strings.Contains(c.r.Header.Get("Accept"), ".patch") {
			raw.b, _ = e.runGitRaw(c.repo.gitDir, nil, nil, "format-patch", "--stdout", "--root", sha)
		}
		return http.StatusOK, raw, err
	}
	o, jerr := e.commitJSON(c.repo, sha, true)
	if jerr != nil {
		return 0, nil, &Error{Status: http.StatusInternalServerError, Message: jerr.Error()}
	}
	return http.StatusOK, o, nil
}

// commitPRs are the PRs sha belongs to: one of its commits, or what it was
// merged as. Newest first.
func (e *Emulator) commitPRs(r *repo, sha string) []*issue {
	var out []*issue
	for i := len(r.issues) - 1; i >= 0; i-- {
		iss := r.issues[i]
		if iss.pr == nil {
			continue
		}
		if iss.pr.mergeSHA == sha || iss.pr.headSHA == sha || slices.Contains(e.prCommits(r, iss.pr), sha) {
			out = append(out, iss)
		}
	}
	return out
}

func (e *Emulator) commitPulls(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	sha, err := c.commit()
	if err != nil {
		return 0, nil, err
	}
	prs := e.commitPRs(c.repo, sha)
	lo, hi := c.paginate(len(prs))
	out := []any{}
	for _, iss := range prs[lo:hi] {
		out = append(out, e.pullJSON(c.repo, iss, false))
	}
	return http.StatusOK, out, nil
}

// commitSuites are the first check run of each of sha's check suites,
// newest suite first.
func commitSuites(r *repo, sha string) []*checkRun {
	seen := map[int64]bool{}
	var out []*checkRun
	for _, cr := range r.checkRuns {
		if cr.sha == sha && !seen[cr.suiteID] {
			seen[cr.suiteID] = true
			out = append(out, cr)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].suiteID > out[j].suiteID })
	return out
}

func (e *Emulator) listCheckSuites(c *call) (int, any, *Error) {
	sha, err := c.commit()
	if err != nil {
		return 0, nil, err
	}
	q := c.r.URL.Query()
	var sel []*checkRun
	for _, cr := range commitSuites(c.repo, sha) {
		if a := q.Get("app_id"); a != "" && a != "15368" {
			continue
		}
		if n := q.Get("check_name"); n != "" && !slices.ContainsFunc(suiteRuns(c.repo, cr.suiteID), func(x *checkRun) bool { return x.name == n }) {
			continue
		}
		sel = append(sel, cr)
	}
	lo, hi := c.paginate(len(sel))
	out := []any{}
	for _, cr := range sel[lo:hi] {
		s := e.checkSuiteJSON(c.repo, cr)
		s["repository"] = e.repoJSON(c.repo)
		out = append(out, s)
	}
	return http.StatusOK, obj{"total_count": len(sel), "check_suites": out}, nil
}

// comparison is base...head: where they diverged and how far each went.
type comparison struct {
	spec, base, head, mergeBase string
	ahead, behind               int
	status                      string // identical, ahead, behind, diverged
}

// compareRefs parses "base...head" (or "base..head"), where each side is
// a branch or commit, optionally owner:branch.
func (e *Emulator) compareRefs(r *repo, spec string) (comparison, bool) {
	base, head, ok := strings.Cut(spec, "...")
	if !ok {
		if base, head, ok = strings.Cut(spec, ".."); !ok {
			return comparison{}, false
		}
	}
	side := func(s string) string {
		if o, b, ok := strings.Cut(s, ":"); ok {
			if !strings.EqualFold(o, r.owner.login) {
				return ""
			}
			s = b
		}
		return e.resolveCommit(r, s)
	}
	cmp := comparison{spec: spec, base: side(base), head: side(head)}
	if cmp.base == "" || cmp.head == "" {
		return comparison{}, false
	}
	if cmp.mergeBase = e.mergeBase(r.gitDir, cmp.base, cmp.head); cmp.mergeBase == "" {
		return comparison{}, false
	}
	count := func(to string) int {
		n, _ := e.runGit(r.gitDir, nil, nil, "rev-list", "--count", cmp.mergeBase+".."+to)
		v, _ := strconv.Atoi(n)
		return v
	}
	cmp.ahead, cmp.behind = count(cmp.head), count(cmp.base)
	switch {
	case cmp.ahead == 0 && cmp.behind == 0:
		cmp.status = "identical"
	case cmp.behind == 0:
		cmp.status = "ahead"
	case cmp.ahead == 0:
		cmp.status = "behind"
	default:
		cmp.status = "diverged"
	}
	return cmp, true
}

// compareCommits are the commits of head not in base, oldest first, at
// most 250 as GitHub gives.
func (e *Emulator) compareCommits(r *repo, cmp comparison) []string {
	out, err := e.runGit(r.gitDir, nil, nil, "rev-list", "--reverse", cmp.mergeBase+".."+cmp.head)
	if err != nil {
		return nil
	}
	shas := strings.Fields(out)
	return shas[:min(len(shas), 250)]
}

func (e *Emulator) compare(c *call) (int, any, *Error) {
	spec, _ := url.PathUnescape(c.r.PathValue("basehead"))
	cmp, ok := e.compareRefs(c.repo, spec)
	if !ok {
		return 0, nil, errNotFound
	}
	if raw, ok, err := e.textDiff(c, cmp.mergeBase, cmp.head); ok {
		return http.StatusOK, raw, err
	}
	commits := []any{}
	for _, sha := range e.compareCommits(c.repo, cmp) {
		if o, err := e.commitJSON(c.repo, sha, false); err == nil {
			commits = append(commits, o)
		}
	}
	fcs, err := e.diffFiles(c.repo.gitDir, cmp.mergeBase, cmp.head)
	if err != nil {
		return 0, nil, &Error{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	files := []any{}
	for _, f := range fcs {
		files = append(files, e.fileJSON(c.repo, cmp.head, f))
	}
	baseCommit, _ := e.commitJSON(c.repo, cmp.base, false)
	mbCommit, _ := e.commitJSON(c.repo, cmp.mergeBase, false)
	h := e.html() + "/" + c.repo.fullName() + "/compare/" + spec
	o := c.repo.owner.login
	return http.StatusOK, obj{
		"url": e.api() + "/repos/" + c.repo.fullName() + "/compare/" + spec, "html_url": h,
		"permalink_url": e.html() + "/" + c.repo.fullName() + "/compare/" + o + ":" + cmp.base[:7] + "..." + o + ":" + cmp.head[:7],
		"diff_url":      h + ".diff", "patch_url": h + ".patch",
		"base_commit": baseCommit, "merge_base_commit": mbCommit, "status": cmp.status,
		"ahead_by": cmp.ahead, "behind_by": cmp.behind, "total_commits": cmp.ahead,
		"commits": commits, "files": files,
	}, nil
}

// searchIssuesREST answers GET /search/issues with the qualifiers GraphQL's
// search knows, sorted by sort (created by default, or updated, comments)
// and order.
func (e *Emulator) searchIssuesREST(c *call) (int, any, *Error) {
	q := c.r.URL.Query()
	if strings.TrimSpace(q.Get("q")) == "" {
		return 0, nil, validationFailed(map[string]any{"resource": "Search", "field": "q", "code": "missing"})
	}
	hits := e.searchIssues(c.tok, q.Get("q"))
	asc := q.Get("order") == "asc"
	less := func(a, b *issue) bool {
		switch q.Get("sort") {
		case "updated":
			return a.updatedAt.Before(b.updatedAt)
		case "comments":
			return len(a.comments) < len(b.comments)
		}
		return a.createdAt.Before(b.createdAt) || (a.createdAt.Equal(b.createdAt) && a.number < b.number)
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if asc {
			return less(hits[i].iss, hits[j].iss)
		}
		return less(hits[j].iss, hits[i].iss)
	})
	lo, hi := c.paginate(len(hits))
	items := []any{}
	for _, h := range hits[lo:hi] {
		o := e.issueJSON(h.r, h.iss)
		o["score"] = 1.0
		items = append(items, o)
	}
	return http.StatusOK, obj{"total_count": len(hits), "incomplete_results": false, "search_type": "lexical", "items": items}, nil
}
