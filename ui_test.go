package ghemu_test

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/maikdotfi/ghemu"
)

// The html_url of what the REST API returns opens a page in the web UI, and
// user text on it is escaped.
func TestUIServesHTMLURLs(t *testing.T) {
	w := newWorld(t)
	n, err := w.alice.OpenIssue(repoName, "Fix <script>alert(1)</script>", "body")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.emu.Commit(repoName, "alice", ghemu.CommitOptions{Branch: "fix", Files: map[string]string{"docs/fix.md": "fixed\n"}}); err != nil {
		t.Fatal(err)
	}
	pr, err := w.alice.OpenPR(repoName, ghemu.PROptions{Title: "Fix it", Head: "fix"})
	if err != nil {
		t.Fatal(err)
	}
	var iss, pull, repo struct {
		HTMLURL string `json:"html_url"`
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/issues/"+itoa(int64(n)), w.token, nil), 200, &iss)
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(pr)), w.token, nil), 200, &pull)
	w.mustJSON(w.call("GET", "/repos/"+repoName, w.token, nil), 200, &repo)

	get := func(url string, status int) string {
		t.Helper()
		res, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != status || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
			t.Fatalf("GET %s: %d %s, want %d text/html", url, res.StatusCode, res.Header.Get("Content-Type"), status)
		}
		return string(b)
	}
	if body := get(iss.HTMLURL, 200); strings.Contains(body, "<script>alert") || !strings.Contains(body, "Fix &lt;script&gt;") {
		t.Errorf("issue page does not show the escaped title")
	}
	if body := get(pull.HTMLURL+"/files", 200); !strings.Contains(body, "docs/fix.md") {
		t.Errorf("PR files page does not list docs/fix.md")
	}
	if body := get(repo.HTMLURL+"/blob/fix/docs/fix.md", 200); !strings.Contains(body, "fixed") {
		t.Errorf("blob page does not show the file at the branch")
	}
	get(repo.HTMLURL+"/issues/99", 404)
}

// The sidebar of a PR, like an issue's, adds and removes labels as the repo
// owner, then goes back to the page.
func TestUILabelsPR(t *testing.T) {
	w := newWorld(t)
	if _, err := w.emu.Commit(repoName, "alice", ghemu.CommitOptions{Branch: "fix", Files: map[string]string{"docs/fix.md": "fixed\n"}}); err != nil {
		t.Fatal(err)
	}
	pr, err := w.alice.OpenPR(repoName, ghemu.PROptions{Title: "Fix it", Head: "fix"})
	if err != nil {
		t.Fatal(err)
	}
	var pull struct {
		HTMLURL string `json:"html_url"`
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(pr)), w.token, nil), 200, &pull)
	post := func(field, value string) {
		t.Helper()
		noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := noFollow.PostForm(pull.HTMLURL+"/labels", url.Values{field: {value}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/"+repoName+"/pull/"+itoa(int64(pr)) {
			t.Fatalf("POST %s=%s: %d to %q, want 303 to the PR page", field, value, res.StatusCode, res.Header.Get("Location"))
		}
	}
	labels := func() []string {
		t.Helper()
		var iss struct{ Labels []struct{ Name string } }
		w.mustJSON(w.call("GET", "/repos/"+repoName+"/issues/"+itoa(int64(pr)), w.token, nil), 200, &iss)
		var out []string
		for _, l := range iss.Labels {
			out = append(out, l.Name)
		}
		return out
	}

	post("add", "needs-review")
	post("add", "bug")
	if got := labels(); strings.Join(got, ",") != "needs-review,bug" {
		t.Fatalf("labels after adding: %v", got)
	}
	post("remove", "needs-review")
	if got := labels(); strings.Join(got, ",") != "bug" {
		t.Fatalf("labels after removing needs-review: %v", got)
	}
	res, err := http.Get(pull.HTMLURL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if body := string(b); !strings.Contains(body, "<strong>kiesit</strong>") || !strings.Contains(body, "removed the") || !strings.Contains(body, `name="remove" value="bug"`) {
		t.Errorf("PR page does not show the owner removing a label and a remove button for bug")
	}
}
