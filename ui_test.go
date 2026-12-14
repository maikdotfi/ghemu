package ghemu_test

import (
	"io"
	"net/http"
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
