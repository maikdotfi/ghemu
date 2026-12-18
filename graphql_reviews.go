package ghemu

import (
	"html"
	"slices"
	"strconv"
	"strings"
)

// GraphQL for review threads and comments, reactions, and the commit,
// check and PR fields a commit or PR preview reads.

type gReviewComment struct {
	r   *repo
	iss *issue
	c   *reviewComment
}

// gThread is a review thread, by its first comment.
type gThread struct {
	r    *repo
	iss  *issue
	root *reviewComment
}

func (g gThread) comments(u *user) []*reviewComment {
	var out []*reviewComment
	for _, rc := range g.iss.pr.comments {
		if rc.root() == g.root && rc.visibleTo(u) {
			out = append(out, rc)
		}
	}
	return out
}

// reactionGroups are GitHub's eight groups, each with its count, as
// Reactable.reactionGroups gives them.
func reactionGroups(rs []*reaction, viewer *user) []any {
	out := []any{}
	for i, c := range reactionContents {
		var users []any
		mine := false
		for _, rx := range rs {
			if rx.content == c {
				users = append(users, userNode(rx.user))
				mine = mine || rx.user == viewer
			}
		}
		count := obj{"__typename": "ReactingUserConnection", "totalCount": len(users), "nodes": users}
		out = append(out, obj{"__typename": "ReactionGroup", "content": reactionEnums[i], "users": count,
			"reactors": count, "viewerHasReacted": mine, "createdAt": nil})
	}
	return out
}

// reactable returns the reactions a node holds and the issue it is on.
func reactable(n gqlNode) (*[]*reaction, gIssue, bool) {
	switch g := n.v.(type) {
	case gIssue:
		return &g.iss.reactions, g, true
	case gComment:
		return &g.c.reactions, gIssue{g.r, g.iss}, true
	case gReviewComment:
		return &g.c.reactions, gIssue{g.r, g.iss}, true
	}
	return nil, gIssue{}, false
}

func (e *Emulator) commitPersonNode(id identity) obj {
	return obj{"__typename": "GitActor", "name": id.name, "email": id.email, "date": ts(id.when),
		"user": userNode(e.gitUser(id)), "avatarUrl": e.html() + "/avatars/u/" + id.name}
}

// commitChanges are the files sha changed against its first parent.
func (e *Emulator) commitChanges(r *repo, sha string) []fileChange {
	ci, err := e.commitInfo(r.gitDir, sha)
	if err != nil {
		return nil
	}
	from := emptyTree
	if len(ci.parents) > 0 {
		from = ci.parents[0]
	}
	fcs, _ := e.diffFiles(r.gitDir, from, sha)
	return fcs
}

// checkRunState is a check run's CheckStatusState or CheckConclusionState,
// as the rollup counts them.
func checkRunState(cr *checkRun) string {
	if cr.status != "completed" {
		return strings.ToUpper(cr.status)
	}
	return strings.ToUpper(cr.conclusion)
}

// countsByState counts states in GitHub's shape: [{state, count}].
func countsByState(states []string) []any {
	counts := map[string]int{}
	var order []string
	for _, s := range states {
		if counts[s] == 0 {
			order = append(order, s)
		}
		counts[s]++
	}
	out := []any{}
	for _, s := range order {
		out = append(out, obj{"state": s, "count": counts[s]})
	}
	return out
}

// reviewDrafts reads addPullRequestReview's threads and (deprecated)
// comments inputs.
func reviewDrafts(in map[string]any) []draftComment {
	var out []draftComment
	for _, key := range []string{"threads", "comments"} {
		list, _ := in[key].([]any)
		for _, t := range list {
			m, _ := t.(map[string]any)
			out = append(out, threadDraft(m))
		}
	}
	return out
}

func threadDraft(m map[string]any) draftComment {
	d := draftComment{body: strArg(m, "body"), path: strArg(m, "path"), side: strArg(m, "side"), startSide: strArg(m, "startSide"),
		subject: strings.ToLower(strArg(m, "subjectType"))}
	d.line, _ = intArg(m, "line")
	d.startLine, _ = intArg(m, "startLine")
	d.position, _ = intArg(m, "position")
	return d
}

