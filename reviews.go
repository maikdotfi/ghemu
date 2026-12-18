package ghemu

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Line review comments on pull requests, reviews that carry them, and
// reactions. As on GitHub, every comment belongs to a review: a comment made
// outside one (a single comment, or a reply) gets a review of its own.

type reaction struct {
	id        int64
	user      *user
	content   string // as REST names it: +1, -1, laugh, ...
	createdAt time.Time
}

// reactionContents are REST's names, in GitHub's order, and GraphQL's.
var reactionContents = []string{"+1", "-1", "laugh", "hooray", "confused", "heart", "rocket", "eyes"}
var reactionEnums = []string{"THUMBS_UP", "THUMBS_DOWN", "LAUGH", "HOORAY", "CONFUSED", "HEART", "ROCKET", "EYES"}

// reviewComment is a comment on the diff of a PR. A thread is its first
// comment and the replies to it; replies copy where the first one is.
type reviewComment struct {
	id        int64
	review    *review
	replyTo   *reviewComment // the thread's first comment; nil for that one
	user      *user
	body      string
	path      string
	commitSHA string // the commit it was made on
	subject   string // line or file
	// line and side are where it is on commitSHA's diff: RIGHT is the new
	// file, LEFT the old one. startLine is 0 unless it spans lines.
	line, startLine int
	side, startSide string
	position        int // in the file's patch: the first hunk header is 0
	diffHunk        string
	createdAt       time.Time
	updatedAt       time.Time
	reactions       []*reaction
	resolvedBy      *user // on a thread's first comment
}

func (rc *reviewComment) root() *reviewComment {
	if rc.replyTo != nil {
		return rc.replyTo
	}
	return rc
}

// visibleTo is false for a comment of someone else's pending review.
func (rc *reviewComment) visibleTo(u *user) bool { return rc.review.visibleTo(u) }

func (rv *review) visibleTo(u *user) bool { return rv.state != "PENDING" || rv.user == u }

// thread is a thread of review comments as u sees them.
type thread struct {
	root     *reviewComment
	comments []*reviewComment
}

func prThreads(p *pull, u *user) []*thread {
	var out []*thread
	byRoot := map[*reviewComment]*thread{}
	for _, rc := range p.comments {
		if !rc.visibleTo(u) {
			continue
		}
		t := byRoot[rc.root()]
		if t == nil {
			t = &thread{root: rc.root()}
			byRoot[rc.root()] = t
			out = append(out, t)
		}
		t.comments = append(t.comments, rc)
	}
	return out
}

// findReviewComment finds a review comment of r by id.
func (r *repo) findReviewComment(id int64) (*issue, *reviewComment) {
	for _, iss := range r.issues {
		if iss.pr == nil {
			continue
		}
		for _, rc := range iss.pr.comments {
			if rc.id == id {
				return iss, rc
			}
		}
	}
	return nil, nil
}

func (p *pull) review(id int64) *review {
	for _, rv := range p.reviews {
		if rv.id == id {
			return rv
		}
	}
	return nil
}

func (p *pull) pendingReview(u *user) *review {
	for _, rv := range p.reviews {
		if rv.state == "PENDING" && rv.user == u {
			return rv
		}
	}
	return nil
}

// ---- where a comment is on the diff ----

// patchLine is one line of a file's patch, with its old and new line
// numbers (0 where it has none) and the index of its hunk's header.
type patchLine struct {
	text     string
	old, new int
	hunk     int
}

