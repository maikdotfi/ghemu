package ghemu

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type label struct {
	id          int64
	name        string
	color       string
	description string
}

type issue struct {
	id          int64
	number      int
	title       string
	body        string
	user        *user
	labels      []*label
	state       string // open, closed
	stateReason string
	createdAt   time.Time
	updatedAt   time.Time
	closedAt    *time.Time
	closedBy    *user
	assignees   []*user
	comments    []*comment
	pr          *pull // nil for an issue
}

// review is a submitted pull request review.
type review struct {
	id          int64
	user        *user
	state       string // APPROVED, CHANGES_REQUESTED, COMMENTED
	body        string
	commitSHA   string
	submittedAt time.Time
}

type comment struct {
	id        int64
	body      string
	user      *user
	createdAt time.Time
	updatedAt time.Time
}

type pull struct {
	id          int64
	headRef     string
	headSHA     string
	baseRef     string
	draft       bool
	merged      bool
	mergedAt    *time.Time
	mergeSHA    string
	mergedBy    *user
	baseAtMerge string // the base branch's head before the merge
	reviews     []*review
	requested   []*user     // requested reviewers who have not reviewed since
	queue       *queueEntry // set while the PR is in the merge queue
}

func validationFailed(errs ...map[string]any) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Message: "Validation Failed", Errors: errs}
}

// ---- operations; e.mu must be held ----

func (e *Emulator) touch(iss *issue) { iss.updatedAt = e.clock.Now() }

// issueEvent emits an issues or pull_request event about iss.
func (e *Emulator) issueEvent(r *repo, iss *issue, action string, act actor, extra obj) {
	p := obj{}
	for k, v := range extra {
		p[k] = v
	}
	if iss.pr != nil {
		p["number"] = iss.number
		p["pull_request"] = e.pullJSON(r, iss, true)
		e.emit(r, "pull_request", action, act, p)
		return
	}
	p["issue"] = e.issueJSON(r, iss)
	e.emit(r, "issues", action, act, p)
}

func (e *Emulator) openIssue(r *repo, act actor, title, body string, labels []string) (*issue, *Error) {
	if strings.TrimSpace(title) == "" {
		return nil, validationFailed(map[string]any{"resource": "Issue", "code": "missing_field", "field": "title"})
	}
	now := e.clock.Now()
	iss := &issue{id: e.newID(), number: len(r.issues) + 1, title: title, body: body, user: act.user, state: "open", createdAt: now, updatedAt: now}
	r.issues = append(r.issues, iss)
	e.issueEvent(r, iss, "opened", act, nil)
	e.addLabels(r, iss, act, labels)
	return iss, nil
}

func (e *Emulator) repoLabel(r *repo, name string) *label {
	l := r.labels[strings.ToLower(name)]
	if l == nil {
		l = &label{id: e.newID(), name: name, color: "ededed"}
		r.labels[strings.ToLower(name)] = l
	}
	return l
}

// addLabels adds labels, creating them in the repo as needed, and emits a
// labeled event for each one that was not already on the issue.
func (e *Emulator) addLabels(r *repo, iss *issue, act actor, names []string) {
	for _, n := range names {
		if strings.TrimSpace(n) == "" {
			continue
		}
		l := e.repoLabel(r, n)
		have := false
		for _, x := range iss.labels {
			if x == l {
				have = true
			}
		}
		if have {
			continue
		}
		iss.labels = append(iss.labels, l)
		e.touch(iss)
		e.issueEvent(r, iss, "labeled", act, obj{"label": labelJSON(e, r, l)})
	}
}

func (e *Emulator) removeLabel(r *repo, iss *issue, act actor, name string) *Error {
	for i, l := range iss.labels {
		if strings.EqualFold(l.name, name) {
			iss.labels = append(iss.labels[:i:i], iss.labels[i+1:]...)
			e.touch(iss)
			e.issueEvent(r, iss, "unlabeled", act, obj{"label": labelJSON(e, r, l)})
			return nil
		}
	}
	return &Error{Status: http.StatusNotFound, Message: "Label does not exist"}
}

