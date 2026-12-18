package ghemu

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// REST for review comments, reviews, reactions, single issue comments
// and a PR's commits.

// moreRoutes registers review comments, reviews, reactions, commits,
// compare and search.
func (e *Emulator) moreRoutes(mux *http.ServeMux) {
	tok := routeOpts{auth: authToken}
	const rp = "/repos/{owner}/{repo}"

	// Single issue comments and reactions. /issues/comments/{id} shares
	// its shape with /issues/{number}/comments; see sub404.
	e.handle(mux, "GET "+rp+"/issues/{number}/{id}", tok, sub404("comments", "number", e.getIssueComment))
	e.handle(mux, "PATCH "+rp+"/issues/comments/{id}", tok, e.patchIssueComment)
	e.handle(mux, "GET "+rp+"/issues/{number}/reactions", tok, e.listReactions("issue", ""))
	e.handle(mux, "POST "+rp+"/issues/{number}/reactions", tok, e.postReaction("issue", ""))
	e.handle(mux, "DELETE "+rp+"/issues/{number}/reactions/{reaction}", tok, e.deleteReaction("issue", ""))
	e.handle(mux, "GET "+rp+"/issues/comments/{id}/reactions", tok, e.listReactions("comment", "id"))
	e.handle(mux, "POST "+rp+"/issues/comments/{id}/reactions", tok, e.postReaction("comment", "id"))
	e.handle(mux, "DELETE "+rp+"/issues/comments/{id}/reactions/{reaction}", tok, e.deleteReaction("comment", "id"))

	// Pull requests: commits, review comments, reviews.
	e.handle(mux, "GET "+rp+"/pulls/{number}/commits", tok, e.pullCommits)
	e.handle(mux, "GET "+rp+"/pulls/{number}/comments", tok, e.listReviewComments)
	e.handle(mux, "POST "+rp+"/pulls/{number}/comments", tok, e.createReviewComment)
	e.handle(mux, "POST "+rp+"/pulls/{number}/comments/{id}/replies", tok, e.replyReviewComment)
	e.handle(mux, "GET "+rp+"/pulls/{number}/{id}", tok, sub404("comments", "number", e.getReviewComment))
	e.handle(mux, "PATCH "+rp+"/pulls/comments/{id}", tok, e.patchReviewComment)
	e.handle(mux, "DELETE "+rp+"/pulls/{number}/{id}", tok, sub404("comments", "number", e.deleteReviewCommentREST))
	e.handle(mux, "GET "+rp+"/pulls/{number}/reviews", tok, e.listReviews)
	e.handle(mux, "POST "+rp+"/pulls/{number}/reviews", tok, e.createReviewREST)
	// /pulls/{number}/reviews/{id} and /pulls/comments/{id}/reactions.
	e.handle(mux, "GET "+rp+"/pulls/{number}/{sub}/{id}", tok, func(c *call) (int, any, *Error) {
		switch {
		case c.r.PathValue("sub") == "reviews":
			return e.getReview(c)
		case c.r.PathValue("number") == "comments" && c.r.PathValue("id") == "reactions":
			return e.listReactions("review_comment", "sub")(c)
		}
		return 0, nil, errNotFound
	})
	e.handle(mux, "GET "+rp+"/pulls/{number}/reviews/{id}/comments", tok, e.listReviewCommentsOf)
	e.handle(mux, "POST "+rp+"/pulls/{number}/reviews/{id}/events", tok, e.submitReviewREST)
	e.handle(mux, "POST "+rp+"/pulls/comments/{id}/reactions", tok, e.postReaction("review_comment", "id"))
	e.handle(mux, "DELETE "+rp+"/pulls/comments/{id}/reactions/{reaction}", tok, e.deleteReaction("review_comment", "id"))

	// Commits, compare, search.
	e.handle(mux, "GET "+rp+"/commits", tok, e.listCommits)
	e.handle(mux, "GET "+rp+"/commits/{ref}", tok, e.getCommit)
	e.handle(mux, "GET "+rp+"/commits/{ref}/pulls", tok, e.commitPulls)
	e.handle(mux, "GET "+rp+"/commits/{ref}/check-suites", tok, e.listCheckSuites)
	e.handle(mux, "GET "+rp+"/compare/{basehead...}", tok, e.compare)
	e.handle(mux, "GET /search/issues", tok, e.searchIssuesREST)
}