func parsePatch(patch string) []patchLine {
	if patch == "" {
		return nil
	}
	var out []patchLine
	o, n, h := 0, 0, 0
	for i, l := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		pl := patchLine{text: l}
		switch {
		case strings.HasPrefix(l, "@@"):
			if m := hunkHeader.FindStringSubmatch(l); m != nil {
				o, _ = strconv.Atoi(m[1])
				n, _ = strconv.Atoi(m[2])
			}
			h = i
		case strings.HasPrefix(l, "+"):
			pl.new, n = n, n+1
		case strings.HasPrefix(l, "-"):
			pl.old, o = o, o+1
		case strings.HasPrefix(l, `\`):
		default:
			pl.old, pl.new = o, n
			o, n = o+1, n+1
		}
		pl.hunk = h
		out = append(out, pl)
	}
	return out
}

// findLine is the position of line on side, or -1 if the patch doesn't
// show it.
func findLine(lines []patchLine, side string, line int) int {
	if line <= 0 {
		return -1
	}
	for i, pl := range lines {
		if strings.HasPrefix(pl.text, "@@") {
			continue
		}
		if (side == "LEFT" && pl.old == line) || (side != "LEFT" && pl.new == line) {
			return i
		}
	}
	return -1
}

// hunkUpTo is GitHub's diff_hunk: the hunk from its header to position i.
func hunkUpTo(lines []patchLine, i int) string {
	var b []string
	for _, pl := range lines[lines[i].hunk : i+1] {
		b = append(b, pl.text)
	}
	return strings.Join(b, "\n")
}

// diffBase is the commit a PR's diff at sha starts from.
func (e *Emulator) diffBase(r *repo, p *pull, sha string) string {
	base := p.baseAtMerge
	if base == "" {
		base = e.branchSHA(r.gitDir, p.baseRef)
	}
	return e.mergeBase(r.gitDir, base, sha)
}

// filePatch is path's patch in the PR's diff at sha, as pulls/{n}/files
// gives it.
func (e *Emulator) filePatch(r *repo, p *pull, sha, path string) string {
	mb := e.diffBase(r, p, sha)
	if mb == "" {
		return ""
	}
	out, err := e.runGit(r.gitDir, nil, nil, "diff", mb, sha, "--", path)
	if j := strings.Index(out, "\n@@"); err == nil && j >= 0 {
		return out[j+1:]
	}
	return ""
}

// anchor is where a comment is on the PR's current head: GitHub moves a
// thread to each new head while its file is unchanged there, and marks it
// outdated once the file changes.
type anchor struct {
	commit          string
	position        int
	line, startLine int
	outdated        bool
}

func (e *Emulator) anchorOf(r *repo, p *pull, rc *reviewComment) anchor {
	a := anchor{commit: rc.commitSHA, position: rc.position, line: rc.line, startLine: rc.startLine}
	if rc.commitSHA == p.headSHA || rc.subject == "file" {
		return a
	}
	if d, err := e.runGit(r.gitDir, nil, nil, "diff", "--name-only", rc.commitSHA, p.headSHA, "--", rc.path); err == nil && d == "" {
		lines := parsePatch(e.filePatch(r, p, p.headSHA, rc.path))
		if i := findLine(lines, rc.side, rc.line); i >= 0 {
			a.commit, a.position = p.headSHA, i
			return a
		}
	}
	return anchor{commit: rc.commitSHA, outdated: true}
}

// ---- operations; e.mu must be held ----

// draftComment is a review comment to make.
type draftComment struct {
	body, path, subject string
	line, startLine     int
	side, startSide     string
	position            int
}

func reviewCommentInvalid(field, message string) *Error {
	return validationFailed(map[string]any{"resource": "PullRequestReviewComment", "code": "custom", "field": field, "message": message})
}

// prCommit resolves sha as a commit of the PR; "" is its head.
func (e *Emulator) prCommit(r *repo, p *pull, sha string) (string, *Error) {
	if sha == "" || sha == p.headSHA {
		return p.headSHA, nil
	}
	full := e.resolve(r.gitDir, sha)
	for _, c := range e.prCommits(r, p) {
		if c == full {
			return c, nil
		}
	}
	return "", validationFailed(map[string]any{"resource": "PullRequestReviewComment", "code": "invalid", "field": "commit_id"})
}

// newReviewComment places d on commit sha's diff: by line and side, or by
// position in the file's patch, as GitHub does.
func (e *Emulator) newReviewComment(r *repo, iss *issue, u *user, sha string, d draftComment) (*reviewComment, *Error) {
	if strings.TrimSpace(d.body) == "" {
		return nil, validationFailed(map[string]any{"resource": "PullRequestReviewComment", "code": "missing_field", "field": "body"})
	}
	if d.path == "" {
		return nil, validationFailed(map[string]any{"resource": "PullRequestReviewComment", "code": "missing_field", "field": "path"})
	}
	lines := parsePatch(e.filePatch(r, iss.pr, sha, d.path))
	if lines == nil {
		return nil, reviewCommentInvalid("pull_request_review_thread.path", "could not be resolved")
	}
	now := e.clock.Now()
	rc := &reviewComment{id: e.newID(), user: u, body: d.body, path: d.path, commitSHA: sha, subject: "line",
		side: "RIGHT", createdAt: now, updatedAt: now}
	if d.subject == "file" {
		rc.subject, rc.side = "file", ""
		return rc, nil
	}
	if d.side != "" {
		rc.side = d.side
	}
	i := -1
	switch {
	case d.line > 0:
		i = findLine(lines, rc.side, d.line)
	case d.position > 0 && d.position < len(lines) && !strings.HasPrefix(lines[d.position].text, "@@"):
		i = d.position
		if lines[i].new == 0 {
			rc.side = "LEFT"
		}
	default:
		return nil, validationFailed(map[string]any{"resource": "PullRequestReviewComment", "code": "missing_field", "field": "line"})
	}
	if i < 0 {
		return nil, reviewCommentInvalid("pull_request_review_thread.line", "could not be resolved")
	}
	rc.position, rc.line, rc.diffHunk = i, lines[i].new, hunkUpTo(lines, i)
	if rc.side == "LEFT" {
		rc.line = lines[i].old
	}
	if d.startLine > 0 {
		rc.startSide = rc.side
		if d.startSide != "" {
			rc.startSide = d.startSide
		}
		if j := findLine(lines, rc.startSide, d.startLine); j < 0 || j >= i {
			return nil, reviewCommentInvalid("pull_request_review_thread.start_line", "must precede the end line")
		}
		rc.startLine = d.startLine
	}
	return rc, nil
}

// addReview adds a review of iss with comments drafts on commit sha:
// event APPROVE, REQUEST_CHANGES or COMMENT, or "" to leave it pending, as
// GitHub's API names them.
func (e *Emulator) addReview(r *repo, iss *issue, act actor, event, body, sha string, drafts []draftComment) (*review, *Error) {
	state := "PENDING"
	if event != "" {
		state = map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[event]
	}
	unprocessable := func(msg string) *Error {
		return &Error{Status: http.StatusUnprocessableEntity, Message: "Unprocessable Entity", Errors: []map[string]any{{"message": msg}}}
	}
	switch {
	case state == "":
		return nil, validationFailed(map[string]any{"resource": "PullRequestReview", "field": "event", "code": "invalid"})
	case iss.state != "open":
		return nil, unprocessable("Can not add a review to a closed pull request.")
	case state == "PENDING" && iss.pr.pendingReview(act.user) != nil:
		return nil, unprocessable("User can only have one pending review per pull request")
	}
	if err := checkVerdict(iss, act.user, state, body, len(drafts) > 0); err != nil {
		return nil, err
	}
	sha, err := e.prCommit(r, iss.pr, sha)
	if err != nil {
		return nil, err
	}
	rv := &review{id: e.newID(), user: act.user, state: state, body: body, commitSHA: sha}
	var cms []*reviewComment
	for _, d := range drafts {
		rc, err := e.newReviewComment(r, iss, act.user, sha, d)
		if err != nil {
			return nil, err
		}
		rc.review = rv
		cms = append(cms, rc)
	}
	iss.pr.reviews = append(iss.pr.reviews, rv)
	iss.pr.comments = append(iss.pr.comments, cms...)
	if state != "PENDING" {
		e.publishReview(r, iss, act, rv)
	}
	return rv, nil
}

// checkVerdict refuses what GitHub refuses: approving or requesting changes
// on your own PR, and a review that says nothing.
func checkVerdict(iss *issue, u *user, state, body string, comments bool) *Error {
	unprocessable := func(msg string) *Error {
		return &Error{Status: http.StatusUnprocessableEntity, Message: "Unprocessable Entity", Errors: []map[string]any{{"message": msg}}}
	}
	switch {
	case u == iss.user && (state == "APPROVED" || state == "CHANGES_REQUESTED"):
		verb := map[string]string{"APPROVED": "approve", "CHANGES_REQUESTED": "request changes on"}[state]
		return unprocessable("Can not " + verb + " your own pull request")
	case (state == "CHANGES_REQUESTED" || state == "COMMENTED") && strings.TrimSpace(body) == "" && !comments:
		return unprocessable("Body can't be blank")
	}
	return nil
}

// submitPending submits u's pending review rv with event.
func (e *Emulator) submitPending(r *repo, iss *issue, act actor, rv *review, event, body string) *Error {
	state := map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[event]
	if state == "" {
		return validationFailed(map[string]any{"resource": "PullRequestReview", "field": "event", "code": "invalid"})
	}
	if rv.state != "PENDING" {
		return &Error{Status: http.StatusUnprocessableEntity, Message: "Unprocessable Entity", Errors: []map[string]any{{"message": "Can not submit a review that is not pending"}}}
	}
	if body != "" {
		rv.body = body
	}
	hasComments := false
	for _, rc := range iss.pr.comments {
		hasComments = hasComments || rc.review == rv
	}
	if err := checkVerdict(iss, act.user, state, rv.body, hasComments); err != nil {
		return err
	}
	rv.state = state
	e.publishReview(r, iss, act, rv)
	return nil
}

// publishReview submits rv: its reviewer is no longer requested, and its
// comments and the review are announced.
func (e *Emulator) publishReview(r *repo, iss *issue, act actor, rv *review) {
	rv.submittedAt = e.clock.Now()
	for i, x := range iss.pr.requested {
		if x == rv.user {
			iss.pr.requested = append(iss.pr.requested[:i:i], iss.pr.requested[i+1:]...)
			break
		}
	}
	e.touch(iss)
	for _, rc := range iss.pr.comments {
		if rc.review == rv {
			e.reviewCommentEvent(r, iss, rc, "created", act, nil)
		}
	}
	e.emit(r, "pull_request_review", "submitted", act, obj{"review": e.reviewJSON(r, iss, rv), "pull_request": e.pullJSON(r, iss, false)})
}

func (e *Emulator) reviewCommentEvent(r *repo, iss *issue, rc *reviewComment, action string, act actor, extra obj) {
	p := obj{"comment": e.reviewCommentJSON(r, iss, rc), "pull_request": e.pullJSON(r, iss, false)}
	for k, v := range extra {
		p[k] = v
	}
	e.emit(r, "pull_request_review_comment", action, act, p)
}

// commentOnDiff makes a single comment, or with to a reply to to's thread,
// each in a review of its own as GitHub does.
func (e *Emulator) commentOnDiff(r *repo, iss *issue, act actor, sha string, d draftComment, to *reviewComment) (*reviewComment, *Error) {
	var rc *reviewComment
	if to != nil {
		if strings.TrimSpace(d.body) == "" {
			return nil, validationFailed(map[string]any{"resource": "PullRequestReviewComment", "code": "missing_field", "field": "body"})
		}
		root, now := to.root(), e.clock.Now()
		cp := *root
		rc = &cp
		rc.id, rc.replyTo, rc.user, rc.body, rc.createdAt, rc.updatedAt = e.newID(), root, act.user, d.body, now, now
		rc.reactions, rc.resolvedBy = nil, nil
	} else {
		sha, err := e.prCommit(r, iss.pr, sha)
		if err != nil {
			return nil, err
		}
		if rc, err = e.newReviewComment(r, iss, act.user, sha, d); err != nil {
			return nil, err
		}
	}
	rv := &review{id: e.newID(), user: act.user, state: "COMMENTED", commitSHA: rc.commitSHA}
	rc.review = rv
	iss.pr.reviews = append(iss.pr.reviews, rv)
	iss.pr.comments = append(iss.pr.comments, rc)
	e.publishReview(r, iss, act, rv)
	return rc, nil
}

func (e *Emulator) editReviewComment(r *repo, iss *issue, rc *reviewComment, act actor, body string) *Error {
	if strings.TrimSpace(body) == "" {
		return validationFailed(map[string]any{"resource": "PullRequestReviewComment", "code": "missing_field", "field": "body"})
	}
	if body == rc.body {
		return nil
	}
	old := rc.body
	rc.body, rc.updatedAt = body, e.clock.Now()
	if rc.review.state != "PENDING" {
		e.reviewCommentEvent(r, iss, rc, "edited", act, obj{"changes": obj{"body": obj{"from": old}}})
	}
	return nil
}

func (e *Emulator) deleteReviewComment(r *repo, iss *issue, rc *reviewComment, act actor) {
	for i, x := range iss.pr.comments {
		if x == rc {
			iss.pr.comments = append(iss.pr.comments[:i:i], iss.pr.comments[i+1:]...)
			break
		}
	}
	if rc.review.state != "PENDING" {
		e.reviewCommentEvent(r, iss, rc, "deleted", act, nil)
	}
}

// react adds u's reaction to list, or finds the one u already gave.
func (e *Emulator) react(list *[]*reaction, u *user, content string) (*reaction, bool, *Error) {
	valid := false
	for _, c := range reactionContents {
		valid = valid || c == content
	}
	if !valid {
		return nil, false, validationFailed(map[string]any{"resource": "Reaction", "code": "invalid", "field": "content"})
	}
	for _, rx := range *list {
		if rx.user == u && rx.content == content {
			return rx, false, nil
		}
	}
	rx := &reaction{id: e.newID(), user: u, content: content, createdAt: e.clock.Now()}
	*list = append(*list, rx)
	return rx, true, nil
}

func unreact(list *[]*reaction, keep func(*reaction) bool) bool {
	for i, rx := range *list {
		if !keep(rx) {
			*list = append((*list)[:i:i], (*list)[i+1:]...)
			return true
		}
	}
	return false
}

// ---- JSON ----

func reactionsJSON(u string, rs []*reaction) obj {
	o := obj{"url": u + "/reactions", "total_count": len(rs)}
	for _, c := range reactionContents {
		o[c] = 0
	}
	for _, rx := range rs {
		o[rx.content] = o[rx.content].(int) + 1
	}
	return o
}

func (e *Emulator) reactionJSON(rx *reaction) obj {
	return obj{"id": rx.id, "node_id": nodeID("REA", rx.id), "user": e.userJSON(rx.user), "content": rx.content, "created_at": ts(rx.createdAt)}
}

func (e *Emulator) reviewCommentJSON(r *repo, iss *issue, rc *reviewComment) obj {
	ra := e.api() + "/repos/" + r.fullName()
	cu := fmt.Sprintf("%s/pulls/comments/%d", ra, rc.id)
	hu := fmt.Sprintf("%s/%s/pull/%d#discussion_r%d", e.html(), r.fullName(), iss.number, rc.id)
	pu := fmt.Sprintf("%s/pulls/%d", ra, iss.number)
	a := e.anchorOf(r, iss.pr, rc)
	num := func(n int) any {
		if n == 0 {
			return nil
		}
		return n
	}
	var side, startSide, position, line, startLine any = nilIfEmpty(rc.side), nilIfEmpty(rc.startSide), nil, nil, nil
	if !a.outdated && rc.subject == "line" {
		position, line, startLine = a.position, num(a.line), num(a.startLine)
	}
	var origPosition any
	if rc.subject == "line" {
		origPosition = rc.position
	}
	if rc.startLine == 0 {
		startSide = nil
	}
	o := obj{
		"url": cu, "pull_request_review_id": rc.review.id, "id": rc.id, "node_id": nodeID("PRRC", rc.id),
		"diff_hunk": rc.diffHunk, "path": rc.path, "position": position, "original_position": origPosition,
		"commit_id": a.commit, "original_commit_id": rc.commitSHA, "user": e.userJSON(rc.user), "body": rc.body,
		"created_at": ts(rc.createdAt), "updated_at": ts(rc.updatedAt), "html_url": hu, "pull_request_url": pu,
		"author_association": authorAssociation(r, rc.user),
		"_links":             obj{"self": obj{"href": cu}, "html": obj{"href": hu}, "pull_request": obj{"href": pu}},
		"start_line":         startLine, "original_start_line": num(rc.startLine), "start_side": startSide,
		"line": line, "original_line": num(rc.line), "side": side, "subject_type": rc.subject,
		"reactions": reactionsJSON(cu, rc.reactions), "performed_via_github_app": nil,
	}
	if rc.replyTo != nil {
		o["in_reply_to_id"] = rc.replyTo.id
	}
	return o
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