func (e *Emulator) addComment(r *repo, iss *issue, act actor, body string) (*comment, *Error) {
	if body == "" {
		return nil, validationFailed(map[string]any{"resource": "IssueComment", "code": "missing_field", "field": "body"})
	}
	now := e.clock.Now()
	c := &comment{id: e.newID(), body: body, user: act.user, createdAt: now, updatedAt: now}
	iss.comments = append(iss.comments, c)
	e.touch(iss)
	e.emit(r, "issue_comment", "created", act, obj{"issue": e.issueJSON(r, iss), "comment": e.commentJSON(r, iss, c)})
	return c, nil
}

type issueEdit struct {
	title, body, state, stateReason *string
}

func (e *Emulator) editIssue(r *repo, iss *issue, act actor, ed issueEdit) *Error {
	changes := obj{}
	if ed.title != nil && *ed.title != iss.title {
		changes["title"] = obj{"from": iss.title}
		iss.title = *ed.title
	}
	if ed.body != nil && *ed.body != iss.body {
		changes["body"] = obj{"from": iss.body}
		iss.body = *ed.body
	}
	if len(changes) > 0 {
		e.touch(iss)
		e.issueEvent(r, iss, "edited", act, obj{"changes": changes})
	}
	if ed.state == nil || *ed.state == iss.state {
		return nil
	}
	now := e.clock.Now()
	switch *ed.state {
	case "closed":
		if iss.pr != nil && iss.pr.merged {
			return nil
		}
		iss.state = "closed"
		iss.closedAt, iss.closedBy = &now, act.user
		iss.stateReason = "completed"
		if ed.stateReason != nil && *ed.stateReason != "" {
			iss.stateReason = *ed.stateReason
		}
		if iss.pr != nil {
			iss.stateReason = ""
		}
		e.touch(iss)
		e.issueEvent(r, iss, "closed", act, nil)
		e.kickQueue(r)
	case "open":
		if iss.pr != nil && iss.pr.merged {
			return validationFailed(map[string]any{"resource": "PullRequest", "code": "custom", "message": "state cannot be changed. The pull request has been merged."})
		}
		iss.state = "open"
		iss.closedAt, iss.closedBy = nil, nil
		iss.stateReason = ""
		if iss.pr == nil {
			iss.stateReason = "reopened"
		}
		e.touch(iss)
		e.issueEvent(r, iss, "reopened", act, nil)
		if iss.pr != nil {
			if sha := e.branchSHA(r.gitDir, iss.pr.headRef); sha != "" {
				iss.pr.headSHA = sha
			}
		}
	default:
		return validationFailed(map[string]any{"resource": "Issue", "code": "invalid", "field": "state"})
	}
	return nil
}

// setLabels makes names the labels of iss, emitting unlabeled and labeled
// for the difference.
func (e *Emulator) setLabels(r *repo, iss *issue, act actor, names []string) {
	keep := map[string]bool{}
	for _, n := range names {
		keep[strings.ToLower(n)] = true
	}
	for _, l := range append([]*label(nil), iss.labels...) {
		if !keep[strings.ToLower(l.name)] {
			_ = e.removeLabel(r, iss, act, l.name)
		}
	}
	e.addLabels(r, iss, act, names)
}

// editComment changes a comment's body.
func (e *Emulator) editComment(r *repo, iss *issue, c *comment, act actor, body string) *Error {
	if body == "" {
		return validationFailed(map[string]any{"resource": "IssueComment", "code": "missing_field", "field": "body"})
	}
	if body == c.body {
		return nil
	}
	old := c.body
	c.body, c.updatedAt = body, e.clock.Now()
	e.emit(r, "issue_comment", "edited", act, obj{"issue": e.issueJSON(r, iss), "comment": e.commentJSON(r, iss, c), "changes": obj{"body": obj{"from": old}}})
	return nil
}

