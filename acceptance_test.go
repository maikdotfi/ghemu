package ghemu_test

// The acceptance scenarios of Sofa's docs/github.md, part 1, numbered as
// there.

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
)

// openPR pushes a branch with one commit through the Go API and opens a PR
// from it as the App would.
func (w *world) openPR(branch string, files map[string]string) (int, string) {
	w.t.Helper()
	sha, err := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: branch, Files: files, Message: "work on " + branch})
	if err != nil {
		w.t.Fatal(err)
	}
	var pr struct {
		Number int
		Head   struct{ SHA string }
	}
	w.mustJSON(w.call("POST", "/repos/"+repoName+"/pulls", w.token, map[string]any{
		"title": "Do " + branch, "body": "body", "head": branch, "base": "main",
	}), 201, &pr)
	if pr.Head.SHA != sha {
		w.t.Fatalf("PR head %s, pushed %s", pr.Head.SHA, sha)
	}
	return pr.Number, sha
}

// 1. Labelling an issue emits issues.labeled with label.name and the whole
// issue, and the label shows in GET /issues/{n}. Adding a label that is
// already there emits nothing.
func TestAcceptance01LabelEmitsEvent(t *testing.T) {
	w := newWorld(t)
	n, err := w.alice.OpenIssue(repoName, "Fix the thing", "It is broken.")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.alice.AddLabels(repoName, n, "TODO"); err != nil {
		t.Fatal(err)
	}
	ev, _ := w.emu.LastEvent()
	if ev.Name != "issues" || ev.Action != "labeled" || ev.Actor != "alice" {
		t.Fatalf("event %s.%s by %s", ev.Name, ev.Action, ev.Actor)
	}
	p := payload(t, ev)
	if dig(p, "label", "name") != "TODO" || dig(p, "issue", "number") != float64(n) ||
		dig(p, "issue", "title") != "Fix the thing" || dig(p, "issue", "body") != "It is broken." ||
		dig(p, "sender", "login") != "alice" || dig(p, "issue", "html_url") == nil {
		t.Fatalf("payload %s", ev.Payload)
	}
	if _, ok := p["issue"].(map[string]any)["pull_request"]; ok {
		t.Fatal("an issue's payload has pull_request")
	}

	// Through REST, as the reconciler labels.
	before := len(w.emu.Events(0))
	var labels []map[string]any
	w.mustJSON(w.call("POST", "/repos/"+repoName+"/issues/"+itoa(int64(n))+"/labels", w.token, map[string]any{"labels": []string{"sofa:needs-human"}}), 200, &labels)
	if len(labels) != 2 {
		t.Fatalf("labels %v", labels)
	}
	evs := w.emu.Events(int64(before))
	if len(evs) != 1 || evs[0].Actor != "sofa[bot]" || dig(payload(t, evs[0]), "label", "name") != "sofa:needs-human" {
		t.Fatalf("events %+v", evs)
	}

	var iss struct {
		Labels []struct{ Name string }
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/issues/"+itoa(int64(n)), w.token, nil), 200, &iss)
	if len(iss.Labels) != 2 || iss.Labels[0].Name != "TODO" || iss.Labels[1].Name != "sofa:needs-human" {
		t.Fatalf("issue labels %+v", iss.Labels)
	}

	before = len(w.emu.Events(0))
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/issues/"+itoa(int64(n))+"/labels", w.token, map[string]any{"labels": []string{"TODO"}}), 200)
	if err := w.alice.AddLabels(repoName, n, "sofa:needs-human"); err != nil {
		t.Fatal(err)
	}
	if evs := w.emu.Events(int64(before)); len(evs) != 0 {
		t.Fatalf("adding a label that is there emitted %d events", len(evs))
	}
}

// 2. Removing a label that isn't on the issue returns 404.
func TestAcceptance02RemoveMissingLabel(t *testing.T) {
	w := newWorld(t)
	n, _ := w.alice.OpenIssue(repoName, "t", "b", "sofa:needs-human")
	path := "/repos/" + repoName + "/issues/" + itoa(int64(n)) + "/labels/" + url.PathEscape("sofa:needs-human")
	w.wantStatus(w.call("DELETE", strings.Replace(path, ":", "%3A", 1), w.token, nil), 200)
	ev, _ := w.emu.LastEvent()
	if ev.Name != "issues" || ev.Action != "unlabeled" {
		t.Fatalf("event %s.%s", ev.Name, ev.Action)
	}
	r := w.call("DELETE", strings.Replace(path, ":", "%3A", 1), w.token, nil)
	w.wantStatus(r, 404)
	if !strings.Contains(string(r.body), `"Label does not exist"`) {
		t.Fatalf("body %s", r.body)
	}
	iss, _ := w.emu.Issue(repoName, n)
	if len(iss.Labels) != 0 {
		t.Fatalf("labels %v", iss.Labels)
	}
}

// 3. Commenting on a PR through /issues/{n}/comments works, and emits
// issue_comment.created with issue.pull_request set.
func TestAcceptance03CommentOnPR(t *testing.T) {
	w := newWorld(t)
	n, _ := w.openPR("sofa/a", map[string]string{"a.txt": "a\n"})
	var c struct{ ID int64 }
	w.mustJSON(w.call("POST", "/repos/"+repoName+"/issues/"+itoa(int64(n))+"/comments", w.token, map[string]any{"body": "/sofa retry"}), 201, &c)
	ev, _ := w.emu.LastEvent()
	p := payload(t, ev)
	if ev.Name != "issue_comment" || ev.Action != "created" || dig(p, "comment", "id") != float64(c.ID) ||
		dig(p, "comment", "body") != "/sofa retry" || dig(p, "comment", "user", "login") != "sofa[bot]" ||
		dig(p, "issue", "number") != float64(n) || dig(p, "issue", "pull_request", "url") == nil {
		t.Fatalf("event %s.%s %s", ev.Name, ev.Action, ev.Payload)
	}
	iss, _ := w.emu.Issue(repoName, n)
	if len(iss.Comments) != 1 || iss.Comments[0].Body != "/sofa retry" {
		t.Fatalf("comments %+v", iss.Comments)
	}
}

type prListItem struct {
	Number         int
	State          string
	MergedAt       *string `json:"merged_at"`
	MergeCommitSHA *string `json:"merge_commit_sha"`
	Head           struct{ SHA, Ref string }
}

// 4. A PR opened from branch b is found by pulls?head={owner}:b&state=all,
// open; after merging it is still found, with merged_at and
// merge_commit_sha set.
func TestAcceptance04FindByHead(t *testing.T) {
	w := newWorld(t)
	n, sha := w.openPR("b", map[string]string{"b.txt": "b\n"})
	w.openPR("other", map[string]string{"o.txt": "o\n"})
	find := func() []prListItem {
		var prs []prListItem
		w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls?head=kiesit:b&state=all&sort=created&direction=desc&per_page=100", w.token, nil), 200, &prs)
		return prs
	}
	prs := find()
	if len(prs) != 1 || prs[0].Number != n || prs[0].State != "open" || prs[0].MergedAt != nil || prs[0].Head.SHA != sha || prs[0].Head.Ref != "b" {
		t.Fatalf("found %+v", prs)
	}
	var m struct {
		SHA    string
		Merged bool
	}
	w.mustJSON(w.call("PUT", "/repos/"+repoName+"/pulls/"+itoa(int64(n))+"/merge", w.token, map[string]any{"sha": sha, "merge_method": "squash"}), 200, &m)
	if !m.Merged || m.SHA == "" {
		t.Fatalf("merge %+v", m)
	}
	prs = find()
	if len(prs) != 1 || prs[0].State != "closed" || prs[0].MergedAt == nil || prs[0].MergeCommitSHA == nil || *prs[0].MergeCommitSHA != m.SHA {
		t.Fatalf("after merge %+v", prs)
	}
	// The default state is open, so a merged PR is not found without state=all.
	var open []prListItem
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls?head=kiesit:b", w.token, nil), 200, &open)
	if len(open) != 0 {
		t.Fatalf("open %+v", open)
	}
	ev, _ := w.emu.LastEvent()
	p := payload(t, ev)
	if ev.Name != "pull_request" || ev.Action != "closed" || dig(p, "pull_request", "merged") != true ||
		dig(p, "pull_request", "merge_commit_sha") != m.SHA || dig(p, "pull_request", "head", "ref") != "b" {
		t.Fatalf("event %s.%s", ev.Name, ev.Action)
	}
	// The merge commit is on main, and squashes b.txt in.
	if b, err := w.emu.ReadFile(repoName, "main", "b.txt"); err != nil || string(b) != "b\n" {
		t.Fatalf("main b.txt %q %v", b, err)
	}
	br, _ := w.emu.Branches(repoName)
	if br["main"] != m.SHA {
		t.Fatalf("main at %s, merge %s", br["main"], m.SHA)
	}
}

// 5. Merging a PR is refused while its checks are pending (405), and
// succeeds once they pass. Merging with a sha that is no longer the head
// returns 409.
func TestAcceptance05MergeWaitsForChecks(t *testing.T) {
	w := newWorld(t, func(_ *ghemu.Options, ro *ghemu.RepoOptions) { ro.RequiredChecks = []string{"ci"} })
	n, sha := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	merge := func(sha, method string) resp {
		return w.call("PUT", "/repos/"+repoName+"/pulls/"+itoa(int64(n))+"/merge", w.token, map[string]any{"sha": sha, "merge_method": method})
	}
	w.wantStatus(merge(sha, "merge"), 405)
	w.wantStatus(merge(strings.Repeat("0", 40), "merge"), 409)
	if err := w.emu.CompleteChecks(repoName, sha, "failure"); err != nil {
		t.Fatal(err)
	}
	w.wantStatus(merge(sha, "merge"), 405)
	if _, err := w.emu.AddCheckRun(repoName, sha, ghemu.CheckRun{Name: "ci", Conclusion: "success"}); err != nil {
		t.Fatal(err)
	}
	var m struct{ SHA string }
	w.mustJSON(merge(sha, "merge"), 200, &m)
	parents := mustGit(t, w.emu.GitDir(repoName), "show", "-s", "--format=%P", m.SHA)
	if !strings.HasSuffix(parents, sha) {
		t.Fatalf("merge commit parents %s, want ...%s", parents, sha)
	}
	// Merged already: not mergeable.
	w.wantStatus(merge(sha, "merge"), 405)
}

// 6. Check runs and commit statuses combine as described under Checks,
// including no checks at all.
func TestAcceptance06ChecksCombine(t *testing.T) {
	type step struct {
		run        *ghemu.CheckRun
		status     *ghemu.Status
		want       ghemu.CheckState
		wantStatus string
	}
	cr := func(name, status, conclusion string) *ghemu.CheckRun {
		return &ghemu.CheckRun{Name: name, Status: status, Conclusion: conclusion}
	}
	st := func(ctx, state string) *ghemu.Status { return &ghemu.Status{Context: ctx, State: state} }
	cases := map[string][]step{
		"none":                {{want: ghemu.ChecksSuccess, wantStatus: "pending"}},
		"queued then success": {{run: cr("ci", "queued", ""), want: ghemu.ChecksPending}, {run: cr("ci", "", "success"), want: ghemu.ChecksSuccess}},
		"in progress":         {{run: cr("ci", "in_progress", ""), want: ghemu.ChecksPending}},
		"neutral and skipped": {{run: cr("a", "", "neutral")}, {run: cr("b", "", "skipped"), want: ghemu.ChecksSuccess}},
		"failure":             {{run: cr("a", "", "success")}, {run: cr("b", "", "failure"), want: ghemu.ChecksFailure}},
		"timed out":           {{run: cr("a", "", "timed_out"), want: ghemu.ChecksFailure}},
		"cancelled":           {{run: cr("a", "", "cancelled"), want: ghemu.ChecksFailure}},
		"action required":     {{run: cr("a", "", "action_required"), want: ghemu.ChecksFailure}},
		"status pending":      {{status: st("ext", "pending"), want: ghemu.ChecksPending, wantStatus: "pending"}},
		"status success":      {{status: st("ext", "success"), want: ghemu.ChecksSuccess, wantStatus: "success"}},
		"status error":        {{status: st("ext", "error"), want: ghemu.ChecksFailure, wantStatus: "failure"}},
		"status replaced":     {{status: st("ext", "failure")}, {status: st("ext", "success"), want: ghemu.ChecksSuccess, wantStatus: "success"}},
		"both":                {{run: cr("ci", "", "success")}, {status: st("ext", "failure"), want: ghemu.ChecksFailure, wantStatus: "failure"}},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			sha, _ := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "x", Files: map[string]string{"x": "x"}})
			for _, s := range steps {
				if s.run != nil {
					if _, err := w.emu.AddCheckRun(repoName, sha, *s.run); err != nil {
						t.Fatal(err)
					}
				}
				if s.status != nil {
					if err := w.emu.SetStatus(repoName, sha, *s.status); err != nil {
						t.Fatal(err)
					}
				}
			}
			last := steps[len(steps)-1]
			if got, _ := w.emu.Checks(repoName, sha); got != last.want {
				t.Fatalf("combined %s, want %s", got, last.want)
			}
			// What Sofa reads over REST combines to the same.
			var runs struct {
				TotalCount int `json:"total_count"`
				CheckRuns  []struct {
					Status     string
					Conclusion *string
				} `json:"check_runs"`
			}
			w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits/"+sha+"/check-runs?per_page=100", w.token, nil), 200, &runs)
			var status struct {
				State      string
				TotalCount int `json:"total_count"`
			}
			w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits/"+sha+"/status", w.token, nil), 200, &status)
			got := ghemu.ChecksSuccess
			for _, r := range runs.CheckRuns {
				if r.Conclusion != nil && (*r.Conclusion == "failure" || *r.Conclusion == "timed_out" || *r.Conclusion == "cancelled" || *r.Conclusion == "action_required") {
					got = ghemu.ChecksFailure
				}
			}
			if status.State == "failure" || status.State == "error" {
				got = ghemu.ChecksFailure
			}
			for _, r := range runs.CheckRuns {
				if r.Status != "completed" {
					got = ghemu.ChecksPending
				}
			}
			if status.State == "pending" && status.TotalCount > 0 {
				got = ghemu.ChecksPending
			}
			if got != last.want {
				t.Fatalf("REST combines to %s, want %s (runs %+v, status %+v)", got, last.want, runs, status)
			}
			if last.wantStatus != "" && status.State != last.wantStatus {
				t.Fatalf("combined status %s, want %s", status.State, last.wantStatus)
			}
		})
	}
}

