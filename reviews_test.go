package ghemu_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/maikdotfi/ghemu"
)

// notes is a ten-line file on main; the PR changes line 5 and adds line
// 11, so its patch is one hunk, from line 2 (old and new) to 10 and 11:
//
//	0 @@ -2,9 +2,10 @@   5 +L5      10  l10
//	1  l2                6  l6      11 +l11
//	2  l3   3  l4        7  l7
//	        4 -l5        8,9 l8, l9
var notes = func() string {
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&b, "l%d\n", i)
	}
	return b.String()
}()

func reviewWorld(t *testing.T) (*world, int, string) {
	t.Helper()
	w := newWorld(t, func(o *ghemu.Options, ro *ghemu.RepoOptions) {
		o.MaxPerPage = 0
		ro.Files["notes.txt"] = notes
		ro.Collaborators["bob"] = "write"
	})
	changed := strings.Replace(notes, "l5\n", "L5\n", 1) + "l11\n"
	pr, sha := w.openPR("feature", map[string]string{"notes.txt": changed})
	return w, pr, sha
}

type reviewComment struct {
	ID                  int64
	Body, Path, Side    string
	Position            *int
	OriginalPosition    *int   `json:"original_position"`
	Line                *int   `json:"line"`
	OriginalLine        *int   `json:"original_line"`
	StartLine           *int   `json:"start_line"`
	CommitID            string `json:"commit_id"`
	OriginalCommitID    string `json:"original_commit_id"`
	DiffHunk            string `json:"diff_hunk"`
	InReplyTo           int64  `json:"in_reply_to_id"`
	PullRequestReviewID int64  `json:"pull_request_review_id"`
}

func intp(p *int) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprint(*p)
}