// findComment finds a comment of r by id.
func (r *repo) findComment(id int64) (*issue, *comment) {
	for _, iss := range r.issues {
		for _, c := range iss.comments {
			if c.id == id {
				return iss, c
			}
		}
	}
	return nil, nil
}

// mergeState is whether an open PR merges cleanly and what blocks it, as
// REST's mergeable and mergeable_state: clean, dirty (conflicts), blocked
// (checks), draft, or unknown. Closed PRs are unknown.
func (e *Emulator) mergeState(r *repo, iss *issue) (mergeable bool, state string) {
	p := iss.pr
	if p.merged || iss.state != "open" {
		return false, "unknown"
	}
	_, ok, err := e.mergeTrees(r.gitDir, "", e.branchSHA(r.gitDir, p.baseRef), p.headSHA)
	st, _ := e.mergeChecks(r, p.headSHA)
	switch {
	case err != nil:
		return false, "unknown"
	case !ok:
		return false, "dirty"
	case st != ChecksSuccess:
		return true, "blocked"
	case p.draft:
		return true, "draft"
	}
	return true, "clean"
}

// setAssignees makes users the assignees of iss, emitting assigned and
// unassigned for the difference.
func (e *Emulator) setAssignees(r *repo, iss *issue, act actor, users []*user) {
	want := map[*user]bool{}
	for _, u := range users {
		want[u] = true
	}
	for _, u := range append([]*user(nil), iss.assignees...) {
		if !want[u] {
			e.unassign(r, iss, act, u)
		}
	}
	for _, u := range users {
		e.assign(r, iss, act, u)
	}
}

func (e *Emulator) assign(r *repo, iss *issue, act actor, u *user) {
	for _, x := range iss.assignees {
		if x == u {
			return
		}
	}
	iss.assignees = append(iss.assignees, u)
	e.touch(iss)
	e.issueEvent(r, iss, "assigned", act, obj{"assignee": e.userJSON(u)})
}

func (e *Emulator) unassign(r *repo, iss *issue, act actor, u *user) {
	for i, x := range iss.assignees {
		if x == u {
			iss.assignees = append(iss.assignees[:i:i], iss.assignees[i+1:]...)
			e.touch(iss)
			e.issueEvent(r, iss, "unassigned", act, obj{"assignee": e.userJSON(u)})
			return
		}
	}
}

// requestReview asks u to review the PR. The author cannot be asked.
func (e *Emulator) requestReview(r *repo, iss *issue, act actor, u *user) *Error {
	if u == iss.user {
		return validationFailed(map[string]any{"resource": "PullRequest", "code": "custom", "message": "Review cannot be requested from pull request author."})
	}
	for _, x := range iss.pr.requested {
		if x == u {
			return nil
		}
	}
	iss.pr.requested = append(iss.pr.requested, u)
	e.touch(iss)
	e.issueEvent(r, iss, "review_requested", act, obj{"requested_reviewer": e.userJSON(u)})
	return nil
}

func (e *Emulator) unrequestReview(r *repo, iss *issue, act actor, u *user) {
	for i, x := range iss.pr.requested {
		if x == u {
			iss.pr.requested = append(iss.pr.requested[:i:i], iss.pr.requested[i+1:]...)
			e.touch(iss)
			e.issueEvent(r, iss, "review_request_removed", act, obj{"requested_reviewer": e.userJSON(u)})
			return
		}
	}
}