// 7. A pushed commit is the PR's new head.sha, and resets its checks to
// pending.
func TestAcceptance07PushMovesHead(t *testing.T) {
	w := newWorld(t, func(_ *ghemu.Options, ro *ghemu.RepoOptions) { ro.RequiredChecks = []string{"ci"} })
	n, sha := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	if err := w.emu.CompleteChecks(repoName, sha, "success"); err != nil {
		t.Fatal(err)
	}
	if st, _ := w.emu.Checks(repoName, sha); st != ghemu.ChecksSuccess {
		t.Fatalf("checks %s", st)
	}

	dir := t.TempDir()
	mustGit(t, dir, "clone", "--quiet", w.emu.AuthCloneURL(repoName, w.token), "repo")
	repo := filepath.Join(dir, "repo")
	mustGit(t, repo, "checkout", "--quiet", "feature")
	os.WriteFile(filepath.Join(repo, "f.txt"), []byte("f2\n"), 0o644)
	mustGit(t, repo, "commit", "--quiet", "-am", "more")
	newSHA := mustGit(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "push", "--quiet", "origin", "HEAD:refs/heads/feature")

	var pr struct{ Head struct{ SHA string } }
	var prs []struct{ Head struct{ SHA string } }
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls?head=kiesit:feature&state=all", w.token, nil), 200, &prs)
	if len(prs) != 1 || prs[0].Head.SHA != newSHA {
		t.Fatalf("PR head %+v, pushed %s", prs, newSHA)
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(n)), w.token, nil), 200, &pr)
	if pr.Head.SHA != newSHA {
		t.Fatalf("PR head %s", pr.Head.SHA)
	}
	if st, _ := w.emu.Checks(repoName, newSHA); st != ghemu.ChecksPending {
		t.Fatalf("checks on the new head %s, want pending", st)
	}
	// CI's check run on the new head follows the synchronize.
	if ev := lastEvent(t, w, "pull_request", "synchronize"); dig(payload(t, ev), "after") != newSHA {
		t.Fatalf("synchronize %s", ev.Payload)
	}
	// The old sha no longer merges.
	w.wantStatus(w.call("PUT", "/repos/"+repoName+"/pulls/"+itoa(int64(n))+"/merge", w.token, map[string]any{"sha": sha}), 409)
}