// Review comments are placed on the diff as GitHub places them, follow the
// PR to a new head while their file is unchanged, and go outdated once it
// changes.
func TestReviewComments(t *testing.T) {
	w, pr, sha := reviewWorld(t)
	alice := w.emu.PersonalToken("alice", "")
	base := fmt.Sprintf("/repos/%s/pulls/%d", repoName, pr)
	post := func(body map[string]any, status int) reviewComment {
		t.Helper()
		var rc reviewComment
		w.mustJSON(w.call("POST", base+"/comments", alice, body), status, &rc)
		return rc
	}

	onL5 := post(map[string]any{"body": "why upper?", "commit_id": sha, "path": "notes.txt", "line": 5, "side": "RIGHT"}, 201)
	if intp(onL5.Position) != "5" || intp(onL5.Line) != "5" || onL5.Side != "RIGHT" || onL5.CommitID != sha {
		t.Errorf("comment on +L5: position %s line %s side %s commit %s", intp(onL5.Position), intp(onL5.Line), onL5.Side, onL5.CommitID)
	}
	if h := strings.Split(onL5.DiffHunk, "\n"); len(h) != 6 || !strings.HasPrefix(h[0], "@@ -2,9 +2,10 @@") || h[4] != "-l5" || h[5] != "+L5" {
		t.Errorf("diff_hunk %q, want the hunk from its header to +L5", onL5.DiffHunk)
	}
	if old := post(map[string]any{"body": "was lower", "path": "notes.txt", "line": 5, "side": "LEFT"}, 201); intp(old.Position) != "4" {
		t.Errorf("comment on -l5: position %s, want 4", intp(old.Position))
	}
	if byPos := post(map[string]any{"body": "new line", "path": "notes.txt", "position": 11}, 201); intp(byPos.Line) != "11" || byPos.Side != "RIGHT" {
		t.Errorf("comment at position 11: line %s side %s, want 11 RIGHT", intp(byPos.Line), byPos.Side)
	}
	if multi := post(map[string]any{"body": "these", "path": "notes.txt", "start_line": 3, "line": 5}, 201); intp(multi.StartLine) != "3" {
		t.Errorf("multi-line comment: start_line %s", intp(multi.StartLine))
	}
	w.wantStatus(w.call("POST", base+"/comments", alice, map[string]any{"body": "x", "path": "notes.txt", "line": 1}), 422)
	w.wantStatus(w.call("POST", base+"/comments", alice, map[string]any{"body": "x", "path": "README.md", "line": 1}), 422)

	// Replies, both ways, join the thread and copy where it is.
	reply := post(map[string]any{"body": "convention", "in_reply_to": onL5.ID}, 201)
	var reply2 reviewComment
	w.mustJSON(w.call("POST", fmt.Sprintf("%s/comments/%d/replies", base, reply.ID), w.token, map[string]any{"body": "ok"}), 201, &reply2)
	if reply.InReplyTo != onL5.ID || reply2.InReplyTo != onL5.ID || reply2.Path != "notes.txt" || intp(reply2.Line) != "5" {
		t.Errorf("replies: %+v %+v, want both in reply to %d on line 5", reply, reply2, onL5.ID)
	}
	if reply.PullRequestReviewID == 0 || reply.PullRequestReviewID == onL5.PullRequestReviewID {
		t.Errorf("a reply gets a review of its own, as on GitHub: %d, first %d", reply.PullRequestReviewID, onL5.PullRequestReviewID)
	}

	// Edit and delete by id.
	cu := fmt.Sprintf("/repos/%s/pulls/comments/%d", repoName, reply2.ID)
	var edited reviewComment
	w.mustJSON(w.call("PATCH", cu, w.token, map[string]any{"body": "ok, fine"}), 200, &edited)
	w.mustJSON(w.call("GET", cu, w.token, nil), 200, &edited)
	if edited.Body != "ok, fine" {
		t.Errorf("edited body %q", edited.Body)
	}
	w.wantStatus(w.call("DELETE", cu, w.token, nil), 204)
	w.wantStatus(w.call("GET", cu, w.token, nil), 404)
	for _, a := range []string{"created", "edited", "deleted"} {
		lastEvent(t, w, "pull_request_review_comment", a)
	}

	list := func() map[int64]reviewComment {
		t.Helper()
		var all []reviewComment
		w.mustJSON(w.call("GET", base+"/comments?per_page=100", alice, nil), 200, &all)
		m := map[int64]reviewComment{}
		for _, rc := range all {
			m[rc.ID] = rc
		}
		return m
	}
	if n := len(list()); n != 5 {
		t.Errorf("%d comments, want 5", n)
	}

	// A push that leaves notes.txt alone moves the thread to the new head.
	head2, err := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "feature", Files: map[string]string{"other.txt": "x\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if rc := list()[onL5.ID]; rc.CommitID != head2 || rc.OriginalCommitID != sha || intp(rc.Position) != "5" || intp(rc.Line) != "5" {
		t.Errorf("after an unrelated push: commit %s (head %s), original %s, position %s, line %s", rc.CommitID, head2, rc.OriginalCommitID, intp(rc.Position), intp(rc.Line))
	}
	// Changing notes.txt makes it outdated: no position or line.
	changed := strings.Replace(strings.Replace(notes, "l5\n", "L5\n", 1), "l3\n", "L3\n", 1) + "l11\n"
	if _, err := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "feature", Files: map[string]string{"notes.txt": changed}}); err != nil {
		t.Fatal(err)
	}
	if rc := list()[onL5.ID]; rc.Position != nil || rc.Line != nil || intp(rc.OriginalLine) != "5" || intp(rc.OriginalPosition) != "5" || rc.CommitID != sha {
		t.Errorf("outdated: position %s line %s original_line %s original_position %s commit %s", intp(rc.Position), intp(rc.Line), intp(rc.OriginalLine), intp(rc.OriginalPosition), rc.CommitID)
	}

	// Comparing the old head to the new shows what the pushes changed.
	var cmp struct {
		Status       string
		AheadBy      int `json:"ahead_by"`
		BehindBy     int `json:"behind_by"`
		TotalCommits int `json:"total_commits"`
		Files        []struct{ Filename string }
		Commits      []struct{ SHA string }
		HTMLURL      string               `json:"html_url"`
		MergeBaseSHA struct{ SHA string } `json:"merge_base_commit"`
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/compare/"+sha+"..."+head2, w.token, nil), 200, &cmp)
	if cmp.Status != "ahead" || cmp.AheadBy != 1 || cmp.BehindBy != 0 || len(cmp.Files) != 1 || cmp.Files[0].Filename != "other.txt" ||
		len(cmp.Commits) != 1 || cmp.Commits[0].SHA != head2 || cmp.MergeBaseSHA.SHA != sha {
		t.Errorf("compare old...new head: %+v", cmp)
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/compare/feature...main", w.token, nil), 200, &cmp)
	if cmp.Status != "behind" || cmp.BehindBy != 3 || cmp.AheadBy != 0 {
		t.Errorf("compare feature...main: %s ahead %d behind %d, want behind by 3", cmp.Status, cmp.AheadBy, cmp.BehindBy)
	}
	w.wantStatus(w.call("GET", "/repos/"+repoName+"/compare/main...nope", w.token, nil), 404)
	if body := uiGet(t, cmp.HTMLURL); !strings.Contains(body, "Comparing changes") {
		t.Errorf("compare page: %.300s", body)
	}
}

func uiGet(t *testing.T, url string) string {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		t.Fatalf("GET %s: %d", url, res.StatusCode)
	}
	return string(b)
}