// submitReview reviews the PR's head as the actor: event APPROVE,
// REQUEST_CHANGES or COMMENT, as GitHub's API names them.
func (e *Emulator) submitReview(r *repo, iss *issue, act actor, event, body string) (*review, *Error) {
	state := map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[event]
	switch {
	case state == "":
		return nil, validationFailed(map[string]any{"resource": "PullRequestReview", "field": "event", "code": "invalid"})
	case iss.state != "open":
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Unprocessable Entity", Errors: []map[string]any{{"message": "Can not add a review to a closed pull request."}}}
	case act.user == iss.user && state != "COMMENTED":
		verb := map[string]string{"APPROVED": "approve", "CHANGES_REQUESTED": "request changes on"}[state]
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Unprocessable Entity", Errors: []map[string]any{{"message": "Can not " + verb + " your own pull request"}}}
	case state != "APPROVED" && strings.TrimSpace(body) == "":
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Unprocessable Entity", Errors: []map[string]any{{"message": "Body can't be blank"}}}
	}
	rv := &review{id: e.newID(), user: act.user, state: state, body: body, commitSHA: iss.pr.headSHA, submittedAt: e.clock.Now()}
	iss.pr.reviews = append(iss.pr.reviews, rv)
	for i, x := range iss.pr.requested {
		if x == act.user {
			iss.pr.requested = append(iss.pr.requested[:i:i], iss.pr.requested[i+1:]...)
			break
		}
	}
	e.touch(iss)
	e.emit(r, "pull_request_review", "submitted", act, obj{"review": e.reviewJSON(r, iss, rv), "pull_request": e.pullJSON(r, iss, false)})
	return rv, nil
}

// reviewDecision is GitHub's: CHANGES_REQUESTED if anyone's latest
// approving or blocking review requests changes, APPROVED if someone
// approved, else "" (no review required).
func reviewDecision(p *pull) string {
	latest := map[*user]string{}
	for _, rv := range p.reviews {
		if rv.state == "APPROVED" || rv.state == "CHANGES_REQUESTED" {
			latest[rv.user] = rv.state
		}
	}
	d := ""
	for _, st := range latest {
		if st == "CHANGES_REQUESTED" {
			return st
		}
		d = "APPROVED"
	}
	return d
}

// setDraft marks the PR as a draft or ready for review.
func (e *Emulator) setDraft(r *repo, iss *issue, act actor, draft bool) *Error {
	if iss.state != "open" {
		return validationFailed(map[string]any{"resource": "PullRequest", "code": "custom", "message": "Pull request is closed"})
	}
	if iss.pr.draft == draft {
		return nil
	}
	iss.pr.draft = draft
	e.touch(iss)
	action := "ready_for_review"
	if draft {
		action = "converted_to_draft"
	}
	e.issueEvent(r, iss, action, act, nil)
	return nil
}

// setBase changes the branch the PR merges into.
func (e *Emulator) setBase(r *repo, iss *issue, act actor, base string) *Error {
	p := iss.pr
	if base == "" || base == p.baseRef {
		return nil
	}
	if p.merged || iss.state != "open" {
		return validationFailed(map[string]any{"resource": "PullRequest", "code": "custom", "message": "Cannot change the base branch of a closed pull request."})
	}
	if e.branchSHA(r.gitDir, base) == "" {
		return validationFailed(map[string]any{"resource": "PullRequest", "field": "base", "code": "invalid", "message": "Proposed base branch '" + base + "' was not found"})
	}
	old := p.baseRef
	p.baseRef = base
	e.touch(iss)
	e.issueEvent(r, iss, "edited", act, obj{"changes": obj{"base": obj{"ref": obj{"from": old}, "sha": obj{"from": e.branchSHA(r.gitDir, old)}}}})
	return nil
}