// 8. An installation token clones, fetches and pushes; an expired one is
// refused with 401; one without Workflows cannot push a change to
// .github/workflows/.
func TestAcceptance08GitWithTokens(t *testing.T) {
	w := newWorld(t)
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")

	// Partial clone, then a sparse checkout, as the reconciler does.
	mustGit(t, dir, "clone", "--quiet", "--filter=blob:none", "--sparse", w.emu.AuthCloneURL(repoName, w.token), "repo")
	mustGit(t, repo, "sparse-checkout", "set", ".github")
	if _, err := os.Stat(filepath.Join(repo, ".github", "workflows", "sofa-step.yml")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "README.md")); err != nil {
		t.Fatal("README.md is not in the sparse checkout's top level:", err)
	}

	// Fetch a branch someone else pushed.
	other, _ := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "other", Files: map[string]string{"o.txt": "o"}})
	mustGit(t, repo, "fetch", "--quiet", "origin", "other")
	if got := mustGit(t, repo, "rev-parse", "FETCH_HEAD"); got != other {
		t.Fatalf("fetched %s, want %s", got, other)
	}

	// Push a new branch, then a fast-forward.
	mustGit(t, repo, "sparse-checkout", "disable")
	mustGit(t, repo, "checkout", "--quiet", "-b", "sofa/x")
	os.WriteFile(filepath.Join(repo, "x.txt"), []byte("x\n"), 0o644)
	mustGit(t, repo, "add", "x.txt")
	mustGit(t, repo, "commit", "--quiet", "-m", "x")
	mustGit(t, repo, "push", "--quiet", "origin", "HEAD:refs/heads/sofa/x")
	os.WriteFile(filepath.Join(repo, "x.txt"), []byte("x2\n"), 0o644)
	mustGit(t, repo, "commit", "--quiet", "-am", "x2")
	mustGit(t, repo, "push", "--quiet", "origin", "HEAD:refs/heads/sofa/x")
	br, _ := w.emu.Branches(repoName)
	if br["sofa/x"] != mustGit(t, repo, "rev-parse", "HEAD") {
		t.Fatalf("branch at %s", br["sofa/x"])
	}

	// A non-fast-forward push is refused.
	mustGit(t, repo, "reset", "--quiet", "--hard", "HEAD~1")
	os.WriteFile(filepath.Join(repo, "x.txt"), []byte("diverged\n"), 0o644)
	mustGit(t, repo, "commit", "--quiet", "-am", "diverged")
	if out, err := git(t, repo, "push", "origin", "HEAD:refs/heads/sofa/x"); err == nil || !strings.Contains(out, "rejected") {
		t.Fatalf("non-fast-forward push: %v\n%s", err, out)
	}
	// Even forced: the server refuses it.
	if out, err := git(t, repo, "push", "--force", "origin", "HEAD:refs/heads/sofa/x"); err == nil {
		t.Fatalf("forced push was accepted\n%s", out)
	}

	// No Workflows permission: a change under .github/workflows/ is refused.
	mustGit(t, repo, "checkout", "--quiet", "-b", "sofa/wf", "main")
	os.WriteFile(filepath.Join(repo, ".github", "workflows", "sofa-step.yml"), []byte("name: changed\non: push\njobs: {}\n"), 0o644)
	mustGit(t, repo, "commit", "--quiet", "-am", "touch a workflow")
	out, err := git(t, repo, "push", "origin", "HEAD:refs/heads/sofa/wf")
	if err == nil || !strings.Contains(out, "without `workflows` permission") {
		t.Fatalf("workflow push: %v\n%s", err, out)
	}
	if br, _ := w.emu.Branches(repoName); br["sofa/wf"] != "" {
		t.Fatal("the refused branch exists")
	}
	// A personal token has Workflows.
	pat := w.emu.PersonalToken("alice", "")
	mustGit(t, repo, "push", "--quiet", w.emu.AuthCloneURL(repoName, pat), "HEAD:refs/heads/sofa/wf")

	// An expired token is refused with 401.
	w.clock.Advance(61 * time.Minute)
	out, err = git(t, repo, "fetch", "origin", "main")
	if err == nil || !strings.Contains(out, "Authentication failed") && !strings.Contains(out, "401") {
		t.Fatalf("expired token: %v\n%s", err, out)
	}
	w.wantStatus(w.call("GET", "/repos/"+repoName, w.token, nil), 401)
	// And a fresh one works again.
	tok := w.installationToken()
	mustGit(t, repo, "fetch", "--quiet", w.emu.AuthCloneURL(repoName, tok), "main")

	// A token for another repo sees nothing.
	if err := w.emu.CreateRepo("kiesit/secret", ghemu.RepoOptions{}); err != nil {
		t.Fatal(err)
	}
	if out, err := git(t, dir, "clone", w.emu.AuthCloneURL("kiesit/secret", tok), "secret"); err == nil {
		t.Fatalf("cloned a repo outside the token's repositories\n%s", out)
	}
}

