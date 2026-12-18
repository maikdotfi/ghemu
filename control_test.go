package ghemu_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maikdotfi/ghemu"
	"github.com/maikdotfi/ghemu/ghemutest"
)

// The control API sets up what the Go API does, and a human then acts
// through REST with a personal token.
func TestControlAPI(t *testing.T) {
	emu := ghemutest.New(t, ghemu.Options{})
	ctl := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, emu.URL()+"/_ghemu"+path, bytes.NewReader(b))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, out)
		}
		var m map[string]any
		_ = json.Unmarshal(out, &m)
		return m
	}
	ctl("POST", "/repos", map[string]any{"name": "kiesit/app", "collaborators": map[string]string{"bob": "write"}, "required_checks": []string{"ci"}}, 201)
	app := ctl("POST", "/apps", map[string]any{"slug": "sofa"}, 201)
	if !strings.Contains(app["private_key"].(string), "RSA PRIVATE KEY") {
		t.Fatalf("app %v", app)
	}
	ctl("POST", "/apps/"+itoa(int64(app["id"].(float64)))+"/installations", map[string]any{"account": "kiesit"}, 201)
	tok := ctl("POST", "/tokens", map[string]any{"login": "bob", "value": "ghp_bob"}, 201)["token"].(string)
	sha := ctl("POST", "/repos/kiesit/app/commits", map[string]any{"login": "bob", "branch": "b", "files": map[string]string{"x": "x"}}, 201)["sha"].(string)

	req, _ := http.NewRequest("POST", emu.APIURL()+"/repos/kiesit/app/pulls", strings.NewReader(`{"title":"t","head":"b","base":"main"}`))
	req.Header.Set("Authorization", "token "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 201 {
		t.Fatalf("create PR: %v %v", err, res.Status)
	}
	if st, _ := emu.Checks("kiesit/app", sha); st != ghemu.ChecksPending {
		t.Fatalf("checks %s", st)
	}
	ctl("POST", "/repos/kiesit/app/checks/complete", map[string]any{"ref": "b", "conclusion": "success"}, 204)
	if st, _ := emu.Checks("kiesit/app", sha); st != ghemu.ChecksSuccess {
		t.Fatalf("checks %s", st)
	}

	run := ctl("POST", "/repos/kiesit/app/runs", map[string]any{"workflow": "sofa-record.yml", "event": "pull_request"}, 201)
	runID := itoa(int64(run["id"].(float64)))
	env := ctl("GET", "/repos/kiesit/app/runs/"+runID+"/env?event_path=/tmp/event.json", nil, 200)["env"].([]any)
	var joined []string
	for _, v := range env {
		joined = append(joined, v.(string))
	}
	all := strings.Join(joined, "\n")
	for _, want := range []string{"GITHUB_RUN_ID=" + runID, "GITHUB_EVENT_NAME=pull_request", "GITHUB_EVENT_PATH=/tmp/event.json", "GITHUB_API_URL=" + emu.APIURL(), "GITHUB_TOKEN=ghs_"} {
		if !strings.Contains(all, want) {
			t.Fatalf("env lacks %s:\n%s", want, all)
		}
	}
	ctl("PATCH", "/repos/kiesit/app/runs/"+runID, map[string]any{"status": "completed", "conclusion": "cancelled"}, 204)
	// Runs also holds the stand-in run of the required check.
	if r := emu.Runs("kiesit/app"); len(r) != 2 || itoa(r[1].ID) != runID || r[1].Conclusion != "cancelled" {
		t.Fatalf("runs %+v", r)
	}

	// The PR's opened event, fetched as GITHUB_EVENT_PATH would hold it.
	var seq int64
	for _, ev := range emu.Events(0) {
		if ev.Name == "pull_request" && ev.Action == "opened" {
			seq = ev.Seq
		}
	}
	res, err = http.Get(emu.URL() + "/_ghemu/events/" + itoa(seq) + "/payload")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.Header.Get("X-GitHub-Event") != "pull_request" || !bytes.Contains(b, []byte(`"opened"`)) {
		t.Fatalf("payload %s %s", res.Header.Get("X-GitHub-Event"), b)
	}
	ev, _ := emu.LastEvent()
	path := filepath.Join(t.TempDir(), "event.json")
	if err := ev.WritePayload(path); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, ev.Payload) {
		t.Fatal("payload file differs")
	}
}

// A GITHUB_TOKEN acts as github-actions[bot], only in its repo.
func TestWorkflowTokenScope(t *testing.T) {
	w := newWorld(t)
	if err := w.emu.CreateRepo("kiesit/other", ghemu.RepoOptions{}); err != nil {
		t.Fatal(err)
	}
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	w.wantStatus(w.call("GET", "/repos/kiesit/other", gh, nil), 404)
	n, _ := w.alice.OpenIssue(repoName, "t", "b")
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/issues/"+itoa(int64(n))+"/labels", gh, []string{"x"}), 200)
	ev, _ := w.emu.LastEvent()
	if ev.Actor != "github-actions[bot]" || !ev.ByGitHubToken {
		t.Fatalf("event by %s, token %v", ev.Actor, ev.ByGitHubToken)
	}
	// Read-only permissions are enforced.
	ro, _ := w.emu.WorkflowToken(repoName, 1, ghemu.Permissions{"issues": "read"})
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/issues/"+itoa(int64(n))+"/comments", ro, map[string]any{"body": "x"}), 403)
	w.wantStatus(w.call("GET", "/repos/"+repoName+"/issues/"+itoa(int64(n)), ro, nil), 200)
}