// openPR opens a pull request from head (a branch, or "owner:branch") into base.
func (e *Emulator) openPR(r *repo, act actor, title, body, head, base string, draft bool) (*issue, *Error) {
	if o, b, ok := strings.Cut(head, ":"); ok {
		if !strings.EqualFold(o, r.owner.login) {
			return nil, validationFailed(map[string]any{"resource": "PullRequest", "field": "head", "code": "invalid"})
		}
		head = b
	}
	if base == "" {
		return nil, validationFailed(map[string]any{"resource": "PullRequest", "field": "base", "code": "missing_field"})
	}
	if strings.TrimSpace(title) == "" {
		return nil, validationFailed(map[string]any{"resource": "PullRequest", "field": "title", "code": "missing_field"})
	}
	headSHA := e.branchSHA(r.gitDir, head)
	if head == "" || headSHA == "" {
		return nil, validationFailed(map[string]any{"resource": "PullRequest", "field": "head", "code": "invalid"})
	}
	baseSHA := e.branchSHA(r.gitDir, base)
	if baseSHA == "" {
		return nil, validationFailed(map[string]any{"resource": "PullRequest", "field": "base", "code": "invalid"})
	}
	for _, x := range r.issues {
		if x.pr != nil && x.state == "open" && x.pr.headRef == head && x.pr.baseRef == base {
			return nil, validationFailed(map[string]any{"resource": "PullRequest", "code": "custom",
				"message": fmt.Sprintf("A pull request already exists for %s:%s.", r.owner.login, head)})
		}
	}
	n, err := e.runGit(r.gitDir, nil, nil, "rev-list", "--count", baseSHA+".."+headSHA)
	if err != nil {
		return nil, &Error{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	if c, _ := strconv.Atoi(n); c == 0 {
		return nil, validationFailed(map[string]any{"resource": "PullRequest", "code": "custom",
			"message": fmt.Sprintf("No commits between %s and %s", base, head)})
	}
	now := e.clock.Now()
	iss := &issue{
		id: e.newID(), number: len(r.issues) + 1, title: title, body: body, user: act.user, state: "open",
		createdAt: now, updatedAt: now,
		pr: &pull{id: e.newID(), headRef: head, headSHA: headSHA, baseRef: base, draft: draft},
	}
	r.issues = append(r.issues, iss)
	e.issueEvent(r, iss, "opened", act, nil)
	e.queueRequiredChecks(r, headSHA, head, "pull_request")
	return iss, nil
}

// prMergeBase is the commit a PR's diff starts from.
func (e *Emulator) prMergeBase(r *repo, p *pull) string {
	base := p.baseAtMerge
	if base == "" {
		base = e.branchSHA(r.gitDir, p.baseRef)
	}
	if base == "" {
		return ""
	}
	return e.mergeBase(r.gitDir, base, p.headSHA)
}

func (e *Emulator) prFiles(r *repo, p *pull) ([]fileChange, error) {
	mb := e.prMergeBase(r, p)
	if mb == "" {
		return nil, nil
	}
	return e.diffFiles(r.gitDir, mb, p.headSHA)
}

// mergePR merges a PR as GitHub's merge button does. r.gitMu and e.mu must
// both be held.
func (e *Emulator) mergePR(r *repo, iss *issue, act actor, sha, method, title, message string) (string, *Error) {
	p := iss.pr
	notMergeable := &Error{Status: http.StatusMethodNotAllowed, Message: "Pull Request is not mergeable"}
	if p.merged || iss.state != "open" {
		return "", notMergeable
	}
	if sha != "" && sha != p.headSHA {
		return "", &Error{Status: http.StatusConflict, Message: "Head branch was modified. Review and try the merge again."}
	}
	if method == "" {
		method = "merge"
	}
	if method != "merge" && method != "squash" && method != "rebase" {
		return "", validationFailed(map[string]any{"resource": "PullRequest", "field": "merge_method", "code": "invalid"})
	}
	if p.draft {
		return "", &Error{Status: http.StatusMethodNotAllowed, Message: "Pull Request is still a draft"}
	}
	if st, name := e.mergeChecks(r, p.headSHA); st != ChecksSuccess {
		verb := "expected"
		if st == ChecksFailure {
			verb = "failing"
		}
		return "", &Error{Status: http.StatusMethodNotAllowed, Message: fmt.Sprintf("Required status check %q is %s.", name, verb)}
	}
	base := e.branchSHA(r.gitDir, p.baseRef)
	if base == "" {
		return "", notMergeable
	}
	mb := e.mergeBase(r.gitDir, base, p.headSHA)
	if mb == "" {
		return "", notMergeable
	}
	internal := func(err error) *Error { return &Error{Status: http.StatusInternalServerError, Message: err.Error()} }
	merger := e.userIdentity(act.user)
	committer := e.githubIdentity()
	var newSHA string
	switch method {
	case "merge", "squash":
		tree, ok, err := e.mergeTrees(r.gitDir, "", base, p.headSHA)
		if err != nil {
			return "", internal(err)
		}
		if !ok {
			return "", notMergeable
		}
		if method == "merge" {
			if title == "" {
				title = fmt.Sprintf("Merge pull request #%d from %s/%s", iss.number, r.owner.login, p.headRef)
			}
			if message == "" {
				message = iss.title
			}
			newSHA, err = e.commitTree(r.gitDir, tree, []string{base, p.headSHA}, title+"\n\n"+message+"\n", merger, committer)
		} else {
			if title == "" {
				title = fmt.Sprintf("%s (#%d)", iss.title, iss.number)
			}
			if message == "" {
				subjects, err := e.runGit(r.gitDir, nil, nil, "log", "--reverse", "--format=* %s", mb+".."+p.headSHA)
				if err != nil {
					return "", internal(err)
				}
				message = subjects
			}
			newSHA, err = e.commitTree(r.gitDir, tree, []string{base}, title+"\n\n"+message+"\n", e.userIdentity(iss.user), committer)
		}
		if err != nil {
			return "", internal(err)
		}
	case "rebase":
		list, err := e.runGit(r.gitDir, nil, nil, "rev-list", "--reverse", "--topo-order", "--no-merges", mb+".."+p.headSHA)
		if err != nil {
			return "", internal(err)
		}
		cur := base
		for _, c := range strings.Fields(list) {
			ci, err := e.commitInfo(r.gitDir, c)
			if err != nil {
				return "", internal(err)
			}
			parent := ""
			if len(ci.parents) > 0 {
				parent = ci.parents[0]
			}
			tree, ok, err := e.mergeTrees(r.gitDir, parent, cur, c)
			if err != nil {
				return "", internal(err)
			}
			if !ok {
				return "", notMergeable
			}
			if cur, err = e.commitTree(r.gitDir, tree, []string{cur}, ci.message, ci.author, committer); err != nil {
				return "", internal(err)
			}
		}
		newSHA = cur
	}
	if err := e.landPR(r, iss, act, base, newSHA); err != nil {
		return "", err
	}
	return newSHA, nil
}

// landPR moves the PR's base branch from base to newSHA and marks the PR
// merged, emitting what a merge emits. r.gitMu and e.mu must both be held.
func (e *Emulator) landPR(r *repo, iss *issue, act actor, base, newSHA string) *Error {
	p := iss.pr
	before := e.refs(r.gitDir)
	if err := e.updateRef(r.gitDir, p.baseRef, newSHA, base); err != nil {
		return &Error{Status: http.StatusConflict, Message: "Base branch was modified. Review and try the merge again."}
	}
	now := e.clock.Now()
	p.merged, p.mergedAt, p.mergeSHA, p.mergedBy, p.baseAtMerge = true, &now, newSHA, act.user, base
	iss.state, iss.closedAt, iss.closedBy = "closed", &now, act.user
	e.touch(iss)
	e.refsChanged(r, act, before, e.refs(r.gitDir))
	e.issueEvent(r, iss, "closed", act, nil)
	if p.baseRef == r.defaultBranch {
		for _, m := range closingRef.FindAllStringSubmatch(iss.body, -1) {
			n, _ := strconv.Atoi(m[1])
			if ref := r.issue(n); ref != nil && ref.pr == nil {
				closed := "closed"
				e.editIssue(r, ref, act, issueEdit{state: &closed})
			}
		}
	}
	return nil
}

// closingRef matches the keywords by which a PR merged into the default
// branch closes an issue, such as "Fixes #12" or "closes: #3".
var closingRef = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?):?\s+#(\d+)\b`)

// ---- Go API: acting as a human ----

func (h *Human) withRepo(name string, fn func(r *repo, act actor) error) error {
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	r := h.e.repoByName(name)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", name)
	}
	return fn(r, actor{user: h.u})
}

