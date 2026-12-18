package ghemu_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
)

// eventsSince returns the events after seq named one of names.
func eventsSince(w *world, seq int64, names ...string) []ghemu.Event {
	var out []ghemu.Event
	for _, ev := range w.emu.Events(seq) {
		if slices.Contains(names, ev.Name) {
			out = append(out, ev)
		}
	}
	return out
}

func lastSeq(w *world) int64 {
	ev, _ := w.emu.LastEvent()
	return ev.Seq
}

func names(evs []ghemu.Event) []string {
	var out []string
	for _, ev := range evs {
		out = append(out, strings.TrimSuffix(ev.Name+"."+ev.Action, "."))
	}
	return out
}

func (w *world) gql(query string, vars map[string]any) map[string]any {
	w.t.Helper()
	b, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, _ := http.NewRequest("POST", w.emu.GraphQLURL(), bytes.NewReader(b))
	req.Header.Set("Authorization", "bearer "+w.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil || m["errors"] != nil {
		w.t.Fatalf("graphql: %v %s", err, out)
	}
	return m["data"].(map[string]any)
}

func prNodeID(w *world, n int) string {
	var pr struct {
		NodeID string `json:"node_id"`
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(n)), w.token, nil), 200, &pr)
	return pr.NodeID
}

// Every branch update emits push, with create and delete for new and
// deleted branches, whichever way the branch moved.
func TestPushEvents(t *testing.T) {
	w := newWorld(t)
	branches, _ := w.emu.Branches(repoName)
	main0 := branches["main"]

	seq := lastSeq(w)
	sha1, _ := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "feature", Files: map[string]string{"a.txt": "a\n"}, Message: "add a"})
	evs := eventsSince(w, seq, "push", "create", "delete")
	if got := names(evs); !slices.Equal(got, []string{"create", "push"}) {
		t.Fatalf("new branch: events %v", got)
	}
	if p := payload(t, evs[0]); p["ref"] != "feature" || p["ref_type"] != "branch" {
		t.Errorf("create %v %v", p["ref"], p["ref_type"])
	}
	p := payload(t, evs[1])
	commits := p["commits"].([]any)
	if p["ref"] != "refs/heads/feature" || p["before"] != strings.Repeat("0", 40) || p["after"] != sha1 || p["created"] != true ||
		len(commits) != 1 || dig(commits[0], "id") != sha1 || dig(commits[0], "message") != "add a" ||
		!slices.Equal(dig(commits[0], "added").([]any), []any{"a.txt"}) || dig(p, "head_commit", "id") != sha1 ||
		p["compare"] != w.emu.URL()+"/"+repoName+"/commit/"+sha1 || dig(p, "pusher", "name") != "alice" {
		t.Errorf("push to a new branch: %s", evs[1].Payload)
	}

	seq = lastSeq(w)
	sha2, _ := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "feature", Files: map[string]string{"a.txt": "b\n"}, Message: "change a"})
	evs = eventsSince(w, seq, "push", "create", "delete")
	p = payload(t, evs[0])
	if len(evs) != 1 || p["before"] != sha1 || p["after"] != sha2 || p["created"] != false || p["forced"] != false ||
		len(p["commits"].([]any)) != 1 || !slices.Equal(dig(p["commits"].([]any)[0], "modified").([]any), []any{"a.txt"}) ||
		p["compare"] != w.emu.URL()+"/"+repoName+"/compare/"+sha1[:12]+"..."+sha2[:12] {
		t.Errorf("push: %v %s", names(evs), evs[0].Payload)
	}

	// A force update through REST.
	seq = lastSeq(w)
	w.wantStatus(w.call("PATCH", "/repos/"+repoName+"/git/refs/heads/feature", w.token, map[string]any{"sha": main0, "force": true}), 200)
	evs = eventsSince(w, seq, "push")
	if len(evs) != 1 || payload(t, evs[0])["forced"] != true || len(payload(t, evs[0])["commits"].([]any)) != 0 {
		t.Errorf("forced push: %v", names(evs))
	}

	// Deleting the branch.
	seq = lastSeq(w)
	w.wantStatus(w.call("DELETE", "/repos/"+repoName+"/git/refs/heads/feature", w.token, nil), 204)
	evs = eventsSince(w, seq, "push", "create", "delete")
	if got := names(evs); !slices.Equal(got, []string{"push", "delete"}) {
		t.Fatalf("delete: events %v", got)
	}
	if p := payload(t, evs[0]); p["deleted"] != true || p["after"] != strings.Repeat("0", 40) || p["head_commit"] != nil {
		t.Errorf("push on delete: %s", evs[0].Payload)
	}

	// Merging a PR pushes its base.
	pr, _ := w.openPR("other", map[string]string{"o.txt": "o\n"})
	seq = lastSeq(w)
	merge, err := w.alice.Merge(repoName, pr, "merge")
	if err != nil {
		t.Fatal(err)
	}
	evs = eventsSince(w, seq, "push")
	if len(evs) != 1 || payload(t, evs[0])["ref"] != "refs/heads/main" || payload(t, evs[0])["after"] != merge ||
		len(payload(t, evs[0])["commits"].([]any)) != 2 {
		t.Errorf("merge push: %v", names(evs))
	}
}

