package ghemu

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The merge queue, simplified: any open, non-draft PR can be enqueued, on
// any repo. Each queued PR gets a merge group: a merge commit of the PR's
// head onto the group ahead of it (or its base branch), on a
// gh-readonly-queue/<base>/pr-<n>-<head> branch, and
// merge_group.checks_requested, so CI runs on it. Once every check and
// workflow run on the group's commit at the front of the queue is done, a
// passing group fast-forwards the base branch and merges its PR; a failing
// one leaves the queue (reason CI_FAILURE), and the groups behind it are
// rebuilt. github-merge-queue[bot] makes the groups and merges.

const queueBot = "github-merge-queue[bot]"

type queueEntry struct {
	by         *user
	enqueuedAt time.Time
	// The PR's merge group, if built: its branch, commit, the commit it was
	// built on, and the PR head it merges.
	group, groupSHA, groupBase, groupHead string
}

// enqueue adds an open PR to the merge queue. r.gitMu and e.mu must both be
// held.
func (e *Emulator) enqueue(r *repo, iss *issue, act actor, expectedHead string) *Error {
	p := iss.pr
	switch {
	case p.merged || iss.state != "open":
		return &Error{Status: http.StatusUnprocessableEntity, Message: "Pull request is closed"}
	case p.draft:
		return &Error{Status: http.StatusUnprocessableEntity, Message: "Pull request is still a draft"}
	case expectedHead != "" && expectedHead != p.headSHA:
		return &Error{Status: http.StatusConflict, Message: "Head branch was modified. Review and try the merge again."}
	case p.queue != nil:
		return nil
	}
	p.queue = &queueEntry{by: act.user, enqueuedAt: e.clock.Now()}
	r.queue = append(r.queue, iss)
	e.touch(iss)
	e.issueEvent(r, iss, "enqueued", act, nil)
	e.advanceQueue(r)
	return nil
}

// dequeue takes a PR out of the merge queue, destroying its merge group.
// r.gitMu and e.mu must both be held.
func (e *Emulator) dequeue(r *repo, iss *issue, act actor, reason string) {
	q := iss.pr.queue
	if q == nil {
		return
	}
	destroyed := "dequeued"
	if reason == "MERGE" {
		destroyed = "merged"
	}
	e.destroyGroup(r, iss, destroyed)
	iss.pr.queue = nil
	r.queue = slices.DeleteFunc(r.queue, func(x *issue) bool { return x == iss })
	e.issueEvent(r, iss, "dequeued", act, obj{"reason": reason})
}

// advanceQueue builds the merge groups that are missing or out of date,
// and merges or dequeues the group at the front of each base branch's
// queue once its checks are done. r.gitMu and e.mu must both be held.
func (e *Emulator) advanceQueue(r *repo) {
	if len(r.queue) == 0 || r.advancing {
		return
	}
	r.advancing = true
	defer func() { r.advancing = false }()
	for e.queueStep(r) {
	}
}

// queueStep makes one pass over the queue, and reports whether it took a
// PR out of it, which calls for another pass.
func (e *Emulator) queueStep(r *repo) bool {
	bot := actor{user: e.ensureUser(queueBot, "Bot")}
	tip := map[string]string{} // base branch → the commit the next group builds on
	for _, iss := range r.queue {
		p, q := iss.pr, iss.pr.queue
		if iss.state != "open" {
			reason := "MANUAL"
			if p.merged {
				reason = "ALREADY_MERGED"
			}
			e.dequeue(r, iss, bot, reason)
			return true
		}
		base := tip[p.baseRef]
		if base == "" {
			base = e.branchSHA(r.gitDir, p.baseRef)
		}
		if q.groupSHA != "" && (q.groupBase != base || q.groupHead != p.headSHA) {
			e.destroyGroup(r, iss, "invalidated")
		}
		if q.groupSHA == "" && !e.buildGroup(r, iss, base, bot) {
			e.dequeue(r, iss, bot, "MERGE_CONFLICT")
			return true
		}
		tip[p.baseRef] = q.groupSHA
	}
	front := map[string]bool{}
	for _, iss := range r.queue {
		p, q := iss.pr, iss.pr.queue
		if front[p.baseRef] {
			continue
		}
		front[p.baseRef] = true
		st, _ := e.mergeChecks(r, q.groupSHA)
		switch {
		case st == ChecksFailure:
			e.dequeue(r, iss, bot, "CI_FAILURE")
			return true
		case st == ChecksSuccess && !e.runsPending(r, q.groupSHA):
			if e.landPR(r, iss, bot, q.groupBase, q.groupSHA) != nil {
				e.destroyGroup(r, iss, "invalidated")
				return true
			}
			e.dequeue(r, iss, bot, "MERGE")
			return true
		}
	}
	return false
}

// runsPending reports whether a workflow run on sha has not completed.
func (e *Emulator) runsPending(r *repo, sha string) bool {
	for _, ru := range r.runs {
		if ru.headSHA == sha && ru.status != "completed" && !ru.deleted {
			return true
		}
	}
	return false
}