// A review is pending until submitted: only its author sees it and its
// comments, and submitting announces them. Requested reviewers come off
// the list when they review.
func TestReviewsAndReviewers(t *testing.T) {
	w, pr, _ := reviewWorld(t)
	alice := w.emu.PersonalToken("alice", "")
	bob := w.emu.PersonalToken("bob", "")
	base := fmt.Sprintf("/repos/%s/pulls/%d", repoName, pr)

	var simple struct {
		RequestedReviewers []struct{ Login string } `json:"requested_reviewers"`
	}
	w.mustJSON(w.call("POST", base+"/requested_reviewers", w.token, map[string]any{"reviewers": []string{"alice", "bob"}}), 201, &simple)
	if len(simple.RequestedReviewers) != 2 {
		t.Errorf("requested %+v", simple.RequestedReviewers)
	}
	w.wantStatus(w.call("POST", base+"/requested_reviewers", w.token, map[string]any{"reviewers": []string{"mallory"}}), 422)
	w.mustJSON(w.call("DELETE", base+"/requested_reviewers", w.token, map[string]any{"reviewers": []string{"bob"}}), 200, &simple)
	if len(simple.RequestedReviewers) != 1 || simple.RequestedReviewers[0].Login != "alice" {
		t.Errorf("after removing bob: %+v", simple.RequestedReviewers)
	}

	type reviewT struct {
		ID    int64
		State string
	}
	var pending reviewT
	w.mustJSON(w.call("POST", base+"/reviews", alice, map[string]any{"body": "some notes",
		"comments": []map[string]any{{"path": "notes.txt", "line": 11, "body": "trailing"}}}), 200, &pending)
	if pending.State != "PENDING" {
		t.Fatalf("review without event: %s, want PENDING", pending.State)
	}
	count := func(tok string) (reviews, comments int) {
		var rs []reviewT
		var cs []reviewComment
		w.mustJSON(w.call("GET", base+"/reviews", tok, nil), 200, &rs)
		w.mustJSON(w.call("GET", base+"/comments", tok, nil), 200, &cs)
		return len(rs), len(cs)
	}
	if r, c := count(bob); r != 0 || c != 0 {
		t.Errorf("bob sees %d reviews, %d comments of alice's pending review", r, c)
	}
	if r, c := count(alice); r != 1 || c != 1 {
		t.Errorf("alice sees %d reviews, %d comments of her pending review", r, c)
	}
	evs := len(w.emu.Events(0))
	var done reviewT
	w.mustJSON(w.call("POST", fmt.Sprintf("%s/reviews/%d/events", base, pending.ID), alice, map[string]any{"event": "REQUEST_CHANGES"}), 200, &done)
	if done.State != "CHANGES_REQUESTED" {
		t.Errorf("submitted: %s", done.State)
	}
	var names []string
	for _, ev := range w.emu.Events(0)[evs:] {
		names = append(names, ev.Name+"."+ev.Action)
	}
	if fmt.Sprint(names) != "[pull_request_review_comment.created pull_request_review.submitted]" {
		t.Errorf("events on submit: %v", names)
	}
	if r, c := count(bob); r != 1 || c != 1 {
		t.Errorf("after submit bob sees %d reviews, %d comments", r, c)
	}
	var rc []reviewComment
	w.mustJSON(w.call("GET", fmt.Sprintf("%s/reviews/%d/comments", base, pending.ID), bob, nil), 200, &rc)
	if len(rc) != 1 || rc[0].Body != "trailing" {
		t.Errorf("review comments %+v", rc)
	}
	w.mustJSON(w.call("GET", base+"/requested_reviewers", w.token, nil), 200, &struct{}{})
	var full struct {
		Title, Body, State string
		RequestedReviewers []any `json:"requested_reviewers"`
		ReviewComments     int   `json:"review_comments"`
	}
	w.mustJSON(w.call("PATCH", base, w.token, map[string]any{"title": "Renamed", "body": "new body"}), 200, &full)
	if full.Title != "Renamed" || full.Body != "new body" || len(full.RequestedReviewers) != 0 || full.ReviewComments != 1 {
		t.Errorf("PATCH PR: %+v", full)
	}
	w.mustJSON(w.call("PATCH", base, w.token, map[string]any{"state": "closed"}), 200, &full)
	if full.State != "closed" {
		t.Errorf("PATCH state closed: %s", full.State)
	}
	w.wantStatus(w.call("POST", base+"/reviews", bob, map[string]any{"event": "COMMENT", "body": "late"}), 422)
}