// 9. A JWT with exp more than 10 minutes after iat, or signed by another
// key, is refused.
func TestAcceptance09JWT(t *testing.T) {
	w := newWorld(t)
	now := w.clock.Now()
	path := "/repos/" + repoName + "/installation"
	id := itoa(w.app.ID)
	ok, _ := ghemu.SignJWT(id, w.app.PrivateKeyPEM, now.Add(-60*time.Second), now.Add(9*time.Minute))
	w.wantStatus(w.call("GET", path, ok, nil), 200)

	long, _ := ghemu.SignJWT(id, w.app.PrivateKeyPEM, now.Add(-60*time.Second), now.Add(10*time.Minute))
	w.wantStatus(w.call("GET", path, long, nil), 401)

	other, err := w.emu.CreateApp(ghemu.AppOptions{Slug: "other"})
	if err != nil {
		t.Fatal(err)
	}
	forged, _ := ghemu.SignJWT(id, other.PrivateKeyPEM, now.Add(-60*time.Second), now.Add(9*time.Minute))
	w.wantStatus(w.call("GET", path, forged, nil), 401)

	expired, _ := ghemu.SignJWT(id, w.app.PrivateKeyPEM, now.Add(-10*time.Minute), now.Add(-time.Second))
	w.wantStatus(w.call("GET", path, expired, nil), 401)
	future, _ := ghemu.SignJWT(id, w.app.PrivateKeyPEM, now.Add(time.Minute), now.Add(5*time.Minute))
	w.wantStatus(w.call("GET", path, future, nil), 401)

	// The other App is not installed here.
	otherOK, _ := ghemu.SignAppJWT(other.ID, other.PrivateKeyPEM, now)
	w.wantStatus(w.call("GET", path, otherOK, nil), 404)
	// A JWT is not a token for the REST API, and a token is not a JWT.
	w.wantStatus(w.call("GET", "/repos/"+repoName, ok, nil), 403)
	w.wantStatus(w.call("GET", path, w.token, nil), 401)
}