// buildGroup makes the PR's merge group on top of base and requests checks
// on it; false means the PR does not merge cleanly onto base.
func (e *Emulator) buildGroup(r *repo, iss *issue, base string, bot actor) bool {
	p, q := iss.pr, iss.pr.queue
	tree, ok, err := e.mergeTrees(r.gitDir, "", base, p.headSHA)
	if err != nil || !ok {
		return false
	}
	msg := fmt.Sprintf("Merge pull request #%d from %s/%s\n\n%s\n", iss.number, r.owner.login, p.headRef, iss.title)
	sha, err := e.commitTree(r.gitDir, tree, []string{base, p.headSHA}, msg, e.userIdentity(q.by), e.githubIdentity())
	if err != nil {
		return false
	}
	group := fmt.Sprintf("gh-readonly-queue/%s/pr-%d-%s", p.baseRef, iss.number, p.headSHA)
	before := e.refs(r.gitDir)
	if e.updateRef(r.gitDir, group, sha, before[group]) != nil {
		return false
	}
	q.group, q.groupSHA, q.groupBase, q.groupHead = group, sha, base, p.headSHA
	e.refsChanged(r, bot, before, e.refs(r.gitDir))
	e.emit(r, "merge_group", "checks_requested", bot, obj{"merge_group": e.mergeGroupJSON(r, iss)})
	e.queueRequiredChecks(r, sha, group, "merge_group")
	return true
}

// destroyGroup emits merge_group.destroyed and deletes the group's branch.
func (e *Emulator) destroyGroup(r *repo, iss *issue, reason string) {
	q := iss.pr.queue
	if q == nil || q.groupSHA == "" {
		return
	}
	bot := actor{user: e.ensureUser(queueBot, "Bot")}
	e.emit(r, "merge_group", "destroyed", bot, obj{"reason": reason, "merge_group": e.mergeGroupJSON(r, iss)})
	before := e.refs(r.gitDir)
	if before[q.group] == q.groupSHA {
		_, _ = e.runGit(r.gitDir, nil, nil, "update-ref", "-d", "refs/heads/"+q.group, q.groupSHA)
		e.refsChanged(r, bot, before, e.refs(r.gitDir))
	}
	q.group, q.groupSHA, q.groupBase, q.groupHead = "", "", "", ""
}

func (e *Emulator) mergeGroupJSON(r *repo, iss *issue) obj {
	q := iss.pr.queue
	var head any
	if ci, err := e.commitInfo(r.gitDir, q.groupSHA); err == nil {
		head = obj{
			"id": ci.sha, "tree_id": ci.tree, "message": strings.TrimRight(ci.message, "\n"), "timestamp": ts(ci.committer.when),
			"author":    obj{"name": ci.author.name, "email": ci.author.email},
			"committer": obj{"name": ci.committer.name, "email": ci.committer.email},
		}
	}
	return obj{
		"head_sha": q.groupSHA, "head_ref": "refs/heads/" + q.group,
		"base_sha": q.groupBase, "base_ref": "refs/heads/" + iss.pr.baseRef, "head_commit": head,
	}
}

// kickQueue works on the merge queue after something it waits on changed:
// a check, a status, a run, a branch or a PR. It needs r's git lock; when
// someone holds it, it tries again a second later. e.mu must be held.
func (e *Emulator) kickQueue(r *repo) {
	if len(r.queue) == 0 || r.advancing {
		return
	}
	if !r.gitMu.TryLock() {
		e.after(time.Second, func() { e.kickQueue(r) })
		return
	}
	defer r.gitMu.Unlock()
	e.advanceQueue(r)
}

// ---- Go API ----

// MergeQueueEntry is a PR in a merge queue, with its merge group.
type MergeQueueEntry struct {
	PR      int
	BaseRef string
	// Group is the merge group's branch, gh-readonly-queue/..., and
	// GroupSHA its commit: what CI checks. Empty while it is being rebuilt.
	Group, GroupSHA string
}

// MergeQueue returns repo's merge queue, front first.
func (e *Emulator) MergeQueue(repo string) ([]MergeQueueEntry, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return nil, fmt.Errorf("ghemu: no repo %q", repo)
	}
	var out []MergeQueueEntry
	for _, iss := range r.queue {
		q := iss.pr.queue
		out = append(out, MergeQueueEntry{PR: iss.number, BaseRef: iss.pr.baseRef, Group: q.group, GroupSHA: q.groupSHA})
	}
	return out, nil
}

// Enqueue adds a PR to the merge queue (pull_request.enqueued, then
// merge_group.checks_requested for its merge group).
func (h *Human) Enqueue(name string, n int) error {
	return h.withQueue(name, n, func(r *repo, iss *issue, act actor) error {
		return asError(h.e.enqueue(r, iss, act, ""))
	})
}

// Dequeue takes a PR out of the merge queue (pull_request.dequeued with
// reason MANUAL, and merge_group.destroyed).
func (h *Human) Dequeue(name string, n int) error {
	return h.withQueue(name, n, func(r *repo, iss *issue, act actor) error {
		h.e.dequeue(r, iss, act, "MANUAL")
		h.e.advanceQueue(r)
		return nil
	})
}

func (h *Human) withQueue(name string, n int, fn func(r *repo, iss *issue, act actor) error) error {
	rp, err := h.e.lookupRepo(name)
	if err != nil {
		return err
	}
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	return h.withPR(name, n, fn)
}