// Each merge method puts the PR's change on the base branch.
func TestMergeMethods(t *testing.T) {
	for _, method := range []string{"merge", "squash", "rebase"} {
		t.Run(method, func(t *testing.T) {
			w := newWorld(t)
			w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "f", Files: map[string]string{"one": "1"}, Message: "one"})
			n, head := w.openPR("f", map[string]string{"two": "2"})
			// main moves on meanwhile, without conflict.
			w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "main", Files: map[string]string{"three": "3"}})
			var m struct{ SHA string }
			w.mustJSON(w.call("PUT", "/repos/"+repoName+"/pulls/"+itoa(int64(n))+"/merge", w.token, map[string]any{"sha": head, "merge_method": method}), 200, &m)
			for _, f := range []string{"one", "two", "three"} {
				if _, err := w.emu.ReadFile(repoName, m.SHA, f); err != nil {
					t.Fatal(err)
				}
			}
			count := mustGit(t, w.emu.GitDir(repoName), "rev-list", "--count", "--first-parent", m.SHA)
			want := map[string]string{"merge": "3", "squash": "3", "rebase": "4"}[method]
			if count != want {
				t.Fatalf("%s: %s first-parent commits on main, want %s", method, count, want)
			}
			// After the merge, the PR's files are still its own two.
			var files []struct{ Filename string }
			w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(n))+"/files?per_page=1", w.token, nil), 200, &files)
			if len(files) != 1 || files[0].Filename != "one" {
				t.Fatalf("files page 1 %+v", files)
			}
			w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(n))+"/files?per_page=1&page=2", w.token, nil), 200, &files)
			if len(files) != 1 || files[0].Filename != "two" {
				t.Fatalf("files page 2 %+v", files)
			}
		})
	}
}

// Merging a PR into the default branch closes the issues its body names with
// a closing keyword; merging into another branch closes none.
func TestMergeClosesReferencedIssues(t *testing.T) {
	w := newWorld(t)
	for i := 1; i <= 5; i++ {
		if _, err := w.alice.OpenIssue(repoName, "issue", ""); err != nil {
			t.Fatal(err)
		}
	}
	w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "f", Files: map[string]string{"f": "f"}})
	mustGit(t, w.emu.GitDir(repoName), "update-ref", "refs/heads/other", "refs/heads/main")
	side, _ := w.alice.OpenPR(repoName, ghemu.PROptions{Title: "side", Body: "Fixes #5", Head: "f", Base: "other"})
	w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "g", Files: map[string]string{"g": "g"}})
	pr, _ := w.alice.OpenPR(repoName, ghemu.PROptions{Title: "t", Head: "g",
		Body: "FIXES #1, closes: #2 and\nResolved\t#3. Unfixes #4, see #4, fix #4x, closes #99"})
	for _, n := range []int{side, pr} {
		if _, err := w.alice.Merge(repoName, n, "merge"); err != nil {
			t.Fatal(err)
		}
	}
	for n, want := range map[int]string{1: "closed", 2: "closed", 3: "closed", 4: "open", 5: "open"} {
		if iss, _ := w.emu.Issue(repoName, n); iss.State != want {
			t.Errorf("#%d is %s, want %s", n, iss.State, want)
		}
	}
	if ev, _ := w.emu.LastEvent(); ev.Name != "issues" || ev.Action != "closed" || ev.Actor != "alice" {
		t.Fatalf("last event %s %s by %s", ev.Name, ev.Action, ev.Actor)
	}
}

// A conflicting PR is not mergeable (405).
func TestMergeConflict(t *testing.T) {
	w := newWorld(t)
	n, head := w.openPR("f", map[string]string{"README.md": "mine\n"})
	w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "main", Files: map[string]string{"README.md": "theirs\n"}})
	w.wantStatus(w.call("PUT", "/repos/"+repoName+"/pulls/"+itoa(int64(n))+"/merge", w.token, map[string]any{"sha": head}), 405)
	var pr struct {
		Mergeable      *bool
		MergeableState string `json:"mergeable_state"`
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(n)), w.token, nil), 200, &pr)
	if pr.Mergeable == nil || *pr.Mergeable || pr.MergeableState != "dirty" {
		t.Fatalf("pr %+v", pr)
	}
}

// A second PR for the same head is refused with 422; so is a PR with no
// commits.
func TestCreatePRErrors(t *testing.T) {
	w := newWorld(t)
	w.openPR("f", map[string]string{"x": "x"})
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/pulls", w.token, map[string]any{"title": "t", "head": "f", "base": "main"}), 422)
	w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "empty", Files: map[string]string{}})
	mustGit(t, w.emu.GitDir(repoName), "update-ref", "refs/heads/same", "refs/heads/main")
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/pulls", w.token, map[string]any{"title": "t", "head": "same", "base": "main"}), 422)
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/pulls", w.token, map[string]any{"title": "t", "head": "nope", "base": "main"}), 422)
}