// The PR actions Amp's subscriptions and spawners use, through REST and
// the Go API, and pull_request_review among an App's default events.
func TestPullRequestActions(t *testing.T) {
	w := newWorld(t, func(_ *ghemu.Options, ro *ghemu.RepoOptions) { ro.Collaborators["bob"] = "write" })
	pr, _ := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	base := "/repos/" + repoName + "/pulls/" + itoa(int64(pr))

	seq := lastSeq(w)
	var after struct {
		RequestedReviewers []struct{ Login string } `json:"requested_reviewers"`
	}
	w.mustJSON(w.call("POST", base+"/requested_reviewers", w.token, map[string]any{"reviewers": []string{"bob"}}), 201, &after)
	if len(after.RequestedReviewers) != 1 || after.RequestedReviewers[0].Login != "bob" {
		t.Errorf("requested_reviewers %+v", after)
	}
	w.wantStatus(w.call("POST", base+"/requested_reviewers", w.token, map[string]any{"reviewers": []string{"mallory"}}), 422)
	w.wantStatus(w.call("DELETE", base+"/requested_reviewers", w.token, map[string]any{"reviewers": []string{"bob"}}), 200)
	title := "New title"
	w.wantStatus(w.call("PATCH", base, w.token, map[string]any{"title": title}), 200)
	w.alice.SetDraft(repoName, pr, true)
	w.alice.SetDraft(repoName, pr, false)
	w.alice.RequestReview(repoName, pr, "bob")
	if _, err := w.emu.As("bob").Review(repoName, pr, "APPROVE", ""); err != nil {
		t.Fatal(err)
	}
	evs := eventsSince(w, seq, "pull_request", "pull_request_review")
	want := []string{"pull_request.review_requested", "pull_request.review_request_removed", "pull_request.edited",
		"pull_request.converted_to_draft", "pull_request.ready_for_review", "pull_request.review_requested",
		"pull_request_review.submitted"}
	if got := names(evs); !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	if p := payload(t, evs[0]); dig(p, "requested_reviewer", "login") != "bob" || len(dig(p, "pull_request", "requested_reviewers").([]any)) != 1 {
		t.Errorf("review_requested %s", evs[0].Payload)
	}
	if p := payload(t, evs[2]); dig(p, "changes", "title", "from") != "Do feature" || dig(p, "pull_request", "title") != title {
		t.Errorf("edited %s", evs[2].Payload)
	}

	// An App with no events set subscribes to the ones ghemu sends.
	jwt, _ := ghemu.SignAppJWT(w.app.ID, w.app.PrivateKeyPEM, w.clock.Now())
	var inst struct{ Events []string }
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/installation", jwt, nil), 200, &inst)
	for _, ev := range []string{"push", "create", "delete", "pull_request_review", "workflow_job", "merge_group"} {
		if !slices.Contains(inst.Events, ev) {
			t.Errorf("default events %v lack %s", inst.Events, ev)
		}
	}
}

// Actions jobs emit workflow_job queued, in_progress and completed, and a
// push starts the workflows of the pushed commit, on its branch.
func TestWorkflowJobEvents(t *testing.T) {
	f := newFake()
	w := newActionsWorld(t, f.run, ghemu.Faults{}, nil)
	seq := lastSeq(w)
	sha, _ := w.alice.Commit(repoName, ghemu.CommitOptions{Branch: "feature", Files: map[string]string{
		".github/workflows/ci.yml": "name: ci\non:\n  push:\n    branches: [feature]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: sofa test\n",
	}})
	for range 5 {
		w.clock.Advance(5 * time.Second)
		w.emu.WaitJobs()
	}
	evs := eventsSince(w, seq, "workflow_job")
	if got := names(evs); !slices.Equal(got, []string{"workflow_job.queued", "workflow_job.in_progress", "workflow_job.completed"}) {
		t.Fatalf("events %v", got)
	}
	p := payload(t, evs[2])
	if dig(p, "workflow_job", "conclusion") != "success" || dig(p, "workflow_job", "head_sha") != sha ||
		dig(p, "workflow_job", "head_branch") != "feature" || dig(p, "workflow_job", "workflow_name") != "ci" {
		t.Errorf("completed %s", evs[2].Payload)
	}
	if q := payload(t, evs[0]); dig(q, "workflow_job", "status") != "queued" || dig(q, "workflow_job", "conclusion") != nil {
		t.Errorf("queued %s", evs[0].Payload)
	}
	runs := w.emu.Runs(repoName)
	if r := runs[len(runs)-1]; r.Event != "push" || r.HeadBranch != "feature" || r.HeadSHA != sha {
		t.Errorf("run %+v", r)
	}
}

