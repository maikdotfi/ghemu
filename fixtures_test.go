package ghemu_test

// ghemu's output must have every field GitHub's has, with the same JSON
// type. The fixtures in testdata/fixtures are GitHub's own examples (see
// testdata/fixtures/README.md); values differ, shapes must not.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/maikdotfi/ghemu"
)

// ignored are fields ghemu leaves out on purpose, by path suffix.
var ignored = []string{
	// Webhook deliveries to an App carry its installation; GITHUB_EVENT_PATH
	// payloads do not.
	"installation",
	// Forks and templates: ghemu has neither.
	"template_repository", "parent", "source",
	// Enterprise-only or preview fields some examples carry.
	"enterprise", "security_and_analysis",
	// Labels: archived labels are a preview.
	"archived_at", "archived_by",
	// Teams and milestones are never set by ghemu (null where GitHub has one).
	"milestone.creator",
}

// dataOnly are objects whose keys are data, not shape: only their type is
// compared.
var dataOnly = []string{
	"inputs", "request.inputs", "client_payload", "permissions", "check_runs[].app.permissions", "[].permissions",
	"installation.permissions", "check_run.app.permissions", "check_run.check_suite.app.permissions",
	"check_suite.app.permissions", "check_suites[].app.permissions", "repositories[].custom_properties", "request.headers", "response.headers",
}

func isIgnored(path string) bool {
	for _, s := range dataOnly {
		if strings.HasPrefix(path, s+".") {
			return true
		}
	}
	for _, s := range ignored {
		if path == s || strings.HasSuffix(path, "."+s) {
			return true
		}
	}
	return false
}

// shapeDiff lists the fields of want missing from got, and fields whose JSON
// types differ. null on either side matches anything.
func shapeDiff(path string, want, got any, out *[]string) {
	if want == nil || got == nil || isIgnored(strings.TrimPrefix(path, ".")) {
		return
	}
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: object, got %T", path, got))
			return
		}
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := path + "." + k
			if isIgnored(strings.TrimPrefix(p, ".")) {
				continue
			}
			gv, ok := g[k]
			if !ok {
				*out = append(*out, "missing "+p)
				continue
			}
			shapeDiff(p, w[k], gv, out)
		}
	case []any:
		g, ok := got.([]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: array, got %T", path, got))
			return
		}
		if len(w) > 0 && len(g) > 0 {
			shapeDiff(path+"[]", w[0], g[0], out)
		}
	default:
		if fmt.Sprintf("%T", want) != fmt.Sprintf("%T", got) {
			*out = append(*out, fmt.Sprintf("%s: %T, got %T", path, want, got))
		}
	}
}

// checkShape checks got against GitHub's example for fixture, and against the
// payload or response recorded from real GitHub (testdata/fixtures/recorded)
// when there is one. A fixture that is only recorded has no example.
func checkShape(t *testing.T, fixture string, got []byte) {
	t.Helper()
	var g any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: %v: %s", fixture, err, got)
	}
	found := false
	for _, dir := range []string{"", "recorded"} {
		path := filepath.Join("testdata", "fixtures", dir, fixture)
		wb, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		found = true
		var want any
		if err := json.Unmarshal(wb, &want); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		var diffs []string
		shapeDiff("", want, g, &diffs)
		if len(diffs) > 0 {
			t.Errorf("%s: ghemu's shape differs from GitHub's:\n  %s", path, strings.Join(diffs, "\n  "))
		}
	}
	if !found {
		t.Fatalf("no fixture %s", fixture)
	}
}

func lastEvent(t *testing.T, w *world, name, action string) ghemu.Event {
	t.Helper()
	evs := w.emu.Events(0)
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Name == name && evs[i].Action == action {
			return evs[i]
		}
	}
	t.Fatalf("no %s.%s event", name, action)
	return ghemu.Event{}
}