// Commits list and read with their files and stats, name the PRs they
// belong to, and list their check suites.
func TestCommitsAndSuites(t *testing.T) {
	w, pr, sha := reviewWorld(t)
	w.emu.SetStatus(repoName, sha, ghemu.Status{Context: "ext", State: "success"})
	if _, err := w.emu.AddCheckRun(repoName, sha, ghemu.CheckRun{Name: "lint"}); err != nil {
		t.Fatal(err)
	}
	var list []struct {
		SHA    string
		Commit struct{ Message string }
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits?sha=feature&per_page=10", w.token, nil), 200, &list)
	if len(list) != 2 || list[0].SHA != sha || list[0].Commit.Message != "work on feature" {
		t.Errorf("commits on feature: %+v", list)
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits?sha=feature&path=README.md", w.token, nil), 200, &list)
	if len(list) != 1 || list[0].SHA == sha {
		t.Errorf("commits touching README.md: %+v", list)
	}
	var c struct {
		Stats struct{ Additions, Deletions, Total int }
		Files []struct {
			Filename, Status, Patch string
		}
		Author struct{ Login string }
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits/"+sha, w.token, nil), 200, &c)
	if c.Stats.Additions != 2 || c.Stats.Deletions != 1 || c.Stats.Total != 3 || len(c.Files) != 1 || c.Files[0].Filename != "notes.txt" || c.Author.Login != "alice" {
		t.Errorf("commit: %+v", c)
	}
	var pulls []struct{ Number int }
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits/"+sha+"/pulls", w.token, nil), 200, &pulls)
	if len(pulls) != 1 || pulls[0].Number != pr {
		t.Errorf("commit pulls: %+v", pulls)
	}
	var suites struct {
		TotalCount  int `json:"total_count"`
		CheckSuites []struct {
			Status             string
			LatestCheckRunsCnt int `json:"latest_check_runs_count"`
		} `json:"check_suites"`
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits/feature/check-suites", w.token, nil), 200, &suites)
	if suites.TotalCount != 1 || suites.CheckSuites[0].Status != "queued" {
		t.Errorf("check suites: %+v", suites)
	}
	req, _ := http.NewRequest("GET", w.emu.APIURL()+"/repos/"+repoName+"/commits/"+sha, nil)
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("Accept", "application/vnd.github.diff")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(b), "+L5") {
		t.Errorf("commit as a diff: %s", b)
	}
}

// Reactions count on issues and comments, once per person and content;
// single issue comments read and edit by id.
func TestReactionsAndIssueComments(t *testing.T) {
	w := newWorld(t)
	alice := w.emu.PersonalToken("alice", "")
	n, _ := w.alice.OpenIssue(repoName, "Issue", "body")
	cid, _ := w.alice.Comment(repoName, n, "first")
	ib := fmt.Sprintf("/repos/%s/issues/%d", repoName, n)
	cb := fmt.Sprintf("/repos/%s/issues/comments/%d", repoName, cid)

	w.wantStatus(w.call("POST", ib+"/reactions", alice, map[string]any{"content": "heart"}), 201)
	w.wantStatus(w.call("POST", ib+"/reactions", alice, map[string]any{"content": "heart"}), 200)
	w.wantStatus(w.call("POST", ib+"/reactions", w.token, map[string]any{"content": "+1"}), 201)
	w.wantStatus(w.call("POST", ib+"/reactions", alice, map[string]any{"content": "love"}), 422)
	var rx struct{ ID int64 }
	w.mustJSON(w.call("POST", cb+"/reactions", alice, map[string]any{"content": "rocket"}), 201, &rx)
	var iss struct {
		Reactions map[string]any
	}
	w.mustJSON(w.call("GET", ib, w.token, nil), 200, &iss)
	if iss.Reactions["total_count"] != 2.0 || iss.Reactions["heart"] != 1.0 || iss.Reactions["+1"] != 1.0 {
		t.Errorf("issue reactions %v", iss.Reactions)
	}
	var hearts []struct{ Content string }
	w.mustJSON(w.call("GET", ib+"/reactions?content=heart", w.token, nil), 200, &hearts)
	if len(hearts) != 1 {
		t.Errorf("hearts %+v", hearts)
	}

	var cm struct {
		Body      string
		Reactions map[string]any
	}
	w.mustJSON(w.call("PATCH", cb, alice, map[string]any{"body": "edited"}), 200, &cm)
	w.mustJSON(w.call("GET", cb, w.token, nil), 200, &cm)
	if cm.Body != "edited" || cm.Reactions["rocket"] != 1.0 {
		t.Errorf("comment %+v", cm)
	}
	lastEvent(t, w, "issue_comment", "edited")
	w.wantStatus(w.call("DELETE", fmt.Sprintf("%s/reactions/%d", cb, rx.ID), w.token, nil), 404) // not the token's
	w.wantStatus(w.call("DELETE", fmt.Sprintf("%s/reactions/%d", cb, rx.ID), alice, nil), 204)
	w.wantStatus(w.call("GET", fmt.Sprintf("/repos/%s/issues/comments/999", repoName), w.token, nil), 404)
}

// GET /search/issues filters with the qualifiers agents use.
func TestSearchIssues(t *testing.T) {
	w, pr, _ := reviewWorld(t)
	bug, _ := w.alice.OpenIssue(repoName, "Crash on save", "", "bug")
	other, _ := w.alice.OpenIssue(repoName, "Docs", "ask @bob")
	w.alice.Close(repoName, other)
	w.wantStatus(w.call("POST", fmt.Sprintf("/repos/%s/pulls/%d/requested_reviewers", repoName, pr), w.token, map[string]any{"reviewers": []string{"bob"}}), 201)
	if _, err := w.emu.As("bob").Comment(repoName, bug, "me too"); err != nil {
		t.Fatal(err)
	}
	search := func(q string) []int {
		t.Helper()
		var res struct {
			TotalCount int `json:"total_count"`
			Items      []struct{ Number int }
		}
		w.mustJSON(w.call("GET", "/search/issues?q="+strings.ReplaceAll(q, " ", "+"), w.token, nil), 200, &res)
		var ns []int
		for _, it := range res.Items {
			ns = append(ns, it.Number)
		}
		if res.TotalCount != len(ns) {
			t.Errorf("%q: total_count %d for %d items", q, res.TotalCount, len(ns))
		}
		return ns
	}
	for q, want := range map[string][]int{
		"repo:" + repoName:                            {other, bug, pr},
		"repo:" + repoName + " is:pr":                 {pr},
		"repo:" + repoName + " is:issue state:open":   {bug},
		"repo:" + repoName + " is:closed":             {other},
		"repo:" + repoName + " label:bug":             {bug},
		"repo:" + repoName + " review-requested:bob":  {pr},
		"repo:" + repoName + " involves:bob":          {other, bug},
		"repo:" + repoName + " author:alice is:issue": {other, bug},
		"repo:" + repoName + " crash":                 {bug},
		"repo:" + repoName + " -label:bug is:issue":   {other},
	} {
		if got := search(q); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("search %q: %v, want %v", q, got, want)
		}
	}
	w.wantStatus(w.call("GET", "/search/issues", w.token, nil), 422)
}

func graphQL(t *testing.T, w *world, tok, query string, vars map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, _ := http.NewRequest("POST", w.emu.URL()+"/api/graphql", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["errors"] != nil {
		t.Fatalf("graphql errors: %v", out["errors"])
	}
	return out["data"].(map[string]any)
}

// GraphQL reads review threads with their comments, resolves and replies to
// them, and gives a preview's rollup and commit fields.
func TestGraphQLReviewThreadsAndPreview(t *testing.T) {
	w, pr, sha := reviewWorld(t)
	alice := w.emu.PersonalToken("alice", "")
	w.emu.SetStatus(repoName, sha, ghemu.Status{Context: "ext", State: "success"})
	w.emu.AddCheckRun(repoName, sha, ghemu.CheckRun{Name: "lint", Status: "completed", Conclusion: "failure"})
	var first reviewComment
	w.mustJSON(w.call("POST", fmt.Sprintf("/repos/%s/pulls/%d/comments", repoName, pr), alice,
		map[string]any{"body": "why?", "path": "notes.txt", "line": 5}), 201, &first)

	const threadsQ = `query($n:Int!){repository(owner:"kiesit",name:"sopiix"){pullRequest(number:$n){
		reviewThreads(first:10){totalCount nodes{id isResolved isOutdated path line diffSide
			comments(first:10){nodes{databaseId body author{login} diffHunk replyTo{databaseId} pullRequestReview{state}}}}}}}}`
	threads := func() []any {
		d := graphQL(t, w, alice, threadsQ, map[string]any{"n": pr})
		return dig(d, "repository", "pullRequest", "reviewThreads").(map[string]any)["nodes"].([]any)
	}
	th := threads()
	if len(th) != 1 {
		t.Fatalf("threads %v", th)
	}
	t0 := th[0].(map[string]any)
	if t0["path"] != "notes.txt" || t0["line"] != 5.0 || t0["diffSide"] != "RIGHT" || t0["isResolved"] != false || t0["isOutdated"] != false {
		t.Errorf("thread %v", t0)
	}
	id := t0["id"].(string)
	graphQL(t, w, w.token, `mutation($id:ID!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:"because"}){comment{body}}}`, map[string]any{"id": id})
	graphQL(t, w, alice, `mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{isResolved}}}`, map[string]any{"id": id})
	t0 = threads()[0].(map[string]any)
	cms := dig(t0, "comments").(map[string]any)["nodes"].([]any)
	if t0["isResolved"] != true || len(cms) != 2 || dig(cms[1], "body") != "because" || dig(cms[1], "replyTo", "databaseId") != float64(first.ID) {
		t.Errorf("after reply and resolve: %v", t0)
	}
	// The REST reply shows too.
	var rest []reviewComment
	w.mustJSON(w.call("GET", fmt.Sprintf("/repos/%s/pulls/%d/comments", repoName, pr), w.token, nil), 200, &rest)
	if len(rest) != 2 || rest[1].InReplyTo != first.ID {
		t.Errorf("REST comments after GraphQL reply: %+v", rest)
	}

	// A thread in a review with addPullRequestReview's threads.
	d := graphQL(t, w, alice, `query($n:Int!){repository(owner:"kiesit",name:"sopiix"){pullRequest(number:$n){id}}}`, map[string]any{"n": pr})
	prID := dig(d, "repository", "pullRequest", "id").(string)
	graphQL(t, w, alice, `mutation($id:ID!){addPullRequestReview(input:{pullRequestId:$id,event:COMMENT,threads:[{path:"notes.txt",line:4,side:LEFT,body:"old"}]}){pullRequestReview{state comments(first:5){nodes{line}}}}}`, map[string]any{"id": prID})
	if n := len(threads()); n != 2 {
		t.Errorf("%d threads after a review with one, want 2", n)
	}

	const previewQ = `query($sha:GitObjectID!){repository(owner:"kiesit",name:"sopiix"){object(oid:$sha){... on Commit{
		oid messageHeadline additions deletions changedFilesIfAvailable author{name user{login}}
		associatedPullRequests(first:5){nodes{number}}
		statusCheckRollup{state contexts(first:10){checkRunCount statusContextCount checkRunCountsByState{state count}
			nodes{__typename ... on CheckRun{name conclusion} ... on StatusContext{context state}}}}
		checkSuites(first:5){nodes{status conclusion checkRuns(first:5){totalCount}}}}}}}`
	d = graphQL(t, w, w.token, previewQ, map[string]any{"sha": sha})
	c := dig(d, "repository", "object").(map[string]any)
	ctx := dig(c, "statusCheckRollup", "contexts").(map[string]any)
	if c["additions"] != 2.0 || c["deletions"] != 1.0 || c["changedFilesIfAvailable"] != 1.0 || dig(c, "author", "user", "login") != "alice" ||
		dig(c, "statusCheckRollup", "state") != "FAILURE" || ctx["checkRunCount"] != 1.0 || ctx["statusContextCount"] != 1.0 ||
		fmt.Sprint(ctx["checkRunCountsByState"]) != "[map[count:1 state:FAILURE]]" ||
		fmt.Sprint(dig(c, "associatedPullRequests", "nodes")) != fmt.Sprintf("[map[number:%d]]", pr) {
		t.Errorf("commit preview %v", c)
	}
}

// The PR page shows review threads in its conversation and on the lines of
// its files.
func TestUIReviewThreads(t *testing.T) {
	w, pr, _ := reviewWorld(t)
	alice := w.emu.PersonalToken("alice", "")
	base := fmt.Sprintf("/repos/%s/pulls/%d", repoName, pr)
	w.wantStatus(w.call("POST", base+"/reviews", alice, map[string]any{"event": "COMMENT", "body": "a few notes",
		"comments": []map[string]any{{"path": "notes.txt", "line": 5, "body": "why upper?"}}}), 200)
	var first []reviewComment
	w.mustJSON(w.call("GET", base+"/comments", alice, nil), 200, &first)
	w.wantStatus(w.call("POST", fmt.Sprintf("%s/comments/%d/replies", base, first[0].ID), w.token, map[string]any{"body": "house style"}), 201)
	var p struct {
		HTMLURL string `json:"html_url"`
	}
	w.mustJSON(w.call("GET", base, w.token, nil), 200, &p)
	conv := uiGet(t, p.HTMLURL)
	for _, s := range []string{"a few notes", "why upper?", "house style", "-l5"} {
		if !strings.Contains(conv, s) {
			t.Errorf("conversation lacks %q", s)
		}
	}
	if strings.Count(conv, `class="thread"`) != 1 {
		t.Errorf("conversation shows %d threads, want 1 (the reply is in it)", strings.Count(conv, `class="thread"`))
	}
	if files := uiGet(t, p.HTMLURL+"/files"); !strings.Contains(files, `<tr class="threads">`) || !strings.Contains(files, "house style") {
		t.Errorf("files page does not show the thread on its line")
	}
}

// Every new response and the review comment event have the shape of
// GitHub's examples.
func TestReviewShapes(t *testing.T) {
	w, pr, sha := reviewWorld(t)
	alice := w.emu.PersonalToken("alice", "")
	n, _ := w.alice.OpenIssue(repoName, "Issue", "body", "bug")
	cid, _ := w.alice.Comment(repoName, n, "hi")
	if _, err := w.emu.AddCheckRun(repoName, sha, ghemu.CheckRun{Name: "lint"}); err != nil {
		t.Fatal(err)
	}
	rp := "/repos/" + repoName
	pb := fmt.Sprintf("%s/pulls/%d", rp, pr)
	var first reviewComment
	w.mustJSON(w.call("POST", pb+"/comments", alice, map[string]any{"body": "x", "path": "notes.txt", "line": 5, "start_line": 3}), 201, &first)
	created := lastEvent(t, w, "pull_request_review_comment", "created")
	var gone reviewComment
	w.mustJSON(w.call("POST", pb+"/comments", alice, map[string]any{"body": "z", "path": "notes.txt", "line": 11}), 201, &gone)
	gu := fmt.Sprintf("%s/pulls/comments/%d", rp, gone.ID)
	w.wantStatus(w.call("PATCH", gu, alice, map[string]any{"body": "zz"}), 200)
	edited := lastEvent(t, w, "pull_request_review_comment", "edited")
	w.wantStatus(w.call("DELETE", gu, alice, nil), 204)
	deleted := lastEvent(t, w, "pull_request_review_comment", "deleted")
	body := func(method, path, tok string, in any, status int) func() []byte {
		return func() []byte {
			r := w.call(method, path, tok, in)
			w.wantStatus(r, status)
			return r.body
		}
	}
	for _, s := range []struct {
		fixture string
		body    func() []byte
	}{
		// GitHub's examples are replies, which carry in_reply_to_id.
		{"rest/review-comment.json", body("POST", pb+"/comments", w.token, map[string]any{"body": "y", "in_reply_to": first.ID}, 201)},
		{"rest/review-comments.json", func() []byte {
			r := w.call("GET", pb+"/comments", w.token, nil)
			var all []any
			json.Unmarshal(r.body, &all)
			b, _ := json.Marshal(all[1:]) // the reply
			return b
		}},
		{"rest/review.json", body("POST", pb+"/reviews", alice, map[string]any{"event": "COMMENT", "body": "ok"}, 200)},
		{"rest/reviews.json", body("GET", pb+"/reviews", w.token, nil, 200)},
		{"rest/requested-reviewers.json", body("POST", pb+"/requested_reviewers", w.token, map[string]any{"reviewers": []string{"bob"}}, 201)},
		{"rest/pull-request.json", body("PATCH", pb, w.token, map[string]any{"title": "t"}, 200)},
		{"rest/commits.json", body("GET", rp+"/commits?sha=feature", w.token, nil, 200)},
		{"rest/commit.json", body("GET", rp+"/commits/"+sha, w.token, nil, 200)},
		{"rest/commit-pulls.json", body("GET", rp+"/commits/"+sha+"/pulls", w.token, nil, 200)},
		{"rest/compare.json", body("GET", rp+"/compare/main...feature", w.token, nil, 200)},
		{"rest/check-suites.json", body("GET", rp+"/commits/"+sha+"/check-suites", w.token, nil, 200)},
		{"rest/issue-comment.json", body("GET", fmt.Sprintf("%s/issues/comments/%d", rp, cid), w.token, nil, 200)},
		{"rest/reaction.json", body("POST", fmt.Sprintf("%s/issues/comments/%d/reactions", rp, cid), alice, map[string]any{"content": "eyes"}, 201)},
		{"rest/reactions.json", body("GET", fmt.Sprintf("%s/issues/%d/reactions", rp, n), w.token, nil, 200)},
		{"rest/search-issues.json", body("GET", "/search/issues?q=repo:"+repoName+"+is:pr", w.token, nil, 200)},
		{"webhooks/pull_request_review_comment.created.json", func() []byte { return created.Payload }},
		{"webhooks/pull_request_review_comment.edited.json", func() []byte { return edited.Payload }},
		{"webhooks/pull_request_review_comment.deleted.json", func() []byte { return deleted.Payload }},
	} {
		if s.fixture == "rest/reactions.json" {
			w.wantStatus(w.call("POST", fmt.Sprintf("%s/issues/%d/reactions", rp, n), alice, map[string]any{"content": "+1"}), 201)
		}
		t.Run(s.fixture, func(t *testing.T) { checkShape(t, s.fixture, s.body()) })
	}
}