// A queued PR gets a merge group that CI checks; a passing group merges,
// a failing one leaves the queue and the groups behind it are rebuilt.
func TestMergeQueue(t *testing.T) {
	w := newWorld(t, func(_ *ghemu.Options, ro *ghemu.RepoOptions) { ro.RequiredChecks = []string{"ci"} })
	pr1, head1 := w.openPR("one", map[string]string{"one.txt": "1\n"})
	pr2, _ := w.openPR("two", map[string]string{"two.txt": "2\n"})
	branches, _ := w.emu.Branches(repoName)
	main0 := branches["main"]

	seq := lastSeq(w)
	d := w.gql(`mutation($id: ID!) { enqueuePullRequest(input: {pullRequestId: $id}) { mergeQueueEntry { position state headCommit { oid } pullRequest { number isInMergeQueue isMergeQueueEnabled } } } }`,
		map[string]any{"id": prNodeID(w, pr1)})
	entry := dig(d, "enqueuePullRequest", "mergeQueueEntry")
	if dig(entry, "position") != 1.0 || dig(entry, "state") != "AWAITING_CHECKS" || dig(entry, "pullRequest", "number") != float64(pr1) {
		t.Errorf("entry %v", entry)
	}
	if err := w.alice.Enqueue(repoName, pr2); err != nil {
		t.Fatal(err)
	}
	q, _ := w.emu.MergeQueue(repoName)
	if len(q) != 2 || q[0].PR != pr1 || q[1].PR != pr2 || q[0].Group != "gh-readonly-queue/main/pr-"+itoa(int64(pr1))+"-"+head1 {
		t.Fatalf("queue %+v", q)
	}
	g1, g2 := q[0].GroupSHA, q[1].GroupSHA
	if dig(entry, "headCommit", "oid") != g1 {
		t.Errorf("entry head %v, group %s", dig(entry, "headCommit", "oid"), g1)
	}
	evs := eventsSince(w, seq, "pull_request", "merge_group", "create")
	want := []string{"pull_request.enqueued", "create", "merge_group.checks_requested", "pull_request.enqueued", "create", "merge_group.checks_requested"}
	if got := names(evs); !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	mg := payload(t, evs[2])
	if dig(mg, "merge_group", "head_sha") != g1 || dig(mg, "merge_group", "base_sha") != main0 ||
		dig(mg, "merge_group", "head_ref") != "refs/heads/"+q[0].Group || dig(mg, "merge_group", "base_ref") != "refs/heads/main" {
		t.Errorf("checks_requested %s", evs[2].Payload)
	}
	// The second group is built on the first.
	if dig(payload(t, evs[5]), "merge_group", "base_sha") != g1 {
		t.Errorf("second group's base %v, want %s", dig(payload(t, evs[5]), "merge_group", "base_sha"), g1)
	}
	if st, _ := w.emu.Checks(repoName, g1); st != ghemu.ChecksPending {
		t.Fatalf("group checks %s", st)
	}

	// The first group fails: PR 1 leaves the queue, PR 2's group is
	// rebuilt on main.
	seq = lastSeq(w)
	w.emu.CompleteChecks(repoName, g1, "failure")
	evs = eventsSince(w, seq, "pull_request", "merge_group")
	want = []string{"merge_group.destroyed", "pull_request.dequeued", "merge_group.destroyed", "merge_group.checks_requested"}
	if got := names(evs); !slices.Equal(got, want) {
		t.Fatalf("after failure: events %v, want %v", got, want)
	}
	if p := payload(t, evs[1]); p["reason"] != "CI_FAILURE" || p["number"] != float64(pr1) {
		t.Errorf("dequeued %s", evs[1].Payload)
	}
	if p := payload(t, evs[2]); p["reason"] != "invalidated" || dig(p, "merge_group", "head_sha") != g2 {
		t.Errorf("destroyed %s", evs[2].Payload)
	}
	q, _ = w.emu.MergeQueue(repoName)
	if len(q) != 1 || q[0].PR != pr2 || q[0].GroupSHA == g2 {
		t.Fatalf("queue %+v", q)
	}
	if iss, _ := w.emu.Issue(repoName, pr1); iss.State != "open" || iss.PR.Merged {
		t.Errorf("PR 1 %+v", iss)
	}

	// PR 2's group passes: main moves to it and PR 2 is merged.
	g2 = q[0].GroupSHA
	seq = lastSeq(w)
	w.emu.CompleteChecks(repoName, g2, "success")
	branches, _ = w.emu.Branches(repoName)
	if branches["main"] != g2 {
		t.Errorf("main %s, want the group %s", branches["main"], g2)
	}
	if _, ok := branches[q[0].Group]; ok {
		t.Errorf("group branch %s left", q[0].Group)
	}
	if iss, _ := w.emu.Issue(repoName, pr2); !iss.PR.Merged || iss.PR.MergeSHA != g2 {
		t.Errorf("PR 2 %+v", iss.PR)
	}
	evs = eventsSince(w, seq, "pull_request", "merge_group")
	want = []string{"pull_request.closed", "merge_group.destroyed", "pull_request.dequeued"}
	if got := names(evs); !slices.Equal(got, want) {
		t.Fatalf("after success: events %v, want %v", got, want)
	}
	if payload(t, evs[1])["reason"] != "merged" || payload(t, evs[2])["reason"] != "MERGE" {
		t.Errorf("reasons %s %s", evs[1].Payload, evs[2].Payload)
	}

	// Dequeuing by hand.
	w.alice.Enqueue(repoName, pr1)
	seq = lastSeq(w)
	d = w.gql(`mutation($id: ID!) { dequeuePullRequest(input: {id: $id}) { mergeQueueEntry { state } } }`, map[string]any{"id": prNodeID(w, pr1)})
	if dig(d, "dequeuePullRequest", "mergeQueueEntry", "state") != "LOCKED" {
		t.Errorf("dequeue %v", d)
	}
	evs = eventsSince(w, seq, "pull_request")
	if len(evs) != 1 || payload(t, evs[0])["reason"] != "MANUAL" {
		t.Errorf("manual dequeue %v", names(evs))
	}
	if q, _ := w.emu.MergeQueue(repoName); len(q) != 0 {
		t.Errorf("queue %+v", q)
	}
}