func TestWebhookShapes(t *testing.T) {
	w := newWorld(t)
	n, _ := w.alice.OpenIssue(repoName, "Issue", "body")
	w.alice.AddLabels(repoName, n, "TODO")
	w.alice.RemoveLabel(repoName, n, "TODO")
	w.alice.Comment(repoName, n, "a comment")
	issueComment := lastEvent(t, w, "issue_comment", "created")
	w.alice.Close(repoName, n)
	w.alice.Reopen(repoName, n)

	pr, sha := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	w.alice.AddLabels(repoName, pr, "sofa:implement")
	w.alice.RemoveLabel(repoName, pr, "sofa:implement")
	w.alice.Comment(repoName, pr, "/sofa retry")
	w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "feature", Files: map[string]string{"g.txt": "g\n"}})
	_ = sha
	if _, err := w.alice.Merge(repoName, pr, "squash"); err != nil {
		t.Fatal(err)
	}
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/actions/workflows/sofa-step.yml/dispatches", gh,
		map[string]any{"ref": "main", "inputs": map[string]any{"run": "r", "step": "s", "attempt": "1"}}), 204)
	pat := w.emu.PersonalToken("alice", "")
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/dispatches", pat,
		map[string]any{"event_type": "implement", "client_payload": map[string]any{"issue": 1}}), 204)

	t.Run("webhooks/issue_comment.created.json", func(t *testing.T) {
		checkShape(t, "webhooks/issue_comment.created.json", issueComment.Payload)
	})
	for fixture, ev := range map[string][2]string{
		"webhooks/issues.opened.json":            {"issues", "opened"},
		"webhooks/issues.labeled.json":           {"issues", "labeled"},
		"webhooks/issues.unlabeled.json":         {"issues", "unlabeled"},
		"webhooks/issues.reopened.json":          {"issues", "reopened"},
		"webhooks/issues.closed.json":            {"issues", "closed"},
		"webhooks/issue_comment.created.1.json":  {"issue_comment", "created"},
		"webhooks/issue_comment.created.pr.json": {"issue_comment", "created"},
		"webhooks/pull_request.opened.json":      {"pull_request", "opened"},
		"webhooks/pull_request.labeled.json":     {"pull_request", "labeled"},
		"webhooks/pull_request.unlabeled.json":   {"pull_request", "unlabeled"},
		"webhooks/pull_request.synchronize.json": {"pull_request", "synchronize"},
		"webhooks/pull_request.closed.json":      {"pull_request", "closed"},
		"webhooks/workflow_dispatch.json":        {"workflow_dispatch", ""},
		"webhooks/repository_dispatch.json":      {"repository_dispatch", "implement"},
	} {
		t.Run(fixture, func(t *testing.T) {
			checkShape(t, fixture, lastEvent(t, w, ev[0], ev[1]).Payload)
		})
	}
}