// sub404 serves the routes Go's mux cannot tell apart from a {number} one,
// such as /pulls/comments/{id} beside /pulls/{number}/files: the route is
// registered with {number} and the handler checks for the literal.
func sub404(lit, param string, h handlerFunc) handlerFunc {
	return func(c *call) (int, any, *Error) {
		if c.r.PathValue(param) != lit {
			return 0, nil, errNotFound
		}
		return h(c)
	}
}

// ---- review comments ----

type reviewCommentBody struct {
	Body        string `json:"body"`
	CommitID    string `json:"commit_id"`
	Path        string `json:"path"`
	Position    int    `json:"position"`
	Line        int    `json:"line"`
	Side        string `json:"side"`
	StartLine   int    `json:"start_line"`
	StartSide   string `json:"start_side"`
	InReplyTo   int64  `json:"in_reply_to"`
	SubjectType string `json:"subject_type"`
}

func (b reviewCommentBody) draft() draftComment {
	return draftComment{body: b.Body, path: b.Path, subject: b.SubjectType, line: b.Line, startLine: b.StartLine,
		side: strings.ToUpper(b.Side), startSide: strings.ToUpper(b.StartSide), position: b.Position}
}

// reviewCommentParam finds the review comment the URL names in param.
func (c *call) reviewCommentParam(param string) (*issue, *reviewComment, *Error) {
	id, err := c.intParam(param)
	if err != nil {
		return nil, nil, err
	}
	iss, rc := c.repo.findReviewComment(id)
	if rc == nil || !rc.visibleTo(c.tok.user) {
		return nil, nil, errNotFound
	}
	return iss, rc, nil
}

func (e *Emulator) listReviewComments(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	return e.reviewCommentList(c, iss, func(*reviewComment) bool { return true })
}

// reviewCommentList pages the PR's review comments that keep allows, sorted
// as sort and direction ask (created, ascending by default).
func (e *Emulator) reviewCommentList(c *call, iss *issue, keep func(*reviewComment) bool) (int, any, *Error) {
	q := c.r.URL.Query()
	var since time.Time
	if s := q.Get("since"); s != "" {
		t, perr := time.Parse(time.RFC3339, s)
		if perr != nil {
			return 0, nil, validationFailed(map[string]any{"resource": "PullRequestReviewComment", "field": "since", "code": "invalid"})
		}
		since = t
	}
	var list []*reviewComment
	for _, rc := range iss.pr.comments {
		if rc.visibleTo(c.tok.user) && keep(rc) && !rc.updatedAt.Before(since) {
			list = append(list, rc)
		}
	}
	desc := q.Get("direction") == "desc"
	if q.Get("sort") == "updated" {
		sort.SliceStable(list, func(i, j int) bool { return list[i].updatedAt.Before(list[j].updatedAt) })
	}
	if desc {
		for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
			list[i], list[j] = list[j], list[i]
		}
	}
	lo, hi := c.paginate(len(list))
	out := []any{}
	for _, rc := range list[lo:hi] {
		out = append(out, e.reviewCommentJSON(c.repo, iss, rc))
	}
	return http.StatusOK, out, nil
}

func (e *Emulator) createReviewComment(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	var body reviewCommentBody
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	var to *reviewComment
	if body.InReplyTo != 0 {
		var toIss *issue
		if toIss, to = c.repo.findReviewComment(body.InReplyTo); to == nil || toIss != iss || !to.visibleTo(c.tok.user) {
			return 0, nil, errNotFound
		}
	}
	return e.respondReviewComment(c, iss, body, to)
}

func (e *Emulator) replyReviewComment(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	toIss, to, err := c.reviewCommentParam("id")
	if err != nil || toIss != iss {
		return 0, nil, errNotFound
	}
	var body reviewCommentBody
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	return e.respondReviewComment(c, iss, body, to)
}

