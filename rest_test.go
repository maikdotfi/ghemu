package ghemu_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
)

// Listing issues returns issues and PRs as GitHub does: open ones by default,
// newest first, filtered by every label asked for.
func TestListIssues(t *testing.T) {
	w := newWorld(t, func(o *ghemu.Options, _ *ghemu.RepoOptions) { o.MaxPerPage = 0 })
	step := func() { w.clock.Advance(time.Minute) }
	bugUI, _ := w.alice.OpenIssue(repoName, "bug in ui", "", "bug", "ui")
	step()
	closed, _ := w.alice.OpenIssue(repoName, "closed", "")
	if err := w.alice.Close(repoName, closed); err != nil {
		t.Fatal(err)
	}
	step()
	pr, _ := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	step()
	bug, _ := w.alice.OpenIssue(repoName, "bug", "", "bug")
	step()
	since := w.clock.Now()
	if _, err := w.alice.Comment(repoName, bugUI, "same here @bob"); err != nil {
		t.Fatal(err)
	}

	list := func(query string) []int {
		t.Helper()
		var got []struct {
			Number      int
			PullRequest map[string]any `json:"pull_request"`
		}
		w.mustJSON(w.call("GET", "/repos/"+repoName+"/issues"+query, w.token, nil), 200, &got)
		var ns []int
		for _, g := range got {
			if (g.PullRequest != nil) != (g.Number == pr) {
				t.Errorf("#%d: pull_request %v", g.Number, g.PullRequest)
			}
			ns = append(ns, g.Number)
		}
		return ns
	}
	for query, want := range map[string][]int{
		"":                                     {bug, pr, bugUI},
		"?state=closed":                        {closed},
		"?state=all&direction=asc":             {bugUI, closed, pr, bug},
		"?labels=bug,ui":                       {bugUI},
		"?labels=BUG":                          {bug, bugUI},
		"?sort=updated":                        {bugUI, bug, pr},
		"?sort=comments":                       {bugUI, bug, pr},
		"?since=" + since.Format(time.RFC3339): {bugUI},
		"?mentioned=bob":                       {bugUI},
		"?assignee=none":                       {bug, pr, bugUI},
		"?assignee=*":                          nil,
	} {
		if got := list(query); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("issues%s: %v, want %v", query, got, want)
		}
	}
	w.wantStatus(w.call("GET", "/repos/"+repoName+"/issues?state=nope", w.token, nil), 422)

	var comments []struct{ Body string }
	w.mustJSON(w.call("GET", fmt.Sprintf("/repos/%s/issues/%d/comments", repoName, bugUI), w.token, nil), 200, &comments)
	if len(comments) != 1 || comments[0].Body != "same here @bob" {
		t.Errorf("comments %+v", comments)
	}
}

// A path or method the API does not serve is a JSON 404, not the API root.
func TestUnknownPathNotFound(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/repos/" + repoName + "/no-such-thing"},
		{"GET", "/no-such-thing"},
		{"DELETE", "/repos/" + repoName + "/issues"},
	} {
		r := w.call(c.method, c.path, w.token, nil)
		var body map[string]any
		if err := json.Unmarshal(r.body, &body); r.status != 404 || err != nil || body["message"] != "Not Found" {
			t.Errorf("%s %s: %d %s", c.method, c.path, r.status, r.body)
		}
	}
	var root map[string]any
	w.mustJSON(w.call("GET", "/", w.token, nil), 200, &root)
	if root["current_user_url"] == nil {
		t.Errorf("root %v", root)
	}
}