func (h *Human) withIssue(name string, n int, fn func(r *repo, iss *issue, act actor) error) error {
	return h.withRepo(name, func(r *repo, act actor) error {
		iss := r.issue(n)
		if iss == nil {
			return fmt.Errorf("ghemu: %s has no issue or PR #%d", name, n)
		}
		return fn(r, iss, act)
	})
}

func asError(e *Error) error {
	if e == nil {
		return nil
	}
	return e
}

// OpenIssue opens an issue with the given labels and returns its number.
func (h *Human) OpenIssue(name, title, body string, labels ...string) (int, error) {
	var n int
	err := h.withRepo(name, func(r *repo, act actor) error {
		iss, err := h.e.openIssue(r, act, title, body, labels)
		if err != nil {
			return err
		}
		n = iss.number
		return nil
	})
	return n, err
}

// AddLabels labels an issue or PR. A label already there emits nothing.
func (h *Human) AddLabels(name string, n int, labels ...string) error {
	return h.withIssue(name, n, func(r *repo, iss *issue, act actor) error {
		h.e.addLabels(r, iss, act, labels)
		return nil
	})
}

// RemoveLabel removes a label from an issue or PR.
func (h *Human) RemoveLabel(name string, n int, label string) error {
	return h.withIssue(name, n, func(r *repo, iss *issue, act actor) error {
		return asError(h.e.removeLabel(r, iss, act, label))
	})
}