func (e *Emulator) respondReviewComment(c *call, iss *issue, body reviewCommentBody, to *reviewComment) (int, any, *Error) {
	rc, err := e.commentOnDiff(c.repo, iss, c.actor(), body.CommitID, body.draft(), to)
	if err != nil {
		return 0, nil, err
	}
	c.w.Header().Set("Location", fmt.Sprintf("%s/repos/%s/pulls/comments/%d", e.api(), c.repo.fullName(), rc.id))
	return http.StatusCreated, e.reviewCommentJSON(c.repo, iss, rc), nil
}

func (e *Emulator) getReviewComment(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, rc, err := c.reviewCommentParam("id")
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.reviewCommentJSON(c.repo, iss, rc), nil
}

func (e *Emulator) patchReviewComment(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	iss, rc, err := c.reviewCommentParam("id")
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	if err := e.editReviewComment(c.repo, iss, rc, c.actor(), body.Body); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.reviewCommentJSON(c.repo, iss, rc), nil
}

func (e *Emulator) deleteReviewCommentREST(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	iss, rc, err := c.reviewCommentParam("id")
	if err != nil {
		return 0, nil, err
	}
	e.deleteReviewComment(c.repo, iss, rc, c.actor())
	return http.StatusNoContent, nil, nil
}

// ---- reviews ----

// reviewParam finds the PR and review the URL names.
func (c *call) reviewParam() (*issue, *review, *Error) {
	iss, err := c.pull()
	if err != nil {
		return nil, nil, err
	}
	id, err := c.intParam("id")
	if err != nil {
		return nil, nil, err
	}
	rv := iss.pr.review(id)
	if rv == nil || !rv.visibleTo(c.tok.user) {
		return nil, nil, errNotFound
	}
	return iss, rv, nil
}

func (e *Emulator) listReviews(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	var list []*review
	for _, rv := range iss.pr.reviews {
		if rv.visibleTo(c.tok.user) {
			list = append(list, rv)
		}
	}
	lo, hi := c.paginate(len(list))
	out := []any{}
	for _, rv := range list[lo:hi] {
		out = append(out, e.reviewJSON(c.repo, iss, rv))
	}
	return http.StatusOK, out, nil
}

func (e *Emulator) createReviewREST(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		CommitID string              `json:"commit_id"`
		Body     string              `json:"body"`
		Event    string              `json:"event"`
		Comments []reviewCommentBody `json:"comments"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	var drafts []draftComment
	for _, cm := range body.Comments {
		drafts = append(drafts, cm.draft())
	}
	rv, err := e.addReview(c.repo, iss, c.actor(), body.Event, body.Body, body.CommitID, drafts)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.reviewJSON(c.repo, iss, rv), nil
}

func (e *Emulator) getReview(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, rv, err := c.reviewParam()
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.reviewJSON(c.repo, iss, rv), nil
}

func (e *Emulator) listReviewCommentsOf(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, rv, err := c.reviewParam()
	if err != nil {
		return 0, nil, err
	}
	return e.reviewCommentList(c, iss, func(rc *reviewComment) bool { return rc.review == rv })
}

func (e *Emulator) submitReviewREST(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "write"); err != nil {
		return 0, nil, err
	}
	iss, rv, err := c.reviewParam()
	if err != nil {
		return 0, nil, err
	}
	var body struct {
		Body  string `json:"body"`
		Event string `json:"event"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	if rv.user != c.tok.user {
		return 0, nil, errNotFound
	}
	if err := e.submitPending(c.repo, iss, c.actor(), rv, body.Event, body.Body); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.reviewJSON(c.repo, iss, rv), nil
}

// ---- a PR's commits ----

func (e *Emulator) pullCommits(c *call) (int, any, *Error) {
	if err := c.need("pull_requests", "read"); err != nil {
		return 0, nil, err
	}
	iss, err := c.pull()
	if err != nil {
		return 0, nil, err
	}
	shas := e.prCommits(c.repo, iss.pr)
	lo, hi := c.paginate(len(shas))
	out := []any{}
	for _, sha := range shas[lo:hi] {
		if o, err := e.commitJSON(c.repo, sha, false); err == nil {
			out = append(out, o)
		}
	}
	return http.StatusOK, out, nil
}