// The new events' payloads have GitHub's shape (testdata/fixtures/webhooks).
func TestNewEventShapes(t *testing.T) {
	f := newFake()
	w := newActionsWorld(t, f.run, ghemu.Faults{}, map[string]string{
		".github/workflows/ci.yml": "name: ci\non: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: sofa test\n",
	})
	w.emu.SetCollaborator(repoName, "bob", "write")
	pr, _ := w.openPR("feature", map[string]string{"f.txt": "f\n"})
	for range 5 {
		w.clock.Advance(5 * time.Second)
		w.emu.WaitJobs()
	}
	w.alice.RequestReview(repoName, pr, "bob")
	w.alice.RemoveReviewRequest(repoName, pr, "bob")
	w.alice.SetDraft(repoName, pr, true)
	w.alice.SetDraft(repoName, pr, false)
	w.emu.As("bob").Review(repoName, pr, "APPROVE", "")
	if err := w.alice.Enqueue(repoName, pr); err != nil {
		t.Fatal(err)
	}
	w.wantStatus(w.call("DELETE", "/repos/"+repoName+"/git/refs/heads/feature", w.token, nil), 204)

	for fixture, ev := range map[string][2]string{
		"webhooks/push.json":                                {"push", ""},
		"webhooks/create.json":                              {"create", ""},
		"webhooks/delete.json":                              {"delete", ""},
		"webhooks/workflow_job.queued.json":                 {"workflow_job", "queued"},
		"webhooks/workflow_job.in_progress.json":            {"workflow_job", "in_progress"},
		"webhooks/workflow_job.completed.json":              {"workflow_job", "completed"},
		"webhooks/pull_request.review_requested.json":       {"pull_request", "review_requested"},
		"webhooks/pull_request.review_request_removed.json": {"pull_request", "review_request_removed"},
		"webhooks/pull_request.converted_to_draft.json":     {"pull_request", "converted_to_draft"},
		"webhooks/pull_request.ready_for_review.json":       {"pull_request", "ready_for_review"},
		"webhooks/pull_request_review.submitted.json":       {"pull_request_review", "submitted"},
		"webhooks/merge_group.checks_requested.json":        {"merge_group", "checks_requested"},
	} {
		t.Run(fixture, func(t *testing.T) {
			if ev[0] == "push" {
				// The fixture is a push with a commit; the delete is last.
				for _, e := range slices.Backward(w.emu.Events(0)) {
					if e.Name == "push" && payload(t, e)["deleted"] == false {
						checkShape(t, fixture, e.Payload)
						return
					}
				}
			}
			checkShape(t, fixture, lastEvent(t, w, ev[0], ev[1]).Payload)
		})
	}
}