// Comment comments on an issue or PR and returns the comment's id.
func (h *Human) Comment(name string, n int, body string) (int64, error) {
	var id int64
	err := h.withIssue(name, n, func(r *repo, iss *issue, act actor) error {
		c, err := h.e.addComment(r, iss, act, body)
		if err != nil {
			return err
		}
		id = c.id
		return nil
	})
	return id, err
}

// Close closes an issue or PR.
func (h *Human) Close(name string, n int) error {
	closed := "closed"
	return h.withIssue(name, n, func(r *repo, iss *issue, act actor) error {
		return asError(h.e.editIssue(r, iss, act, issueEdit{state: &closed}))
	})
}

// Reopen reopens an issue or PR.
func (h *Human) Reopen(name string, n int) error {
	open := "open"
	return h.withIssue(name, n, func(r *repo, iss *issue, act actor) error {
		return asError(h.e.editIssue(r, iss, act, issueEdit{state: &open}))
	})
}

// PROptions describe a pull request.
type PROptions struct {
	Title, Body string
	Head        string // branch
	Base        string // default: the default branch
	Draft       bool
}

// OpenPR opens a pull request and returns its number.
func (h *Human) OpenPR(name string, opts PROptions) (int, error) {
	var n int
	err := h.withRepo(name, func(r *repo, act actor) error {
		if opts.Base == "" {
			opts.Base = r.defaultBranch
		}
		iss, err := h.e.openPR(r, act, opts.Title, opts.Body, opts.Head, opts.Base, opts.Draft)
		if err != nil {
			return err
		}
		n = iss.number
		return nil
	})
	return n, err
}

// Merge merges a PR with merge_method method ("merge", "squash" or
// "rebase") and returns the merge commit.
func (h *Human) Merge(name string, n int, method string) (string, error) {
	rp, err := h.e.lookupRepo(name)
	if err != nil {
		return "", err
	}
	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	var sha string
	err = h.withIssue(name, n, func(r *repo, iss *issue, act actor) error {
		if iss.pr == nil {
			return fmt.Errorf("ghemu: %s #%d is not a PR", name, n)
		}
		s, err := h.e.mergePR(r, iss, act, "", method, "", "")
		sha = s
		return asError(err)
	})
	return sha, err
}

// RequestReview asks each login to review a PR (pull_request.review_requested).
func (h *Human) RequestReview(name string, n int, logins ...string) error {
	return h.withPR(name, n, func(r *repo, iss *issue, act actor) error {
		for _, l := range logins {
			if err := h.e.requestReview(r, iss, act, h.e.ensureUser(l, "User")); err != nil {
				return err
			}
		}
		return nil
	})
}