// ---- single issue comments ----

func (c *call) issueCommentParam() (*issue, *comment, *Error) {
	id, err := c.intParam("id")
	if err != nil {
		return nil, nil, err
	}
	iss, cm := c.repo.findComment(id)
	if cm == nil {
		return nil, nil, errNotFound
	}
	return iss, cm, nil
}

func (e *Emulator) getIssueComment(c *call) (int, any, *Error) {
	iss, cm, err := c.issueCommentParam()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "read"); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.commentJSON(c.repo, iss, cm), nil
}

func (e *Emulator) patchIssueComment(c *call) (int, any, *Error) {
	iss, cm, err := c.issueCommentParam()
	if err != nil {
		return 0, nil, err
	}
	if err := c.needIssue(iss, "write"); err != nil {
		return 0, nil, err
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := c.decode(&body); err != nil {
		return 0, nil, err
	}
	if err := e.editComment(c.repo, iss, cm, c.actor(), body.Body); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, e.commentJSON(c.repo, iss, cm), nil
}

// ---- reactions ----

// reactionSubject finds what the URL reacts to: an issue or PR ("issue"),
// an issue comment ("comment") or a review comment ("review_comment"),
// whose id is in param. It returns its reactions and its issue.
func (c *call) reactionSubject(kind, param string) (*[]*reaction, *issue, *Error) {
	switch kind {
	case "issue":
		iss, err := c.issue()
		if err != nil {
			return nil, nil, err
		}
		return &iss.reactions, iss, nil
	case "comment":
		id, err := strconv.ParseInt(c.r.PathValue(param), 10, 64)
		if err != nil {
			return nil, nil, errNotFound
		}
		iss, cm := c.repo.findComment(id)
		if cm == nil {
			return nil, nil, errNotFound
		}
		return &cm.reactions, iss, nil
	default:
		iss, rc, err := c.reviewCommentParam(param)
		if err != nil {
			return nil, nil, err
		}
		return &rc.reactions, iss, nil
	}
}

func (e *Emulator) listReactions(kind, param string) handlerFunc {
	return func(c *call) (int, any, *Error) {
		list, iss, err := c.reactionSubject(kind, param)
		if err != nil {
			return 0, nil, err
		}
		if err := c.needIssue(iss, "read"); err != nil {
			return 0, nil, err
		}
		var sel []*reaction
		for _, rx := range *list {
			if ct := c.r.URL.Query().Get("content"); ct == "" || ct == rx.content {
				sel = append(sel, rx)
			}
		}
		lo, hi := c.paginate(len(sel))
		out := []any{}
		for _, rx := range sel[lo:hi] {
			out = append(out, e.reactionJSON(rx))
		}
		return http.StatusOK, out, nil
	}
}

func (e *Emulator) postReaction(kind, param string) handlerFunc {
	return func(c *call) (int, any, *Error) {
		list, iss, err := c.reactionSubject(kind, param)
		if err != nil {
			return 0, nil, err
		}
		if err := c.needIssue(iss, "write"); err != nil {
			return 0, nil, err
		}
		var body struct {
			Content string `json:"content"`
		}
		if err := c.decode(&body); err != nil {
			return 0, nil, err
		}
		rx, created, err := e.react(list, c.tok.user, body.Content)
		if err != nil {
			return 0, nil, err
		}
		if created {
			return http.StatusCreated, e.reactionJSON(rx), nil
		}
		return http.StatusOK, e.reactionJSON(rx), nil
	}
}

func (e *Emulator) deleteReaction(kind, param string) handlerFunc {
	return func(c *call) (int, any, *Error) {
		list, iss, err := c.reactionSubject(kind, param)
		if err != nil {
			return 0, nil, err
		}
		if err := c.needIssue(iss, "write"); err != nil {
			return 0, nil, err
		}
		id, err := c.intParam("reaction")
		if err != nil {
			return 0, nil, err
		}
		if !unreact(list, func(rx *reaction) bool { return rx.id != id || rx.user != c.tok.user }) {
			return 0, nil, errNotFound
		}
		return http.StatusNoContent, nil, nil
	}
}