// 10. workflow_dispatch with inputs is recorded and returns 204; GET
// /actions/runs/{id} on an unknown id returns 404.
func TestAcceptance10Dispatch(t *testing.T) {
	w := newWorld(t)
	path := "/repos/" + repoName + "/actions/workflows/sofa-step.yml/dispatches"
	inputs := map[string]any{"run": "01J", "step": "implement", "attempt": "1"}

	// The App has no Actions permission; the job's GITHUB_TOKEN does.
	w.wantStatus(w.call("POST", path, w.token, map[string]any{"ref": "main", "inputs": inputs}), 403)
	gh, err := w.emu.WorkflowToken(repoName, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := w.call("POST", path, gh, map[string]any{"ref": "main", "inputs": inputs})
	w.wantStatus(r, 204)
	if len(r.body) != 0 {
		t.Fatalf("body %s", r.body)
	}
	ds := w.emu.Dispatches(repoName)
	if len(ds) != 1 || ds[0].Workflow != "sofa-step.yml" || ds[0].Ref != "main" || ds[0].Inputs["step"] != "implement" ||
		!ds[0].ByGitHubToken || ds[0].Actor != "github-actions[bot]" {
		t.Fatalf("dispatches %+v", ds)
	}
	ev, _ := w.emu.LastEvent()
	p := payload(t, ev)
	if ev.Name != "workflow_dispatch" || ev.RunID != ds[0].RunID || dig(p, "inputs", "run") != "01J" ||
		dig(p, "workflow") != ".github/workflows/sofa-step.yml" || dig(p, "ref") != "refs/heads/main" {
		t.Fatalf("event %s %s", ev.Name, ev.Payload)
	}

	var run struct {
		ID         int64
		Status     string
		Conclusion *string
		Event      string
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/actions/runs/"+itoa(ds[0].RunID), gh, nil), 200, &run)
	if run.Status != "queued" || run.Conclusion != nil || run.Event != "workflow_dispatch" {
		t.Fatalf("run %+v", run)
	}
	if err := w.emu.SetRunStatus(repoName, ds[0].RunID, "completed", "success"); err != nil {
		t.Fatal(err)
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/actions/runs/"+itoa(ds[0].RunID), gh, nil), 200, &run)
	if run.Status != "completed" || run.Conclusion == nil || *run.Conclusion != "success" {
		t.Fatalf("run %+v", run)
	}
	w.wantStatus(w.call("GET", "/repos/"+repoName+"/actions/runs/999999", gh, nil), 404)
	if err := w.emu.DeleteRun(repoName, ds[0].RunID); err != nil {
		t.Fatal(err)
	}
	w.wantStatus(w.call("GET", "/repos/"+repoName+"/actions/runs/"+itoa(ds[0].RunID), gh, nil), 404)

	// The reconciler's own workflow takes no inputs.
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/actions/workflows/sofa-reconcile.yml/dispatches", gh, map[string]any{"ref": "main"}), 204)

	// What Sofa logs and dispatches again later.
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/actions/workflows/missing.yml/dispatches", gh, map[string]any{"ref": "main"}), 404)
	w.wantStatus(w.call("POST", path, gh, map[string]any{"ref": "main", "inputs": map[string]any{"run": "x"}}), 422)
	w.wantStatus(w.call("POST", path, gh, map[string]any{"ref": "main", "inputs": map[string]any{"run": "1", "step": "s", "attempt": "1", "bogus": "1"}}), 422)
	w.wantStatus(w.call("POST", path, gh, map[string]any{"ref": "nope", "inputs": inputs}), 422)
	if got := len(w.emu.Dispatches(repoName)); got != 2 {
		t.Fatalf("%d dispatches recorded, want 2", got)
	}
}

// 11. A collaborator's permission is write; a user who isn't a collaborator
// gets 200 with permission none; a user who doesn't exist gets 404.
func TestAcceptance11CollaboratorPermission(t *testing.T) {
	w := newWorld(t)
	w.emu.CreateUser("mallory")
	var p struct {
		Permission string
		User       struct{ Login string }
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/collaborators/alice/permission", w.token, nil), 200, &p)
	if p.Permission != "write" || p.User.Login != "alice" {
		t.Fatalf("permission %+v", p)
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/collaborators/mallory/permission", w.token, nil), 200, &p)
	if p.Permission != "none" || p.User.Login != "mallory" {
		t.Fatalf("stranger's permission %+v", p)
	}
	w.wantStatus(w.call("GET", "/repos/"+repoName+"/collaborators/nobody/permission", w.token, nil), 404)
	if err := w.emu.SetCollaborator(repoName, "mallory", "admin"); err != nil {
		t.Fatal(err)
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/collaborators/mallory/permission", w.token, nil), 200, &p)
	if p.Permission != "admin" {
		t.Fatalf("permission %+v", p)
	}
}

// 12. Every paged list returns a Link header when it has more than one page.
func TestAcceptance12Paging(t *testing.T) {
	w := newWorld(t) // MaxPerPage: 2
	files := map[string]string{}
	for _, f := range []string{"a", "b", "c", "d", "e"} {
		files[f+".txt"] = f + "\n"
	}
	n, sha := w.openPR("many", files)
	for _, name := range []string{"one", "two", "three"} {
		if _, err := w.emu.AddCheckRun(repoName, sha, ghemu.CheckRun{Name: name, Conclusion: "success"}); err != nil {
			t.Fatal(err)
		}
	}
	w.openPR("more", map[string]string{"m": "m"})
	w.openPR("most", map[string]string{"n": "n"})

	follow := func(path string) []map[string]any {
		var all []map[string]any
		next := w.emu.APIURL() + path
		for pages := 0; next != ""; pages++ {
			if pages > 10 {
				t.Fatal("too many pages")
			}
			r := w.call("GET", strings.TrimPrefix(next, w.emu.APIURL()), w.token, nil)
			w.wantStatus(r, 200)
			var page []map[string]any
			var wrapped struct {
				CheckRuns []map[string]any `json:"check_runs"`
			}
			if strings.Contains(path, "check-runs") {
				w.mustJSON(r, 200, &wrapped)
				page = wrapped.CheckRuns
			} else {
				w.mustJSON(r, 200, &page)
			}
			if len(page) > 2 {
				t.Fatalf("page of %d", len(page))
			}
			all = append(all, page...)
			next = ""
			for _, part := range strings.Split(r.header.Get("Link"), ",") {
				if strings.Contains(part, `rel="next"`) {
					next = strings.Trim(strings.TrimSpace(strings.Split(part, ";")[0]), "<>")
				}
			}
			if pages == 0 && next == "" {
				t.Fatalf("%s: no Link next on the first page (Link: %q)", path, r.header.Get("Link"))
			}
		}
		return all
	}
	if got := follow("/repos/" + repoName + "/pulls/" + itoa(int64(n)) + "/files?per_page=100"); len(got) != 5 {
		t.Fatalf("%d files", len(got))
	}
	if got := follow("/repos/" + repoName + "/commits/" + sha + "/check-runs?per_page=100"); len(got) != 3 {
		t.Fatalf("%d check runs", len(got))
	}
	if got := follow("/repos/" + repoName + "/pulls?state=all&per_page=100"); len(got) != 3 {
		t.Fatalf("%d pulls", len(got))
	}
	if got := follow("/repos/" + repoName + "/issues?state=all&per_page=100"); len(got) != 3 {
		t.Fatalf("%d issues", len(got))
	}
	// A list that fits on one page has no Link.
	r := w.call("GET", "/repos/"+repoName+"/pulls?head=kiesit:many&state=all", w.token, nil)
	if r.header.Get("Link") != "" {
		t.Fatalf("Link on a single page: %s", r.header.Get("Link"))
	}
}

// 13. Merging a PR, through the API or as a human, emits
// pull_request.closed with merged true, merge_commit_sha and head.ref.
// Closing without merging emits it with merged false.
func TestAcceptance13PRClosedEvent(t *testing.T) {
	w := newWorld(t)
	check := func(n int, merged bool, mergeSHA, head string) {
		t.Helper()
		p := payload(t, lastEvent(t, w, "pull_request", "closed"))
		if dig(p, "number") != float64(n) || dig(p, "pull_request", "merged") != merged ||
			dig(p, "pull_request", "head", "ref") != head || (merged && dig(p, "pull_request", "merge_commit_sha") != mergeSHA) {
			t.Fatalf("pull_request.closed for #%d: number %v merged %v merge_commit_sha %v head.ref %v",
				n, dig(p, "number"), dig(p, "pull_request", "merged"), dig(p, "pull_request", "merge_commit_sha"), dig(p, "pull_request", "head", "ref"))
		}
	}

	byAPI, sha := w.openPR("sofa/api", map[string]string{"a.txt": "a\n"})
	var merge struct{ SHA string }
	w.mustJSON(w.call("PUT", "/repos/"+repoName+"/pulls/"+itoa(int64(byAPI))+"/merge", w.token, map[string]any{"sha": sha}), 200, &merge)
	check(byAPI, true, merge.SHA, "sofa/api")

	byHuman, _ := w.openPR("sofa/human", map[string]string{"h.txt": "h\n"})
	mergeSHA, err := w.alice.Merge(repoName, byHuman, "squash")
	if err != nil {
		t.Fatal(err)
	}
	check(byHuman, true, mergeSHA, "sofa/human")

	closed, _ := w.openPR("sofa/closed", map[string]string{"c.txt": "c\n"})
	if err := w.alice.Close(repoName, closed); err != nil {
		t.Fatal(err)
	}
	check(closed, false, "", "sofa/closed")
}