// RemoveReviewRequest withdraws a review request (pull_request.review_request_removed).
func (h *Human) RemoveReviewRequest(name string, n int, login string) error {
	return h.withPR(name, n, func(r *repo, iss *issue, act actor) error {
		h.e.unrequestReview(r, iss, act, h.e.ensureUser(login, "User"))
		return nil
	})
}

// SetDraft converts a PR to a draft (pull_request.converted_to_draft) or
// marks it ready for review (pull_request.ready_for_review).
func (h *Human) SetDraft(name string, n int, draft bool) error {
	return h.withPR(name, n, func(r *repo, iss *issue, act actor) error {
		return asError(h.e.setDraft(r, iss, act, draft))
	})
}

// PREdit changes a PR; nil or "" leaves a field as it is.
type PREdit struct {
	Title, Body *string
	Base        string
}

// EditPR changes a PR's title, body or base, emitting pull_request.edited
// with what changed.
func (h *Human) EditPR(name string, n int, ed PREdit) error {
	return h.withPR(name, n, func(r *repo, iss *issue, act actor) error {
		if err := h.e.setBase(r, iss, act, ed.Base); err != nil {
			return err
		}
		return asError(h.e.editIssue(r, iss, act, issueEdit{title: ed.Title, body: ed.Body}))
	})
}

// Review submits a review of a PR's head: event is APPROVE,
// REQUEST_CHANGES or COMMENT (pull_request_review.submitted). It returns
// the review's id.
func (h *Human) Review(name string, n int, event, body string) (int64, error) {
	var id int64
	err := h.withPR(name, n, func(r *repo, iss *issue, act actor) error {
		rv, err := h.e.submitReview(r, iss, act, event, body)
		if err != nil {
			return err
		}
		id = rv.id
		return nil
	})
	return id, err
}

func (h *Human) withPR(name string, n int, fn func(r *repo, iss *issue, act actor) error) error {
	return h.withIssue(name, n, func(r *repo, iss *issue, act actor) error {
		if iss.pr == nil {
			return fmt.Errorf("ghemu: %s #%d is not a PR", name, n)
		}
		return fn(r, iss, act)
	})
}

// Commit commits files to a branch as this human; see Emulator.Commit.
func (h *Human) Commit(name string, opts CommitOptions) (string, error) {
	return h.e.Commit(name, h.u.login, opts)
}

// ---- Go API: reading state ----

// Issue is an issue or PR as the emulator holds it.
type Issue struct {
	Number   int
	Title    string
	Body     string
	State    string
	Author   string
	Labels   []string
	Comments []Comment
	// PR is set when the issue is a pull request.
	PR *PR
}

// Comment is a comment on an issue or PR.
type Comment struct {
	ID     int64
	Author string
	Body   string
}

// PR is the pull-request part of an Issue.
type PR struct {
	HeadRef, HeadSHA, BaseRef string
	Merged                    bool
	MergeSHA                  string
}

// Issue returns issue or PR number n of repo.
func (e *Emulator) Issue(repo string, n int) (Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return Issue{}, fmt.Errorf("ghemu: no repo %q", repo)
	}
	iss := r.issue(n)
	if iss == nil {
		return Issue{}, fmt.Errorf("ghemu: %s has no issue or PR #%d", repo, n)
	}
	out := Issue{Number: iss.number, Title: iss.title, Body: iss.body, State: iss.state, Author: iss.user.login}
	for _, l := range iss.labels {
		out.Labels = append(out.Labels, l.name)
	}
	for _, c := range iss.comments {
		out.Comments = append(out.Comments, Comment{ID: c.id, Author: c.user.login, Body: c.body})
	}
	if p := iss.pr; p != nil {
		out.PR = &PR{HeadRef: p.headRef, HeadSHA: p.headSHA, BaseRef: p.baseRef, Merged: p.merged, MergeSHA: p.mergeSHA}
	}
	return out, nil
}