func TestRESTShapes(t *testing.T) {
	w := newWorld(t, func(_ *ghemu.Options, ro *ghemu.RepoOptions) { ro.RequiredChecks = []string{"ci"} })
	n, _ := w.alice.OpenIssue(repoName, "Issue", "body", "bug")
	pr, sha := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	w.alice.AddLabels(repoName, pr, "sofa:implement")
	w.emu.SetStatus(repoName, sha, ghemu.Status{Context: "ext", State: "success", Description: "ok", TargetURL: "https://ci.example/1"})
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/actions/workflows/sofa-step.yml/dispatches", gh,
		map[string]any{"ref": "main", "inputs": map[string]any{"run": "r", "step": "s", "attempt": "1"}}), 204)
	runID := w.emu.Dispatches(repoName)[0].RunID
	jwt, _ := ghemu.SignAppJWT(w.app.ID, w.app.PrivateKeyPEM, w.clock.Now())
	base := "/repos/" + repoName
	branches, _ := w.emu.Branches(repoName)

	get := func(path, tok string, status int) []byte {
		r := w.call("GET", path, tok, nil)
		w.wantStatus(r, status)
		return r.body
	}
	post := func(method, path, tok string, body any, status int) []byte {
		r := w.call(method, path, tok, body)
		w.wantStatus(r, status)
		return r.body
	}
	shapes := []struct {
		fixture string
		body    func() []byte
	}{
		{"rest/repository.json", func() []byte { return get(base, w.token, 200) }},
		{"rest/installation.json", func() []byte { return get(base+"/installation", jwt, 200) }},
		{"rest/installation-token.json", func() []byte {
			return post("POST", "/app/installations/"+itoa(w.instID)+"/access_tokens", jwt, map[string]any{"repositories": []string{"sopiix"}}, 201)
		}},
		// GitHub's example issue is a PR's.
		{"rest/issue.json", func() []byte { return get(base+"/issues/"+itoa(int64(pr)), w.token, 200) }},
		{"rest/labels.json", func() []byte {
			return post("POST", base+"/issues/"+itoa(int64(n))+"/labels", w.token, map[string]any{"labels": []string{"x"}}, 200)
		}},
		{"rest/issue-comment.json", func() []byte {
			return post("POST", base+"/issues/"+itoa(int64(n))+"/comments", w.token, map[string]any{"body": "hi"}, 201)
		}},
		{"rest/pulls-list.json", func() []byte { return get(base+"/pulls?head=kiesit:feature&state=all", w.token, 200) }},
		{"rest/pull-request.json", func() []byte { return get(base+"/pulls/"+itoa(int64(pr)), w.token, 200) }},
		{"rest/pull-files.json", func() []byte { return get(base+"/pulls/"+itoa(int64(pr))+"/files", w.token, 200) }},
		{"rest/check-runs.json", func() []byte { return get(base+"/commits/"+sha+"/check-runs", w.token, 200) }},
		{"rest/combined-status.json", func() []byte { return get(base+"/commits/"+sha+"/status", w.token, 200) }},
		{"rest/combined-status-none.json", func() []byte {
			return get(base+"/commits/"+branches["main"]+"/status", w.token, 200)
		}},
		{"rest/workflow-run.json", func() []byte { return get(base+"/actions/runs/"+itoa(runID), gh, 200) }},
		{"rest/collaborator-permission.json", func() []byte {
			return get(base+"/collaborators/alice/permission", w.token, 200)
		}},
		{"rest/collaborator-permission-stranger.json", func() []byte {
			w.emu.CreateUser("mallory")
			return get(base+"/collaborators/mallory/permission", w.token, 200)
		}},
		{"rest/pull-merge.json", func() []byte {
			w.emu.CompleteChecks(repoName, sha, "success")
			return post("PUT", base+"/pulls/"+itoa(int64(pr))+"/merge", w.token, map[string]any{"sha": sha}, 200)
		}},
		{"rest/pulls-list-merged.json", func() []byte { return get(base+"/pulls?head=kiesit:feature&state=all", w.token, 200) }},
	}
	for _, s := range shapes {
		t.Run(s.fixture, func(t *testing.T) { checkShape(t, s.fixture, s.body()) })
	}
}

// TestRecordedErrors checks ghemu's errors against those recorded from real
// GitHub: the same status, message and body shape.
func TestRecordedErrors(t *testing.T) {
	w := newWorld(t)
	n, _ := w.alice.OpenIssue(repoName, "Issue", "body")
	pr, sha := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "feature", Files: map[string]string{"g.txt": "g\n"}})
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	base := "/repos/" + repoName

	for fixture, call := range map[string]func() resp{
		"issue-not-found": func() resp { return w.call("GET", base+"/issues/999999", w.token, nil) },
		"label-not-on-issue": func() resp {
			return w.call("DELETE", base+"/issues/"+itoa(int64(n))+"/labels/TODO", w.token, nil)
		},
		"merge-sha-not-head": func() resp {
			return w.call("PUT", base+"/pulls/"+itoa(int64(pr))+"/merge", w.token, map[string]any{"sha": sha})
		},
		"workflow-run-not-found": func() resp { return w.call("GET", base+"/actions/runs/1", gh, nil) },
	} {
		t.Run(fixture, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", "fixtures", "recorded", "errors", fixture+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var want struct {
				Status int            `json:"status"`
				Body   map[string]any `json:"body"`
			}
			if err := json.Unmarshal(b, &want); err != nil {
				t.Fatal(err)
			}
			r := call()
			w.wantStatus(r, want.Status)
			var got map[string]any
			if err := json.Unmarshal(r.body, &got); err != nil {
				t.Fatalf("%v: %s", err, r.body)
			}
			if got["message"] != want.Body["message"] {
				t.Errorf("message %q, GitHub's is %q", got["message"], want.Body["message"])
			}
			var diffs []string
			shapeDiff("", any(want.Body), any(got), &diffs)
			if len(diffs) > 0 {
				t.Errorf("body differs from GitHub's:\n  %s", strings.Join(diffs, "\n  "))
			}
		})
	}
}