func init() {
	gqlImplements["PullRequestReviewComment"] = []string{"Node", "Comment", "Reactable", "UniformResourceLocatable"}
	gqlImplements["PullRequestReviewThread"] = []string{"Node"}

	gqlType("PullRequestReviewThread", map[string]gqlResolver{
		"id":         val(func(g gThread) any { return nodeID("PRRT", g.root.id) }),
		"isResolved": val(func(g gThread) any { return g.root.resolvedBy != nil }),
		"isCollapsed": val(func(g gThread) any {
			return g.root.resolvedBy != nil
		}),
		"resolvedBy": val(func(g gThread) any { return userNode(g.root.resolvedBy) }),
		"isOutdated": on(func(x *gqlExec, g gThread, _ map[string]any) (any, error) {
			return x.e.anchorOf(g.r, g.iss.pr, g.root).outdated, nil
		}),
		"path": val(func(g gThread) any { return g.root.path }),
		"line": on(func(x *gqlExec, g gThread, _ map[string]any) (any, error) {
			if a := x.e.anchorOf(g.r, g.iss.pr, g.root); !a.outdated && a.line > 0 {
				return a.line, nil
			}
			return nil, nil
		}),
		"startLine": on(func(x *gqlExec, g gThread, _ map[string]any) (any, error) {
			if a := x.e.anchorOf(g.r, g.iss.pr, g.root); !a.outdated && a.startLine > 0 {
				return a.startLine, nil
			}
			return nil, nil
		}),
		"originalLine":      val(func(g gThread) any { return zeroNil(g.root.line) }),
		"originalStartLine": val(func(g gThread) any { return zeroNil(g.root.startLine) }),
		"diffSide":          val(func(g gThread) any { return nilIfEmpty(g.root.side) }),
		"startDiffSide": val(func(g gThread) any {
			if g.root.startLine == 0 {
				return nil
			}
			return g.root.startSide
		}),
		"subjectType":        val(func(g gThread) any { return strings.ToUpper(g.root.subject) }),
		"viewerCanResolve":   val(func(g gThread) any { return g.root.resolvedBy == nil }),
		"viewerCanUnresolve": val(func(g gThread) any { return g.root.resolvedBy != nil }),
		"viewerCanReply":     constant(true),
		"pullRequest":        val(func(g gThread) any { return issueNode(g.r, g.iss) }),
		"repository":         val(func(g gThread) any { return gqlNode{"Repository", g.r} }),
		"comments": on(func(x *gqlExec, g gThread, a map[string]any) (any, error) {
			var items []any
			for _, rc := range g.comments(x.c.tok.user) {
				items = append(items, gqlNode{"PullRequestReviewComment", gReviewComment{g.r, g.iss, rc}})
			}
			return conn("PullRequestReviewCommentConnection", items, a), nil
		}),
	})

	anchored := func(fn func(a anchor) any) gqlResolver {
		return on(func(x *gqlExec, g gReviewComment, _ map[string]any) (any, error) {
			a := x.e.anchorOf(g.r, g.iss.pr, g.c)
			if a.outdated || g.c.subject != "line" {
				return nil, nil
			}
			return fn(a), nil
		})
	}
	gqlType("PullRequestReviewComment", map[string]gqlResolver{
		"id":                val(func(g gReviewComment) any { return nodeID("PRRC", g.c.id) }),
		"databaseId":        val(func(g gReviewComment) any { return g.c.id }),
		"fullDatabaseId":    val(func(g gReviewComment) any { return strconv.FormatInt(g.c.id, 10) }),
		"body":              val(func(g gReviewComment) any { return g.c.body }),
		"bodyText":          val(func(g gReviewComment) any { return g.c.body }),
		"bodyHTML":          val(func(g gReviewComment) any { return "<p>" + html.EscapeString(g.c.body) + "</p>" }),
		"author":            val(func(g gReviewComment) any { return userNode(g.c.user) }),
		"authorAssociation": val(func(g gReviewComment) any { return authorAssociation(g.r, g.c.user) }),
		"createdAt":         val(func(g gReviewComment) any { return ts(g.c.createdAt) }),
		"publishedAt":       val(func(g gReviewComment) any { return tsZero(g.c.review.submittedAt) }),
		"updatedAt":         val(func(g gReviewComment) any { return ts(g.c.updatedAt) }),
		"lastEditedAt": val(func(g gReviewComment) any {
			if g.c.updatedAt.Equal(g.c.createdAt) {
				return nil
			}
			return ts(g.c.updatedAt)
		}),
		"includesCreatedEdit": val(func(g gReviewComment) any { return !g.c.updatedAt.Equal(g.c.createdAt) }),
		"path":                val(func(g gReviewComment) any { return g.c.path }),
		"line":                anchored(func(a anchor) any { return zeroNil(a.line) }),
		"startLine":           anchored(func(a anchor) any { return zeroNil(a.startLine) }),
		"position":            anchored(func(a anchor) any { return a.position }),
		"originalLine":        val(func(g gReviewComment) any { return zeroNil(g.c.line) }),
		"originalStartLine":   val(func(g gReviewComment) any { return zeroNil(g.c.startLine) }),
		"originalPosition":    val(func(g gReviewComment) any { return g.c.position }),
		"diffHunk":            val(func(g gReviewComment) any { return g.c.diffHunk }),
		"subjectType":         val(func(g gReviewComment) any { return strings.ToUpper(g.c.subject) }),
		"outdated": on(func(x *gqlExec, g gReviewComment, _ map[string]any) (any, error) {
			return x.e.anchorOf(g.r, g.iss.pr, g.c).outdated, nil
		}),
		"state": val(func(g gReviewComment) any {
			if g.c.review.state == "PENDING" {
				return "PENDING"
			}
			return "SUBMITTED"
		}),
		"url": on(func(x *gqlExec, g gReviewComment, _ map[string]any) (any, error) {
			return x.e.reviewCommentJSON(g.r, g.iss, g.c)["html_url"], nil
		}),
		"commit": on(func(x *gqlExec, g gReviewComment, _ map[string]any) (any, error) {
			return gqlNode{"Commit", gCommit{r: g.r, sha: x.e.anchorOf(g.r, g.iss.pr, g.c).commit}}, nil
		}),
		"originalCommit": val(func(g gReviewComment) any { return gqlNode{"Commit", gCommit{r: g.r, sha: g.c.commitSHA}} }),
		"replyTo": val(func(g gReviewComment) any {
			if g.c.replyTo == nil {
				return nil
			}
			return gqlNode{"PullRequestReviewComment", gReviewComment{g.r, g.iss, g.c.replyTo}}
		}),
		"pullRequest":       val(func(g gReviewComment) any { return issueNode(g.r, g.iss) }),
		"pullRequestReview": val(func(g gReviewComment) any { return gqlNode{"PullRequestReview", gReview{g.r, g.iss, g.c.review}} }),
		"repository":        val(func(g gReviewComment) any { return gqlNode{"Repository", g.r} }),
		"reactionGroups": on(func(x *gqlExec, g gReviewComment, _ map[string]any) (any, error) {
			return reactionGroups(g.c.reactions, x.c.tok.user), nil
		}),
		"viewerDidAuthor": on(func(x *gqlExec, g gReviewComment, _ map[string]any) (any, error) {
			return g.c.user == x.c.tok.user, nil
		}),
		"viewerCanUpdate": constant(true), "viewerCanDelete": constant(true), "viewerCanReact": constant(true),
		"isMinimized": constant(false), "minimizedReason": constant(nil),
	})

	gqlType("PullRequestReview", map[string]gqlResolver{
		"comments": on(func(x *gqlExec, g gReview, a map[string]any) (any, error) {
			var items []any
			for _, rc := range g.iss.pr.comments {
				if rc.review == g.rv && rc.visibleTo(x.c.tok.user) {
					items = append(items, gqlNode{"PullRequestReviewComment", gReviewComment{g.r, g.iss, rc}})
				}
			}
			return conn("PullRequestReviewCommentConnection", items, a), nil
		}),
		"reactionGroups": on(func(x *gqlExec, g gReview, _ map[string]any) (any, error) {
			return reactionGroups(nil, x.c.tok.user), nil
		}),
	})
	gqlType("IssueComment", map[string]gqlResolver{
		"reactionGroups": on(func(x *gqlExec, g gComment, _ map[string]any) (any, error) {
			return reactionGroups(g.c.reactions, x.c.tok.user), nil
		}),
		"bodyHTML": val(func(g gComment) any { return "<p>" + html.EscapeString(g.c.body) + "</p>" }),
	})

	issueExtras := map[string]gqlResolver{
		"reactionGroups": on(func(x *gqlExec, g gIssue, _ map[string]any) (any, error) {
			return reactionGroups(g.iss.reactions, x.c.tok.user), nil
		}),
		"bodyHTML":  val(func(g gIssue) any { return "<p>" + html.EscapeString(g.iss.body) + "</p>" }),
		"titleHTML": val(func(g gIssue) any { return html.EscapeString(g.iss.title) }),
		"permalink": on(func(x *gqlExec, g gIssue, _ map[string]any) (any, error) { return x.e.issueURL(g.r, g.iss), nil }),
		"participants": on(func(x *gqlExec, g gIssue, a map[string]any) (any, error) {
			seen := map[*user]bool{}
			var items []any
			add := func(u *user) {
				if u != nil && !seen[u] {
					seen[u] = true
					items = append(items, userNode(u))
				}
			}
			add(g.iss.user)
			for _, c := range g.iss.comments {
				add(c.user)
			}
			if g.iss.pr != nil {
				for _, rv := range g.iss.pr.reviews {
					if rv.visibleTo(x.c.tok.user) {
						add(rv.user)
					}
				}
			}
			return conn("UserConnection", items, a), nil
		}),
	}
	gqlType("Issue", issueExtras)
	gqlType("PullRequest", issueExtras)
	gqlType("PullRequest", map[string]gqlResolver{
		"reviewThreads": on(func(x *gqlExec, g gIssue, a map[string]any) (any, error) {
			var items []any
			for _, t := range prThreads(g.iss.pr, x.c.tok.user) {
				items = append(items, gqlNode{"PullRequestReviewThread", gThread{g.r, g.iss, t.root}})
			}
			return conn("PullRequestReviewThreadConnection", items, a), nil
		}),
		"totalCommentsCount": on(func(x *gqlExec, g gIssue, _ map[string]any) (any, error) {
			n := len(g.iss.comments)
			for _, rc := range g.iss.pr.comments {
				if rc.review.state != "PENDING" {
					n++
				}
			}
			return n, nil
		}),
<<<<<<< Updated upstream
		// gh pr merge asks; false so it merges directly. Enqueue through
		// enqueuePullRequest instead.
		"isMergeQueueEnabled": constant(false),
=======
>>>>>>> Stashed changes
	})

	gqlType("Commit", map[string]gqlResolver{
		"author": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			return x.e.commitPersonNode(ci.author), nil
		}),
		"committer": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			return x.e.commitPersonNode(ci.committer), nil
		}),
		"additions": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			n := 0
			for _, f := range x.e.commitChanges(g.r, g.sha) {
				n += f.additions
			}
			return n, nil
		}),
		"deletions": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			n := 0
			for _, f := range x.e.commitChanges(g.r, g.sha) {
				n += f.deletions
			}
			return n, nil
		}),
		"changedFilesIfAvailable": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			return len(x.e.commitChanges(g.r, g.sha)), nil
		}),
		"changedFiles": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			return len(x.e.commitChanges(g.r, g.sha)), nil
		}),
		"parents": on(func(x *gqlExec, g gCommit, a map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			var items []any
			for _, p := range ci.parents {
				items = append(items, gqlNode{"Commit", gCommit{r: g.r, sha: p}})
			}
			return conn("CommitConnection", items, a), nil
		}),
		"tree": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			return obj{"__typename": "Tree", "oid": ci.tree}, nil
		}),
		"commitUrl": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			return x.e.html() + "/" + g.r.fullName() + "/commit/" + g.sha, nil
		}),
		"resourcePath": val(func(g gCommit) any { return "/" + g.r.fullName() + "/commit/" + g.sha }),
		"repository":   val(func(g gCommit) any { return gqlNode{"Repository", g.r} }),
		"signature":    constant(nil),
		"associatedPullRequests": on(func(x *gqlExec, g gCommit, a map[string]any) (any, error) {
			var items []any
			for _, iss := range x.e.commitPRs(g.r, g.sha) {
				items = append(items, issueNode(g.r, iss))
			}
			return conn("PullRequestConnection", items, a), nil
		}),
		"checkSuites": on(func(x *gqlExec, g gCommit, a map[string]any) (any, error) {
			var items []any
			for _, cr := range commitSuites(g.r, g.sha) {
				items = append(items, gqlNode{"CheckSuite", gCheck{g.r, cr, g.pr}})
			}
			return conn("CheckSuiteConnection", items, a), nil
		}),
		"status": val(func(g gCommit) any {
			if len(latestStatuses(g.r, g.sha)) == 0 {
				return nil
			}
			return gqlNode{"Status", g}
		}),
	})
	gqlType("Status", map[string]gqlResolver{
		"state": val(func(g gCommit) any { return strings.ToUpper(combinedStatus(latestStatuses(g.r, g.sha))) }),
		"contexts": val(func(g gCommit) any {
			out := []any{}
			for _, s := range latestStatuses(g.r, g.sha) {
				out = append(out, gqlNode{"StatusContext", gStatus{g.r, s, g.pr}})
			}
			return out
		}),
	})
	gqlType("CheckSuite", map[string]gqlResolver{
		"databaseId": val(func(g gCheck) any { return g.cr.suiteID }),
		"status": on(func(x *gqlExec, g gCheck, _ map[string]any) (any, error) {
			return strings.ToUpper(x.e.checkSuiteJSON(g.r, g.cr)["status"].(string)), nil
		}),
		"conclusion": on(func(x *gqlExec, g gCheck, _ map[string]any) (any, error) {
			if c, ok := x.e.checkSuiteJSON(g.r, g.cr)["conclusion"].(string); ok {
				return strings.ToUpper(c), nil
			}
			return nil, nil
		}),
		"createdAt": val(func(g gCheck) any { return ts(g.cr.createdAt) }),
		"commit":    val(func(g gCheck) any { return gqlNode{"Commit", gCommit{g.r, g.cr.sha, g.pr}} }),
		"checkRuns": on(func(x *gqlExec, g gCheck, a map[string]any) (any, error) {
			var items []any
			for _, cr := range suiteRuns(g.r, g.cr.suiteID) {
				items = append(items, gqlNode{"CheckRun", gCheck{g.r, cr, g.pr}})
			}
			return conn("CheckRunConnection", items, a), nil
		}),
	})
	gqlType("StatusCheckRollupContextConnection", map[string]gqlResolver{
		"checkRunCount":      val(func(c *gqlConn) any { return len(rollupStates(c, "CheckRun")) }),
		"statusContextCount": val(func(c *gqlConn) any { return len(rollupStates(c, "StatusContext")) }),
		"checkRunCountsByState": val(func(c *gqlConn) any {
			return countsByState(rollupStates(c, "CheckRun"))
		}),
		"statusContextCountsByState": val(func(c *gqlConn) any {
			return countsByState(rollupStates(c, "StatusContext"))
		}),
	})
	gqlType("Repository", map[string]gqlResolver{
		"object": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) {
			rev := strArg(a, "oid")
			if rev == "" {
				rev = strArg(a, "expression")
			}
			if strings.Contains(rev, ":") {
				return nil, nil
			}
			if sha := x.e.resolveCommit(r, rev); sha != "" {
				return gqlNode{"Commit", gCommit{r: r, sha: sha}}, nil
			}
			return nil, nil
		}),
	})

	gqlType("Mutation", reviewMutations())
}

// rollupStates are the states of the rollup's contexts of type typ.
func rollupStates(c *gqlConn, typ string) []string {
	var out []string
	for _, it := range c.items {
		n := it.(gqlNode)
		switch g := n.v.(type) {
		case gCheck:
			if typ == n.typ {
				out = append(out, checkRunState(g.cr))
			}
		case gStatus:
			if typ == n.typ {
				out = append(out, strings.ToUpper(g.s.state))
			}
		}
	}
	return out
}

func zeroNil(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func reviewMutations() map[string]gqlResolver {
	m := func(fn func(x *gqlExec, in map[string]any) (obj, error)) gqlResolver {
		return func(x *gqlExec, _ any, a map[string]any) (any, error) {
			out, err := fn(x, objArg(a, "input"))
			if err != nil {
				return nil, err
			}
			out["clientMutationId"] = objArg(a, "input")["clientMutationId"]
			return out, nil
		}
	}
	threadArg := func(x *gqlExec, id string) (gThread, error) {
		n, _, err := x.visible(id)
		if err != nil {
			return gThread{}, err
		}
		g, ok := n.v.(gThread)
		if !ok || !g.root.visibleTo(x.c.tok.user) {
			return gThread{}, notResolvable(id)
		}
		return g, nil
	}
	commentArg := func(x *gqlExec, id string) (gReviewComment, error) {
		n, _, err := x.visible(id)
		if err != nil {
			return gReviewComment{}, err
		}
		g, ok := n.v.(gReviewComment)
		if !ok || !g.c.visibleTo(x.c.tok.user) {
			return gReviewComment{}, notResolvable(id)
		}
		return g, nil
	}
	reviewArg := func(x *gqlExec, id string) (gReview, error) {
		n, _, err := x.visible(id)
		if err != nil {
			return gReview{}, err
		}
		g, ok := n.v.(gReview)
		if !ok || !g.rv.visibleTo(x.c.tok.user) {
			return gReview{}, notResolvable(id)
		}
		return g, nil
	}
	commentNode := func(g gIssue, rc *reviewComment) gqlNode {
		return gqlNode{"PullRequestReviewComment", gReviewComment{g.r, g.iss, rc}}
	}
	// addToPending adds a comment to the viewer's pending review rv.
	addToPending := func(x *gqlExec, g gIssue, rv *review, d draftComment) (*reviewComment, error) {
		if rv.user != x.c.tok.user || rv.state != "PENDING" {
			return nil, gqlErrorf("UNPROCESSABLE", "Review is not pending")
		}
		rc, err := x.e.newReviewComment(g.r, g.iss, rv.user, rv.commitSHA, d)
		if err != nil {
			return nil, gqlFromREST(err)
		}
		rc.review = rv
		g.iss.pr.comments = append(g.iss.pr.comments, rc)
		return rc, nil
	}
	resolve := func(resolved bool) gqlResolver {
		return m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := threadArg(x, strArg(in, "threadId"))
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			g.root.resolvedBy = nil
			if resolved {
				g.root.resolvedBy = x.c.tok.user
			}
			return obj{"thread": gqlNode{"PullRequestReviewThread", g}}, nil
		})
	}
	react := func(add bool) gqlResolver {
		return m(func(x *gqlExec, in map[string]any) (obj, error) {
			id := strArg(in, "subjectId")
			n, _, err := x.visible(id)
			if err != nil {
				return nil, err
			}
			list, g, ok := reactable(n)
			if !ok {
				return nil, notResolvable(id)
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			i := slices.Index(reactionEnums, strArg(in, "content"))
			if i < 0 {
				return nil, gqlErrorf("INVALID_ARGUMENT", "Unknown reaction content %q", strArg(in, "content"))
			}
			content := reactionContents[i]
			if add {
				if _, _, rerr := x.e.react(list, x.c.tok.user, content); rerr != nil {
					return nil, gqlFromREST(rerr)
				}
			} else {
				unreact(list, func(rx *reaction) bool { return rx.user != x.c.tok.user || rx.content != content })
			}
			return obj{"reaction": obj{"__typename": "Reaction", "content": reactionEnums[i], "user": userNode(x.c.tok.user)},
				"subject": n, "reactionGroups": reactionGroups(*list, x.c.tok.user)}, nil
		})
	}

	return map[string]gqlResolver{
		"addReaction":           react(true),
		"removeReaction":        react(false),
		"resolveReviewThread":   resolve(true),
		"unresolveReviewThread": resolve(false),
		"addPullRequestReviewThreadReply": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := threadArg(x, strArg(in, "pullRequestReviewThreadId"))
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			rc, rerr := x.e.commentOnDiff(g.r, g.iss, x.actor(), "", draftComment{body: strArg(in, "body")}, g.root)
			if rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return obj{"comment": commentNode(gIssue{g.r, g.iss}, rc)}, nil
		}),
		// addPullRequestReviewThread starts a thread: in the pending review
		// pullRequestReviewId names, or as a single comment.
		"addPullRequestReviewThread": m(func(x *gqlExec, in map[string]any) (obj, error) {
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			d := threadDraft(in)
			var g gIssue
			var rc *reviewComment
			if id := strArg(in, "pullRequestReviewId"); id != "" {
				rv, err := reviewArg(x, id)
				if err != nil {
					return nil, err
				}
				g = gIssue{rv.r, rv.iss}
				if rc, err = addToPending(x, g, rv.rv, d); err != nil {
					return nil, err
				}
			} else {
				var err error
				if g, err = x.issueArg(in, "pullRequestId", true); err != nil {
					return nil, err
				}
				var rerr *Error
				if rc, rerr = x.e.commentOnDiff(g.r, g.iss, x.actor(), "", d, nil); rerr != nil {
					return nil, gqlFromREST(rerr)
				}
			}
			return obj{"thread": gqlNode{"PullRequestReviewThread", gThread{g.r, g.iss, rc}}}, nil
		}),
		// addPullRequestReviewComment is the deprecated form: a reply with
		// inReplyTo, or a comment at path and position.
		"addPullRequestReviewComment": m(func(x *gqlExec, in map[string]any) (obj, error) {
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			d := threadDraft(in)
			var g gIssue
			var rc *reviewComment
			var err error
			switch {
			case strArg(in, "inReplyTo") != "":
				var to gReviewComment
				if to, err = commentArg(x, strArg(in, "inReplyTo")); err != nil {
					return nil, err
				}
				g = gIssue{to.r, to.iss}
				var rerr *Error
				if rc, rerr = x.e.commentOnDiff(g.r, g.iss, x.actor(), "", d, to.c); rerr != nil {
					return nil, gqlFromREST(rerr)
				}
			case strArg(in, "pullRequestReviewId") != "":
				var rv gReview
				if rv, err = reviewArg(x, strArg(in, "pullRequestReviewId")); err != nil {
					return nil, err
				}
				g = gIssue{rv.r, rv.iss}
				if rc, err = addToPending(x, g, rv.rv, d); err != nil {
					return nil, err
				}
			default:
				if g, err = x.issueArg(in, "pullRequestId", true); err != nil {
					return nil, err
				}
				var rerr *Error
				if rc, rerr = x.e.commentOnDiff(g.r, g.iss, x.actor(), strArg(in, "commitOID"), d, nil); rerr != nil {
					return nil, gqlFromREST(rerr)
				}
			}
			node := commentNode(g, rc)
			return obj{"comment": node, "commentEdge": obj{"node": node, "cursor": ""}}, nil
		}),
		"updatePullRequestReviewComment": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := commentArg(x, strArg(in, "pullRequestReviewCommentId"))
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			if rerr := x.e.editReviewComment(g.r, g.iss, g.c, x.actor(), strArg(in, "body")); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return obj{"pullRequestReviewComment": commentNode(gIssue{g.r, g.iss}, g.c)}, nil
		}),
		"deletePullRequestReviewComment": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := commentArg(x, strArg(in, "id"))
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			x.e.deleteReviewComment(g.r, g.iss, g.c, x.actor())
			return obj{"pullRequestReview": gqlNode{"PullRequestReview", gReview{g.r, g.iss, g.c.review}}}, nil
		}),
		"submitPullRequestReview": m(func(x *gqlExec, in map[string]any) (obj, error) {
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			var rv gReview
			if id := strArg(in, "pullRequestReviewId"); id != "" {
				var err error
				if rv, err = reviewArg(x, id); err != nil {
					return nil, err
				}
			} else {
				g, err := x.issueArg(in, "pullRequestId", true)
				if err != nil {
					return nil, err
				}
				p := g.iss.pr.pendingReview(x.c.tok.user)
				if p == nil {
					return nil, gqlErrorf("NOT_FOUND", "Could not find a pending review for %s", x.c.tok.user.login)
				}
				rv = gReview{g.r, g.iss, p}
			}
			if rv.rv.user != x.c.tok.user {
				return nil, notResolvable(strArg(in, "pullRequestReviewId"))
			}
			if rerr := x.e.submitPending(rv.r, rv.iss, x.actor(), rv.rv, strArg(in, "event"), strArg(in, "body")); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return obj{"pullRequestReview": gqlNode{"PullRequestReview", rv}}, nil
		}),
	}
}
