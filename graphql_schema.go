package ghemu

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The GraphQL schema ghemu serves: the types, queries and mutations the gh
// CLI uses for repos, issues, pull requests, labels, reviews and checks.
// Values are the emulator's own state, wrapped as below; every mutation goes
// through the same operations as REST, so it emits the same events.

type gIssue struct {
	r   *repo
	iss *issue
}

type gLabel struct {
	r *repo
	l *label
}

type gComment struct {
	r   *repo
	iss *issue
	c   *comment
}

type gReview struct {
	r   *repo
	iss *issue
	rv  *review
}

type gCommit struct {
	r   *repo
	sha string
	pr  *issue // the PR it is the head of, for isRequired
}

type gCheck struct {
	r  *repo
	cr *checkRun
	pr *issue
}

type gStatus struct {
	r  *repo
	s  *commitStatus
	pr *issue
}

type gRef struct {
	r    *repo
	name string
}

type gRun struct {
	r  *repo
	ru *run
}

// on adapts a resolver of a typed parent.
func on[T any](fn func(x *gqlExec, v T, a map[string]any) (any, error)) gqlResolver {
	return func(x *gqlExec, src any, a map[string]any) (any, error) { return fn(x, src.(T), a) }
}

// val is a resolver for a field computed from the parent alone.
func val[T any](fn func(v T) any) gqlResolver {
	return func(x *gqlExec, src any, a map[string]any) (any, error) { return fn(src.(T)), nil }
}

func constant(v any) gqlResolver {
	return func(*gqlExec, any, map[string]any) (any, error) { return v, nil }
}

func emptyConn(typ string) gqlResolver {
	return func(x *gqlExec, src any, a map[string]any) (any, error) { return conn(typ, nil, a), nil }
}

func userNode(u *user) any {
	if u == nil {
		return nil
	}
	return gqlNode{u.typ, u}
}

func issueNode(r *repo, iss *issue) gqlNode {
	if iss.pr != nil {
		return gqlNode{"PullRequest", gIssue{r, iss}}
	}
	return gqlNode{"Issue", gIssue{r, iss}}
}

func (g gIssue) id() string {
	if g.iss.pr != nil {
		return nodeID("PR", g.iss.pr.id)
	}
	return nodeID("I", g.iss.id)
}

func (e *Emulator) issueURL(r *repo, iss *issue) string {
	kind := "issues"
	if iss.pr != nil {
		kind = "pull"
	}
	return fmt.Sprintf("%s/%s/%s/%d", e.html(), r.fullName(), kind, iss.number)
}

func tsAny(t *time.Time) any { return tsp(t) }

func upper(s string) any {
	if s == "" {
		return nil
	}
	return strings.ToUpper(s)
}

// ---- lookups ----

// gqlFind finds the object a global node id names.
func (e *Emulator) gqlFind(id string) (gqlNode, *repo, bool) {
	b, err := base64.StdEncoding.DecodeString(id)
	if err != nil || len(b) < 2 || b[0] != '0' {
		return gqlNode{}, nil, false
	}
	s := string(b[1:])
	i := strings.IndexFunc(s, func(r rune) bool { return r >= '0' && r <= '9' })
	if i <= 0 {
		return gqlNode{}, nil, false
	}
	kind := s[:i]
	n, err := strconv.ParseInt(s[i:], 10, 64)
	if err != nil {
		return gqlNode{}, nil, false
	}
	switch kind {
	case "U", "O":
		for _, u := range e.users {
			if u.id == n {
				return userNode(u).(gqlNode), nil, true
			}
		}
		return gqlNode{}, nil, false
	}
	for _, r := range e.repos {
		switch kind {
		case "R":
			if r.id == n {
				return gqlNode{"Repository", r}, r, true
			}
		case "LA":
			for _, l := range r.labels {
				if l.id == n {
					return gqlNode{"Label", gLabel{r, l}}, r, true
				}
			}
		case "I", "PR", "IC", "PRR":
			for _, iss := range r.issues {
				switch {
				case kind == "I" && iss.id == n && iss.pr == nil, kind == "PR" && iss.pr != nil && iss.pr.id == n:
					return issueNode(r, iss), r, true
				case kind == "IC":
					for _, c := range iss.comments {
						if c.id == n {
							return gqlNode{"IssueComment", gComment{r, iss, c}}, r, true
						}
					}
				case kind == "PRR" && iss.pr != nil:
					for _, rv := range iss.pr.reviews {
						if rv.id == n {
							return gqlNode{"PullRequestReview", gReview{r, iss, rv}}, r, true
						}
					}
				}
			}
		case "PRRC", "PRRT":
			if iss, rc := r.findReviewComment(n); rc != nil {
				if kind == "PRRC" {
					return gqlNode{"PullRequestReviewComment", gReviewComment{r, iss, rc}}, r, true
				}
				if rc.replyTo == nil {
					return gqlNode{"PullRequestReviewThread", gThread{r, iss, rc}}, r, true
				}
			}
		}
	}
	return gqlNode{}, nil, false
}

func notResolvable(id string) error {
	return gqlErrorf("NOT_FOUND", "Could not resolve to a node with the global id of '%s'", id)
}

// visible finds the node the token may see.
func (x *gqlExec) visible(id string) (gqlNode, *repo, error) {
	n, r, ok := x.e.gqlFind(id)
	if !ok || (r != nil && !x.c.tok.canSee(r)) {
		return gqlNode{}, nil, notResolvable(id)
	}
	if r != nil {
		// A user token's permissions depend on the repo it acts on.
		x.c.tok = x.c.tok.on(r)
	}
	return n, r, nil
}

// issueArg finds the issue or PR an input's id names.
func (x *gqlExec) issueArg(in map[string]any, key string, wantPR bool) (gIssue, error) {
	id := strArg(in, key)
	n, _, err := x.visible(id)
	if err != nil {
		return gIssue{}, err
	}
	g, ok := n.v.(gIssue)
	if !ok || (wantPR && g.iss.pr == nil) {
		return gIssue{}, notResolvable(id)
	}
	return g, nil
}

func (x *gqlExec) need(perm string) error {
	if x.c.tok.perms.allows(perm, "write") {
		return nil
	}
	return gqlErrorf("FORBIDDEN", "Resource not accessible by %s", map[bool]string{true: "personal access token", false: "integration"}[x.c.tok.kind == personalToken])
}

func (x *gqlExec) needIssue(g gIssue) error {
	if g.iss.pr != nil && x.c.tok.perms.allows("pull_requests", "write") {
		return nil
	}
	return x.need("issues")
}

func (x *gqlExec) actor() actor { return x.c.actor() }

// usersByIDs resolves user node ids.
func (x *gqlExec) usersByIDs(ids []string) ([]*user, error) {
	var out []*user
	for _, id := range ids {
		n, _, ok := x.e.gqlFind(id)
		u, isUser := n.v.(*user)
		if !ok || !isUser {
			return nil, notResolvable(id)
		}
		out = append(out, u)
	}
	return out, nil
}

func (x *gqlExec) usersByLogins(logins []string) ([]*user, error) {
	var out []*user
	for _, l := range logins {
		u := x.e.users[strings.ToLower(l)]
		if u == nil {
			return nil, gqlErrorf("NOT_FOUND", "Could not resolve to a User with the login of '%s'.", l)
		}
		out = append(out, u)
	}
	return out, nil
}

// labelNames resolves label node ids in r.
func (x *gqlExec) labelNames(r *repo, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		n, lr, ok := x.e.gqlFind(id)
		l, isLabel := n.v.(gLabel)
		if !ok || !isLabel || lr != r {
			return nil, notResolvable(id)
		}
		out = append(out, l.l.name)
	}
	return out, nil
}

// viewerPermission is the token's role on r, as GraphQL names it.
func (x *gqlExec) viewerPermission(r *repo) string {
	t := x.c.tok
	if t.kind != personalToken {
		if t.perms.allows("contents", "write") {
			return "WRITE"
		}
		return "READ"
	}
	role := r.collaborators[strings.ToLower(t.user.login)]
	if role == "" {
		return "READ"
	}
	return strings.ToUpper(role)
}

// ---- lists ----

func stateOf(iss *issue) string {
	if iss.pr != nil && iss.pr.merged {
		return "MERGED"
	}
	return strings.ToUpper(iss.state)
}

// orderIssues sorts as orderBy asks; GitHub's default is ascending by
// creation.
func orderIssues(list []*issue, args map[string]any) {
	ob := objArg(args, "orderBy")
	field, _ := ob["field"].(string)
	desc := ob["direction"] == "DESC"
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		less := a.number < b.number
		if field == "UPDATED_AT" && !a.updatedAt.Equal(b.updatedAt) {
			less = a.updatedAt.Before(b.updatedAt)
		}
		if desc {
			return !less
		}
		return less
	})
}

func hasLabels(iss *issue, names []string) bool {
	for _, n := range names {
		found := false
		for _, l := range iss.labels {
			if strings.EqualFold(l.name, n) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func hasAssignee(iss *issue, login string) bool {
	for _, u := range iss.assignees {
		if strings.EqualFold(u.login, login) {
			return true
		}
	}
	return false
}

func mentions(iss *issue, login string) bool {
	m := "@" + strings.ToLower(login)
	if strings.Contains(strings.ToLower(iss.body), m) {
		return true
	}
	for _, c := range iss.comments {
		if strings.Contains(strings.ToLower(c.body), m) {
			return true
		}
	}
	return false
}

func (x *gqlExec) repoIssues(r *repo, args map[string]any, prs bool) gqlNode {
	states := strListArg(args, "states")
	head, base := strArg(args, "headRefName"), strArg(args, "baseRefName")
	labels := strListArg(args, "labels")
	fb := objArg(args, "filterBy")
	var list []*issue
	for _, iss := range r.issues {
		if (iss.pr != nil) != prs {
			continue
		}
		if len(states) > 0 && !slices.Contains(states, stateOf(iss)) {
			continue
		}
		if prs && ((head != "" && iss.pr.headRef != head) || (base != "" && iss.pr.baseRef != base)) {
			continue
		}
		if !hasLabels(iss, append(labels, strListArg(fb, "labels")...)) {
			continue
		}
		if a := strArg(fb, "assignee"); a != "" && a != "*" && !hasAssignee(iss, a) {
			continue
		}
		if a := strArg(fb, "createdBy"); a != "" && !strings.EqualFold(iss.user.login, a) {
			continue
		}
		if a := strArg(fb, "mentioned"); a != "" && !mentions(iss, a) {
			continue
		}
		if s := strListArg(fb, "states"); len(s) > 0 && !slices.Contains(s, stateOf(iss)) {
			continue
		}
		list = append(list, iss)
	}
	orderIssues(list, args)
	items := make([]any, len(list))
	for i, iss := range list {
		items[i] = issueNode(r, iss)
	}
	typ := "IssueConnection"
	if prs {
		typ = "PullRequestConnection"
	}
	return conn(typ, items, args)
}

// searchTokens splits a search query into words, keeping quoted parts
// together and dropping the quotes and grouping parentheses.
func searchTokens(q string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range q {
		switch {
		case r == '"':
			quoted = !quoted
		case !quoted && (r == ' ' || r == '\t' || r == '(' || r == ')'):
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

// search answers search(type: ISSUE) with searchIssues.
func (x *gqlExec) search(args map[string]any) (any, error) {
	if t := strArg(args, "type"); t != "ISSUE" && t != "ISSUE_ADVANCED" {
		return conn("SearchResultItemConnection", nil, args), nil
	}
	hits := x.e.searchIssues(x.c.tok, strArg(args, "query"))
	items := make([]any, len(hits))
	for i, h := range hits {
		items[i] = issueNode(h.r, h.iss)
	}
	// gh pages issue searches with last:, meaning the first results.
	if _, ok := args["first"]; !ok {
		if n, ok := args["last"]; ok {
			args = map[string]any{"first": n, "after": args["after"]}
		}
	}
	return conn("SearchResultItemConnection", items, args), nil
}

type searchHit struct {
	r   *repo
	iss *issue
}

// searchIssues finds the issues and PRs tok sees, newest first, filtered by
// the qualifiers gh and agents write (repo, is, type, state, author,
// assignee, label, base, head, draft, mentions, involves, commenter,
// review-requested, reviewed-by, review), and words in the title or body.
func (e *Emulator) searchIssues(tok *token, query string) []searchHit {
	type cond struct {
		neg      bool
		key, val string
	}
	var conds []cond
	var words []string
	for _, w := range searchTokens(query) {
		if w == "OR" || w == "AND" {
			continue
		}
		neg := strings.HasPrefix(w, "-")
		k, v, ok := strings.Cut(strings.TrimPrefix(w, "-"), ":")
		if !ok {
			words = append(words, strings.ToLower(w))
			continue
		}
		conds = append(conds, cond{neg, strings.ToLower(k), v})
	}
	match := func(r *repo, iss *issue) bool {
		for _, c := range conds {
			var ok bool
			switch v := strings.ToLower(c.val); c.key {
			case "repo":
				ok = strings.EqualFold(r.fullName(), c.val)
			case "org", "user", "owner":
				ok = strings.EqualFold(r.owner.login, c.val)
			case "is", "type", "state":
				switch v {
				case "pr", "pull-request", "pullrequest":
					ok = iss.pr != nil
				case "issue":
					ok = iss.pr == nil
				case "open", "closed":
					ok = iss.state == v
				case "merged":
					ok = iss.pr != nil && iss.pr.merged
				case "unmerged":
					ok = iss.pr != nil && !iss.pr.merged
				case "draft":
					ok = iss.pr != nil && iss.pr.draft
				default:
					ok = true
				}
			case "draft":
				ok = iss.pr != nil && iss.pr.draft == (v == "true")
			case "author":
				ok = strings.EqualFold(iss.user.login, c.val)
			case "assignee":
				ok = hasAssignee(iss, c.val)
			case "no":
				switch v {
				case "assignee":
					ok = len(iss.assignees) == 0
				case "label":
					ok = len(iss.labels) == 0
				default:
					ok = true
				}
			case "label":
				ok = false
				for _, name := range strings.Split(c.val, ",") {
					ok = ok || hasLabels(iss, []string{name})
				}
			case "base":
				ok = iss.pr != nil && iss.pr.baseRef == c.val
			case "head":
				ok = iss.pr != nil && iss.pr.headRef == c.val
			case "mentions":
				ok = mentions(iss, c.val)
			case "commenter":
				ok = commented(iss, c.val)
			case "involves":
				ok = strings.EqualFold(iss.user.login, c.val) || hasAssignee(iss, c.val) || mentions(iss, c.val) || commented(iss, c.val)
			case "review-requested":
				ok = false
				if iss.pr != nil {
					for _, u := range iss.pr.requested {
						ok = ok || strings.EqualFold(u.login, c.val)
					}
				}
			case "reviewed-by":
				ok = false
				if iss.pr != nil {
					for _, rv := range iss.pr.reviews {
						ok = ok || strings.EqualFold(rv.user.login, c.val)
					}
				}
			case "review":
				ok = iss.pr != nil && strings.EqualFold(strings.ReplaceAll(reviewDecision(iss.pr), "_", "-"), map[string]string{"approved": "approved", "changes_requested": "changes-requested", "none": ""}[v])
			case "in":
				ok = true
			default:
				ok = true // sort:, milestone: and the like
			}
			if ok == c.neg {
				return false
			}
		}
		text := strings.ToLower(iss.title + "\n" + iss.body)
		for _, w := range words {
			if !strings.Contains(text, w) {
				return false
			}
		}
		return true
	}
	var hits []searchHit
	for _, r := range e.repos {
		if !tok.canSee(r) {
			continue
		}
		for _, iss := range r.issues {
			if match(r, iss) {
				hits = append(hits, searchHit{r, iss})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i].iss, hits[j].iss
		if !a.createdAt.Equal(b.createdAt) {
			return a.createdAt.After(b.createdAt)
		}
		if a.number != b.number {
			return a.number > b.number
		}
		return hits[i].r.id > hits[j].r.id
	})
	return hits
}

// commented is whether login commented on iss or, for a PR, on its diff.
func commented(iss *issue, login string) bool {
	for _, c := range iss.comments {
		if strings.EqualFold(c.user.login, login) {
			return true
		}
	}
	if iss.pr != nil {
		for _, rc := range iss.pr.comments {
			if rc.review.state != "PENDING" && strings.EqualFold(rc.user.login, login) {
				return true
			}
		}
	}
	return false
}

// ---- commits and checks ----

func (e *Emulator) prCommits(r *repo, p *pull) []string {
	mb := e.prMergeBase(r, p)
	if mb == "" {
		return nil
	}
	out, err := e.runGit(r.gitDir, nil, nil, "rev-list", "--reverse", mb+".."+p.headSHA)
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}

func rollupState(st CheckState, runs []*checkRun, sts []*commitStatus) any {
	if len(runs) == 0 && len(sts) == 0 {
		return nil
	}
	return map[CheckState]string{ChecksPending: "PENDING", ChecksSuccess: "SUCCESS", ChecksFailure: "FAILURE"}[st]
}

func (g gCommit) contexts(x *gqlExec, args map[string]any) gqlNode {
	var items []any
	for _, cr := range latestCheckRuns(g.r, g.sha) {
		items = append(items, gqlNode{"CheckRun", gCheck{g.r, cr, g.pr}})
	}
	for _, s := range latestStatuses(g.r, g.sha) {
		items = append(items, gqlNode{"StatusContext", gStatus{g.r, s, g.pr}})
	}
	return conn("StatusCheckRollupContextConnection", items, args)
}

// commitRollup is a commit's statusCheckRollup: nil without checks.
func commitRollup(g gCommit) any {
	if len(latestCheckRuns(g.r, g.sha)) == 0 && len(latestStatuses(g.r, g.sha)) == 0 {
		return nil
	}
	return gqlNode{"StatusCheckRollup", g}
}

// changeType is a PR file's status as GraphQL's PatchStatus names it.
func changeType(status string) string {
	if status == "removed" {
		return "DELETED"
	}
	return strings.ToUpper(status)
}

// ---- the schema ----

func init() {
	gqlImplements["User"] = []string{"Actor", "Assignee", "RequestedReviewer", "Node", "RepositoryOwner", "UniformResourceLocatable"}
	gqlImplements["Bot"] = []string{"Actor", "Assignee", "RequestedReviewer", "Node", "UniformResourceLocatable"}
	gqlImplements["Organization"] = []string{"Actor", "Node", "RepositoryOwner", "UniformResourceLocatable"}
	gqlImplements["Issue"] = []string{"Node", "Assignable", "Closable", "Comment", "Labelable", "Lockable", "SearchResultItem", "UniformResourceLocatable", "IssueOrPullRequest"}
	gqlImplements["PullRequest"] = []string{"Node", "Assignable", "Closable", "Comment", "Labelable", "Lockable", "SearchResultItem", "UniformResourceLocatable", "IssueOrPullRequest"}
	gqlImplements["CheckRun"] = []string{"Node", "StatusCheckRollupContext"}
	gqlImplements["StatusContext"] = []string{"Node", "StatusCheckRollupContext"}

	gqlType("Query", map[string]gqlResolver{
		"viewer": func(x *gqlExec, _ any, _ map[string]any) (any, error) { return userNode(x.c.tok.user), nil },
		"repository": func(x *gqlExec, _ any, a map[string]any) (any, error) {
			r := x.e.repoFor(strArg(a, "owner"), strArg(a, "name"))
			if r == nil || !x.c.tok.canSee(r) {
				return nil, gqlErrorf("NOT_FOUND", "Could not resolve to a Repository with the name '%s/%s'.", strArg(a, "owner"), strArg(a, "name"))
			}
			x.c.tok = x.c.tok.on(r)
			return gqlNode{"Repository", r}, nil
		},
		"node": func(x *gqlExec, _ any, a map[string]any) (any, error) {
			n, _, err := x.visible(strArg(a, "id"))
			if err != nil {
				return nil, err
			}
			return n, nil
		},
		"nodes": func(x *gqlExec, _ any, a map[string]any) (any, error) {
			out := []any{}
			for _, id := range strListArg(a, "ids") {
				n, _, err := x.visible(id)
				if err != nil {
					return nil, err
				}
				out = append(out, n)
			}
			return out, nil
		},
		"user": func(x *gqlExec, _ any, a map[string]any) (any, error) {
			u := x.e.users[strings.ToLower(strArg(a, "login"))]
			if u == nil || u.typ != "User" {
				return nil, gqlErrorf("NOT_FOUND", "Could not resolve to a User with the login of '%s'.", strArg(a, "login"))
			}
			return userNode(u), nil
		},
		"organization": func(x *gqlExec, _ any, a map[string]any) (any, error) {
			u := x.e.users[strings.ToLower(strArg(a, "login"))]
			if u == nil || u.typ != "Organization" {
				return nil, gqlErrorf("NOT_FOUND", "Could not resolve to an Organization with the login of '%s'.", strArg(a, "login"))
			}
			return userNode(u), nil
		},
		"repositoryOwner": func(x *gqlExec, _ any, a map[string]any) (any, error) {
			return userNode(x.e.users[strings.ToLower(strArg(a, "login"))]), nil
		},
		"search": func(x *gqlExec, _ any, a map[string]any) (any, error) { return x.search(a) },
	})

	gqlType("SearchResultItemConnection", map[string]gqlResolver{
		"issueCount": val(func(c *gqlConn) any { return len(c.items) }),
	})

	actorFields := map[string]gqlResolver{
		"id": val(func(u *user) any {
			return nodeID(map[string]string{"Organization": "O"}[u.typ]+map[bool]string{true: "U"}[u.typ != "Organization"], u.id)
		}),
		"databaseId": val(func(u *user) any { return u.id }),
		"login":      val(func(u *user) any { return u.login }),
		"name":       constant(nil),
		"email":      constant(""),
		"url": on(func(x *gqlExec, u *user, _ map[string]any) (any, error) {
			return x.e.userJSON(u).(obj)["html_url"], nil
		}),
		"avatarUrl": on(func(x *gqlExec, u *user, _ map[string]any) (any, error) {
			return x.e.userJSON(u).(obj)["avatar_url"], nil
		}),
		"organizations": func(x *gqlExec, src any, a map[string]any) (any, error) {
			u := src.(*user)
			seen := map[*user]bool{}
			var items []any
			for _, r := range x.e.repos {
				if r.owner.typ == "Organization" && !seen[r.owner] && r.collaborators[strings.ToLower(u.login)] != "" {
					seen[r.owner] = true
					items = append(items, userNode(r.owner))
				}
			}
			return conn("OrganizationConnection", items, a), nil
		},
	}
	gqlType("User", actorFields)
	gqlType("Bot", actorFields)
	gqlType("Organization", actorFields)

	gqlType("Repository", map[string]gqlResolver{
		"id":            val(func(r *repo) any { return nodeID("R", r.id) }),
		"databaseId":    val(func(r *repo) any { return r.id }),
		"name":          val(func(r *repo) any { return r.name }),
		"nameWithOwner": val(func(r *repo) any { return r.fullName() }),
		"owner":         val(func(r *repo) any { return userNode(r.owner) }),
		"url":           on(func(x *gqlExec, r *repo, _ map[string]any) (any, error) { return x.e.html() + "/" + r.fullName(), nil }),
		"sshUrl":        on(func(x *gqlExec, r *repo, _ map[string]any) (any, error) { return x.e.repoJSON(r)["ssh_url"], nil }),
		"description":   constant(""),
		"homepageUrl":   constant(""),
		"isPrivate":     val(func(r *repo) any { return r.private }),
		"visibility": val(func(r *repo) any {
			if r.private {
				return "PRIVATE"
			}
			return "PUBLIC"
		}),
		"isFork": constant(false), "isArchived": constant(false), "isMirror": constant(false), "isTemplate": constant(false),
		"isEmpty":          constant(false),
		"isInOrganization": val(func(r *repo) any { return r.owner.typ == "Organization" }),
		"parent":           constant(nil), "templateRepository": constant(nil), "mirrorUrl": constant(nil),
		"hasIssuesEnabled": constant(true), "hasWikiEnabled": constant(false), "hasProjectsEnabled": constant(false),
		"hasDiscussionsEnabled": constant(false),
		"mergeCommitAllowed":    constant(true), "squashMergeAllowed": constant(true), "rebaseMergeAllowed": constant(true),
		"deleteBranchOnMerge":      constant(false),
		"viewerDefaultMergeMethod": constant("MERGE"),
		"viewerDefaultCommitEmail": on(func(x *gqlExec, r *repo, _ map[string]any) (any, error) {
			return x.e.userIdentity(x.c.tok.user).email, nil
		}),
		"viewerPermission":    on(func(x *gqlExec, r *repo, _ map[string]any) (any, error) { return x.viewerPermission(r), nil }),
		"viewerCanAdminister": on(func(x *gqlExec, r *repo, _ map[string]any) (any, error) { return x.viewerPermission(r) == "ADMIN", nil }),
		"viewerHasStarred":    constant(false),
		"viewerSubscription":  constant("UNSUBSCRIBED"),
		"createdAt":           val(func(r *repo) any { return ts(r.createdAt) }),
		"pushedAt":            val(func(r *repo) any { return ts(r.pushedAt) }),
		"updatedAt":           val(func(r *repo) any { return ts(r.pushedAt) }),
		"archivedAt":          constant(nil),
		"forkCount":           constant(0), "stargazerCount": constant(0), "diskUsage": constant(0),
		"licenseInfo": constant(nil), "primaryLanguage": constant(nil), "latestRelease": constant(nil),
		"codeOfConduct": constant(nil), "contactLinks": constant([]any{}), "fundingLinks": constant([]any{}),
		"issueTemplates": constant([]any{}), "pullRequestTemplates": constant([]any{}),
		"watchers": emptyConn("UserConnection"), "repositoryTopics": emptyConn("RepositoryTopicConnection"),
		"languages": emptyConn("LanguageConnection"), "milestones": emptyConn("MilestoneConnection"),
		"projects": emptyConn("ProjectConnection"), "projectsV2": emptyConn("ProjectV2Connection"),
		"milestone":        constant(nil),
		"defaultBranchRef": val(func(r *repo) any { return gqlNode{"Ref", gRef{r, r.defaultBranch}} }),
		"ref": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) {
			name := strings.TrimPrefix(strArg(a, "qualifiedName"), "refs/heads/")
			if x.e.branchSHA(r.gitDir, name) == "" {
				return nil, nil
			}
			return gqlNode{"Ref", gRef{r, name}}, nil
		}),
		"issue": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) {
			n, _ := intArg(a, "number")
			iss := r.issue(n)
			if iss == nil || iss.pr != nil {
				return nil, gqlErrorf("NOT_FOUND", "Could not resolve to an Issue with the number of %d.", n)
			}
			return issueNode(r, iss), nil
		}),
		"pullRequest": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) {
			n, _ := intArg(a, "number")
			iss := r.issue(n)
			if iss == nil || iss.pr == nil {
				return nil, gqlErrorf("NOT_FOUND", "Could not resolve to a PullRequest with the number of %d.", n)
			}
			return issueNode(r, iss), nil
		}),
		"issueOrPullRequest": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) {
			n, _ := intArg(a, "number")
			iss := r.issue(n)
			if iss == nil {
				return nil, gqlErrorf("NOT_FOUND", "Could not resolve to an issue or pull request with the number of %d.", n)
			}
			return issueNode(r, iss), nil
		}),
		"issues":       on(func(x *gqlExec, r *repo, a map[string]any) (any, error) { return x.repoIssues(r, a, false), nil }),
		"pullRequests": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) { return x.repoIssues(r, a, true), nil }),
		"labels": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) {
			var ls []*label
			q := strings.ToLower(strArg(a, "query"))
			for _, l := range r.labels {
				if q == "" || strings.Contains(strings.ToLower(l.name), q) {
					ls = append(ls, l)
				}
			}
			sort.Slice(ls, func(i, j int) bool { return strings.ToLower(ls[i].name) < strings.ToLower(ls[j].name) })
			items := make([]any, len(ls))
			for i, l := range ls {
				items[i] = gqlNode{"Label", gLabel{r, l}}
			}
			return conn("LabelConnection", items, a), nil
		}),
		"label": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) {
			if l := r.labels[strings.ToLower(strArg(a, "name"))]; l != nil {
				return gqlNode{"Label", gLabel{r, l}}, nil
			}
			return nil, nil
		}),
		"assignableUsers":  on(func(x *gqlExec, r *repo, a map[string]any) (any, error) { return x.repoUsers(r, a), nil }),
		"mentionableUsers": on(func(x *gqlExec, r *repo, a map[string]any) (any, error) { return x.repoUsers(r, a), nil }),
		"collaborators":    on(func(x *gqlExec, r *repo, a map[string]any) (any, error) { return x.repoUsers(r, a), nil }),
	})

	gqlType("Ref", map[string]gqlResolver{
		"name":   val(func(g gRef) any { return g.name }),
		"prefix": constant("refs/heads/"),
		"id": val(func(g gRef) any {
			return base64.StdEncoding.EncodeToString([]byte("0REF" + g.r.fullName() + ":" + g.name))
		}),
		"target": on(func(x *gqlExec, g gRef, _ map[string]any) (any, error) {
			return gqlNode{"Commit", gCommit{r: g.r, sha: x.e.branchSHA(g.r.gitDir, g.name)}}, nil
		}),
		"branchProtectionRule": constant(nil),
		"refUpdateRule":        constant(nil),
	})

	gqlType("Label", map[string]gqlResolver{
		"id":          val(func(g gLabel) any { return nodeID("LA", g.l.id) }),
		"name":        val(func(g gLabel) any { return g.l.name }),
		"color":       val(func(g gLabel) any { return g.l.color }),
		"description": val(func(g gLabel) any { return g.l.description }),
		"isDefault":   constant(false),
		"url": on(func(x *gqlExec, g gLabel, _ map[string]any) (any, error) {
			return x.e.html() + "/" + g.r.fullName() + "/labels/" + g.l.name, nil
		}),
		"createdAt": constant(nil), "updatedAt": constant(nil),
	})

	issueFields := map[string]gqlResolver{
		"id":             val(func(g gIssue) any { return g.id() }),
		"databaseId":     val(func(g gIssue) any { return g.iss.id }),
		"fullDatabaseId": val(func(g gIssue) any { return strconv.FormatInt(g.iss.id, 10) }),
		"number":         val(func(g gIssue) any { return g.iss.number }),
		"title":          val(func(g gIssue) any { return g.iss.title }),
		"body":           val(func(g gIssue) any { return g.iss.body }),
		"bodyText":       val(func(g gIssue) any { return g.iss.body }),
		"url":            on(func(x *gqlExec, g gIssue, _ map[string]any) (any, error) { return x.e.issueURL(g.r, g.iss), nil }),
		"resourcePath": val(func(g gIssue) any {
			return fmt.Sprintf("/%s/%s/%d", g.r.fullName(), map[bool]string{true: "pull", false: "issues"}[g.iss.pr != nil], g.iss.number)
		}),
		"state":                          val(func(g gIssue) any { return stateOf(g.iss) }),
		"stateReason":                    val(func(g gIssue) any { return upper(g.iss.stateReason) }),
		"closed":                         val(func(g gIssue) any { return g.iss.state == "closed" }),
		"closedAt":                       val(func(g gIssue) any { return tsAny(g.iss.closedAt) }),
		"createdAt":                      val(func(g gIssue) any { return ts(g.iss.createdAt) }),
		"updatedAt":                      val(func(g gIssue) any { return ts(g.iss.updatedAt) }),
		"locked":                         constant(false),
		"isPinned":                       constant(false),
		"author":                         val(func(g gIssue) any { return userNode(g.iss.user) }),
		"authorAssociation":              val(func(g gIssue) any { return authorAssociation(g.r, g.iss.user) }),
		"viewerDidAuthor":                on(func(x *gqlExec, g gIssue, _ map[string]any) (any, error) { return g.iss.user == x.c.tok.user, nil }),
		"repository":                     val(func(g gIssue) any { return gqlNode{"Repository", g.r} }),
		"milestone":                      constant(nil),
		"issueType":                      constant(nil),
		"parent":                         constant(nil),
		"subIssuesSummary":               constant(obj{"total": 0, "completed": 0, "percentCompleted": 0}),
		"projectCards":                   emptyConn("ProjectCardConnection"),
		"projectItems":                   emptyConn("ProjectV2ItemConnection"),
		"subIssues":                      emptyConn("IssueConnection"),
		"blockedBy":                      emptyConn("IssueConnection"),
		"blocking":                       emptyConn("IssueConnection"),
		"closedByPullRequestsReferences": emptyConn("PullRequestConnection"),
		"closingIssuesReferences":        emptyConn("IssueConnection"),
		"timelineItems":                  emptyConn("IssueTimelineItemsConnection"),
		"labels": on(func(x *gqlExec, g gIssue, a map[string]any) (any, error) {
			items := make([]any, len(g.iss.labels))
			for i, l := range g.iss.labels {
				items[i] = gqlNode{"Label", gLabel{g.r, l}}
			}
			return conn("LabelConnection", items, a), nil
		}),
		"assignees": on(func(x *gqlExec, g gIssue, a map[string]any) (any, error) {
			items := make([]any, len(g.iss.assignees))
			for i, u := range g.iss.assignees {
				items[i] = userNode(u)
			}
			return conn("UserConnection", items, a), nil
		}),
		"assignedActors": on(func(x *gqlExec, g gIssue, a map[string]any) (any, error) {
			items := make([]any, len(g.iss.assignees))
			for i, u := range g.iss.assignees {
				items[i] = userNode(u)
			}
			return conn("AssigneeConnection", items, a), nil
		}),
		"comments": on(func(x *gqlExec, g gIssue, a map[string]any) (any, error) {
			items := make([]any, len(g.iss.comments))
			for i, c := range g.iss.comments {
				items[i] = gqlNode{"IssueComment", gComment{g.r, g.iss, c}}
			}
			return conn("IssueCommentConnection", items, a), nil
		}),
	}
	gqlType("Issue", issueFields)
	gqlType("PullRequest", issueFields)

	pr := func(fn func(x *gqlExec, g gIssue, p *pull, a map[string]any) any) gqlResolver {
		return on(func(x *gqlExec, g gIssue, a map[string]any) (any, error) { return fn(x, g, g.iss.pr, a), nil })
	}
	gqlType("PullRequest", map[string]gqlResolver{
		"headRefName": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return p.headRef }),
		"headRefOid":  pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return p.headSHA }),
		"baseRefName": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return p.baseRef }),
		"baseRefOid": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			if p.baseAtMerge != "" {
				return p.baseAtMerge
			}
			return x.e.branchSHA(g.r.gitDir, p.baseRef)
		}),
		"headRef": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			if x.e.branchSHA(g.r.gitDir, p.headRef) == "" {
				return nil
			}
			return gqlNode{"Ref", gRef{g.r, p.headRef}}
		}),
		"baseRef":             pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return gqlNode{"Ref", gRef{g.r, p.baseRef}} }),
		"headRepository":      pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return gqlNode{"Repository", g.r} }),
		"headRepositoryOwner": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return userNode(g.r.owner) }),
		"baseRepository":      pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return gqlNode{"Repository", g.r} }),
		"isCrossRepository":   constant(false),
		"maintainerCanModify": constant(false),
		"isDraft":             pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return p.draft }),
		"merged":              pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return p.merged }),
		"mergedAt":            pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return tsAny(p.mergedAt) }),
		"mergedBy":            pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return userNode(p.mergedBy) }),
		"mergeCommit": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			if p.mergeSHA == "" {
				return nil
			}
			return gqlNode{"Commit", gCommit{r: g.r, sha: p.mergeSHA}}
		}),
		"potentialMergeCommit": constant(nil),
		"autoMergeRequest":     constant(nil),
		"mergeable": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			if p.merged || g.iss.state != "open" {
				return "UNKNOWN"
			}
			ok, st := x.e.mergeState(g.r, g.iss)
			switch {
			case st == "unknown":
				return "UNKNOWN"
			case !ok:
				return "CONFLICTING"
			}
			return "MERGEABLE"
		}),
		"mergeStateStatus": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			_, st := x.e.mergeState(g.r, g.iss)
			return strings.ToUpper(st)
		}),
		"reviewDecision": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return upper(reviewDecision(p)) }),
		"isInMergeQueue": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any { return p.queue != nil }),
		// false, so gh pr merge merges at once; the queue is only for enqueuePullRequest.
		"isMergeQueueEnabled": constant(false),
		"mergeQueueEntry": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			if p.queue == nil {
				return nil
			}
			return queueNode(g)
		}),
		"additions": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			files, _ := x.e.prFiles(g.r, p)
			n := 0
			for _, f := range files {
				n += f.additions
			}
			return n
		}),
		"deletions": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			files, _ := x.e.prFiles(g.r, p)
			n := 0
			for _, f := range files {
				n += f.deletions
			}
			return n
		}),
		"changedFiles": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			files, _ := x.e.prFiles(g.r, p)
			return len(files)
		}),
		"files": pr(func(x *gqlExec, g gIssue, p *pull, a map[string]any) any {
			files, _ := x.e.prFiles(g.r, p)
			var items []any
			for _, f := range files {
				items = append(items, obj{"__typename": "PullRequestChangedFile", "path": f.filename, "additions": f.additions,
					"deletions": f.deletions, "changeType": changeType(f.status),
					"viewerViewedState": "UNVIEWED"})
			}
			return conn("PullRequestChangedFileConnection", items, a)
		}),
		"commits": pr(func(x *gqlExec, g gIssue, p *pull, a map[string]any) any {
			var items []any
			for _, sha := range x.e.prCommits(g.r, p) {
				items = append(items, obj{"__typename": "PullRequestCommit", "commit": gqlNode{"Commit", gCommit{g.r, sha, g.iss}}})
			}
			return conn("PullRequestCommitConnection", items, a)
		}),
		"reviews": pr(func(x *gqlExec, g gIssue, p *pull, a map[string]any) any {
			var items []any
			for _, rv := range p.reviews {
				if st := strListArg(a, "states"); len(st) > 0 && !slices.Contains(st, rv.state) {
					continue
				}
				items = append(items, gqlNode{"PullRequestReview", gReview{g.r, g.iss, rv}})
			}
			return conn("PullRequestReviewConnection", items, a)
		}),
		"latestReviews": pr(func(x *gqlExec, g gIssue, p *pull, a map[string]any) any {
			last := map[*user]*review{}
			var order []*user
			for _, rv := range p.reviews {
				if _, ok := last[rv.user]; !ok {
					order = append(order, rv.user)
				}
				last[rv.user] = rv
			}
			var items []any
			for _, u := range order {
				items = append(items, gqlNode{"PullRequestReview", gReview{g.r, g.iss, last[u]}})
			}
			return conn("PullRequestReviewConnection", items, a)
		}),
		"latestOpinionatedReviews": pr(func(x *gqlExec, g gIssue, p *pull, a map[string]any) any {
			last := map[*user]*review{}
			var order []*user
			for _, rv := range p.reviews {
				if rv.state == "COMMENTED" {
					continue
				}
				if _, ok := last[rv.user]; !ok {
					order = append(order, rv.user)
				}
				last[rv.user] = rv
			}
			var items []any
			for _, u := range order {
				items = append(items, gqlNode{"PullRequestReview", gReview{g.r, g.iss, last[u]}})
			}
			return conn("PullRequestReviewConnection", items, a)
		}),
		"reviewRequests": pr(func(x *gqlExec, g gIssue, p *pull, a map[string]any) any {
			var items []any
			for _, u := range p.requested {
				items = append(items, obj{"__typename": "ReviewRequest", "requestedReviewer": userNode(u), "asCodeOwner": false})
			}
			return conn("ReviewRequestConnection", items, a)
		}),
		"statusCheckRollup": pr(func(x *gqlExec, g gIssue, p *pull, _ map[string]any) any {
			return commitRollup(gCommit{g.r, p.headSHA, g.iss})
		}),
	})

	gqlType("Commit", map[string]gqlResolver{
		"oid":            val(func(g gCommit) any { return g.sha }),
		"abbreviatedOid": val(func(g gCommit) any { return g.sha[:min(7, len(g.sha))] }),
		"id":             val(func(g gCommit) any { return base64.StdEncoding.EncodeToString([]byte("0C" + g.sha)) }),
		"url": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			return x.e.html() + "/" + g.r.fullName() + "/commit/" + g.sha, nil
		}),
		"messageHeadline": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			return ci.subject, nil
		}),
		"messageBody": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			_, body, _ := strings.Cut(strings.TrimRight(ci.message, "\n"), "\n")
			return strings.TrimLeft(body, "\n"), nil
		}),
		"message": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			return strings.TrimRight(ci.message, "\n"), nil
		}),
		"committedDate": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			return ts(ci.committer.when), nil
		}),
		"authoredDate": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			return ts(ci.author.when), nil
		}),
		"authors": on(func(x *gqlExec, g gCommit, a map[string]any) (any, error) {
			ci, _ := x.e.commitInfo(g.r.gitDir, g.sha)
			var u any
			if usr := x.e.users[strings.ToLower(ci.author.name)]; usr != nil {
				u = userNode(usr)
			}
			return conn("GitActorConnection", []any{obj{"__typename": "GitActor", "name": ci.author.name, "email": ci.author.email, "user": u}}, a), nil
		}),
		"statusCheckRollup": val(func(g gCommit) any { return commitRollup(g) }),
	})

	gqlType("StatusCheckRollup", map[string]gqlResolver{
		"state": on(func(x *gqlExec, g gCommit, _ map[string]any) (any, error) {
			st, _ := x.e.mergeChecks(g.r, g.sha)
			return rollupState(st, latestCheckRuns(g.r, g.sha), latestStatuses(g.r, g.sha)), nil
		}),
		"contexts": on(func(x *gqlExec, g gCommit, a map[string]any) (any, error) { return g.contexts(x, a), nil }),
	})

	isRequired := func(r *repo, name string) bool { return slices.Contains(r.requiredChecks, name) }
	gqlType("CheckRun", map[string]gqlResolver{
		"id":          val(func(g gCheck) any { return nodeID("CR", g.cr.id) }),
		"databaseId":  val(func(g gCheck) any { return g.cr.id }),
		"name":        val(func(g gCheck) any { return g.cr.name }),
		"status":      val(func(g gCheck) any { return strings.ToUpper(g.cr.status) }),
		"conclusion":  val(func(g gCheck) any { return upper(g.cr.conclusion) }),
		"startedAt":   val(func(g gCheck) any { return ts(g.cr.startedAt) }),
		"completedAt": val(func(g gCheck) any { return tsAny(g.cr.completedAt) }),
		"title":       val(func(g gCheck) any { return g.cr.title }),
		"summary":     val(func(g gCheck) any { return g.cr.summary }),
		"detailsUrl": on(func(x *gqlExec, g gCheck, _ map[string]any) (any, error) {
			if g.cr.detailsURL != "" {
				return g.cr.detailsURL, nil
			}
			return x.e.checkRunJSON(g.r, g.cr)["html_url"], nil
		}),
		"url": on(func(x *gqlExec, g gCheck, _ map[string]any) (any, error) {
			return x.e.checkRunJSON(g.r, g.cr)["html_url"], nil
		}),
		"isRequired": val(func(g gCheck) any { return isRequired(g.r, g.cr.name) }),
		"checkSuite": val(func(g gCheck) any { return gqlNode{"CheckSuite", g} }),
	})
	gqlType("CheckSuite", map[string]gqlResolver{
		"id": val(func(g gCheck) any { return nodeID("CS", g.cr.suiteID) }),
		"workflowRun": val(func(g gCheck) any {
			if ru := g.r.run(g.cr.runID); ru != nil {
				return gqlNode{"WorkflowRun", gRun{g.r, ru}}
			}
			return nil
		}),
		"app": constant(obj{"__typename": "App", "name": "GitHub Actions", "slug": "github-actions"}),
	})
	gqlType("WorkflowRun", map[string]gqlResolver{
		"id":         val(func(g gRun) any { return nodeID("WFR", g.ru.id) }),
		"databaseId": val(func(g gRun) any { return g.ru.id }),
		"runNumber":  val(func(g gRun) any { return g.ru.runNumber }),
		"event":      val(func(g gRun) any { return g.ru.event }),
		"url": on(func(x *gqlExec, g gRun, _ map[string]any) (any, error) {
			return fmt.Sprintf("%s/%s/actions/runs/%d", x.e.html(), g.r.fullName(), g.ru.id), nil
		}),
		"workflow": val(func(g gRun) any {
			return obj{"__typename": "Workflow", "name": g.ru.name, "databaseId": g.ru.workflowID}
		}),
	})
	gqlType("StatusContext", map[string]gqlResolver{
		"id":          val(func(g gStatus) any { return nodeID("SC", g.s.id) }),
		"context":     val(func(g gStatus) any { return g.s.context }),
		"state":       val(func(g gStatus) any { return strings.ToUpper(g.s.state) }),
		"targetUrl":   val(func(g gStatus) any { return g.s.targetURL }),
		"description": val(func(g gStatus) any { return g.s.description }),
		"createdAt":   val(func(g gStatus) any { return ts(g.s.createdAt) }),
		"isRequired":  val(func(g gStatus) any { return isRequired(g.r, g.s.context) }),
		"creator":     val(func(g gStatus) any { return userNode(g.s.creator) }),
	})

	gqlType("IssueComment", map[string]gqlResolver{
		"id":                  val(func(g gComment) any { return nodeID("IC", g.c.id) }),
		"databaseId":          val(func(g gComment) any { return g.c.id }),
		"body":                val(func(g gComment) any { return g.c.body }),
		"author":              val(func(g gComment) any { return userNode(g.c.user) }),
		"authorAssociation":   val(func(g gComment) any { return authorAssociation(g.r, g.c.user) }),
		"createdAt":           val(func(g gComment) any { return ts(g.c.createdAt) }),
		"updatedAt":           val(func(g gComment) any { return ts(g.c.updatedAt) }),
		"lastEditedAt":        val(func(g gComment) any { return map[bool]any{true: ts(g.c.updatedAt)}[g.c.updatedAt != g.c.createdAt] }),
		"includesCreatedEdit": val(func(g gComment) any { return !g.c.updatedAt.Equal(g.c.createdAt) }),
		"isMinimized":         constant(false),
		"minimizedReason":     constant(""),
		"url": on(func(x *gqlExec, g gComment, _ map[string]any) (any, error) {
			return x.e.commentJSON(g.r, g.iss, g.c)["html_url"], nil
		}),
		"viewerDidAuthor": on(func(x *gqlExec, g gComment, _ map[string]any) (any, error) { return g.c.user == x.c.tok.user, nil }),
		"viewerCanUpdate": constant(true),
		"viewerCanDelete": constant(true),
		"issue":           val(func(g gComment) any { return issueNode(g.r, g.iss) }),
		"pullRequest": val(func(g gComment) any {
			if g.iss.pr == nil {
				return nil
			}
			return issueNode(g.r, g.iss)
		}),
	})

	gqlType("PullRequestReview", map[string]gqlResolver{
		"id":                  val(func(g gReview) any { return nodeID("PRR", g.rv.id) }),
		"databaseId":          val(func(g gReview) any { return g.rv.id }),
		"author":              val(func(g gReview) any { return userNode(g.rv.user) }),
		"authorAssociation":   val(func(g gReview) any { return authorAssociation(g.r, g.rv.user) }),
		"body":                val(func(g gReview) any { return g.rv.body }),
		"state":               val(func(g gReview) any { return g.rv.state }),
		"submittedAt":         val(func(g gReview) any { return ts(g.rv.submittedAt) }),
		"createdAt":           val(func(g gReview) any { return ts(g.rv.submittedAt) }),
		"includesCreatedEdit": constant(false),
		"commit":              val(func(g gReview) any { return gqlNode{"Commit", gCommit{r: g.r, sha: g.rv.commitSHA}} }),
		"url": on(func(x *gqlExec, g gReview, _ map[string]any) (any, error) {
			return x.e.reviewJSON(g.r, g.iss, g.rv)["html_url"], nil
		}),
	})

	gqlType("MergeQueueEntry", map[string]gqlResolver{
		"id":                   val(func(g gQueue) any { return nodeID("MQE", g.iss.pr.id) }),
		"position":             val(func(g gQueue) any { return g.pos }),
		"state":                val(func(g gQueue) any { return g.state }),
		"enqueuedAt":           val(func(g gQueue) any { return ts(g.q.enqueuedAt) }),
		"enqueuer":             val(func(g gQueue) any { return userNode(g.q.by) }),
		"pullRequest":          val(func(g gQueue) any { return issueNode(g.r, g.iss) }),
		"jump":                 constant(false),
		"solo":                 constant(false),
		"estimatedTimeToMerge": constant(nil),
		"headCommit": val(func(g gQueue) any {
			if g.q.groupSHA == "" {
				return nil
			}
			return gqlNode{"Commit", gCommit{r: g.r, sha: g.q.groupSHA}}
		}),
		"baseCommit": val(func(g gQueue) any {
			if g.q.groupBase == "" {
				return nil
			}
			return gqlNode{"Commit", gCommit{r: g.r, sha: g.q.groupBase}}
		}),
	})

	gqlType("Mutation", gqlMutations())
}

// gQueue is a merge queue entry: a copy, so that a dequeued one still reads.
type gQueue struct {
	r     *repo
	iss   *issue
	q     queueEntry
	pos   int
	state string // QUEUED, AWAITING_CHECKS, MERGEABLE, UNMERGEABLE, or LOCKED once it left
}

func queueNode(g gIssue) any {
	q := g.iss.pr.queue
	if q == nil {
		return nil
	}
	pos := slices.Index(g.r.queue, g.iss) + 1
	state := "AWAITING_CHECKS"
	if q.groupSHA == "" {
		state = "QUEUED"
	}
	return gqlNode{"MergeQueueEntry", gQueue{g.r, g.iss, *q, pos, state}}
}

// repoUsers lists the people who may be assigned or asked to review: the
// owner and collaborators.
func (x *gqlExec) repoUsers(r *repo, a map[string]any) gqlNode {
	q := strings.ToLower(strArg(a, "query"))
	var us []*user
	for login := range r.collaborators {
		if u := x.e.users[login]; u != nil && (q == "" || strings.Contains(login, q)) {
			us = append(us, u)
		}
	}
	sort.Slice(us, func(i, j int) bool { return strings.ToLower(us[i].login) < strings.ToLower(us[j].login) })
	items := make([]any, len(us))
	for i, u := range us {
		items[i] = userNode(u)
	}
	return conn("UserConnection", items, a)
}

// ---- mutations ----

func gqlMutations() map[string]gqlResolver {
	// m wraps a mutation: it takes input, and returns the payload.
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
	issuePayload := func(key string, g gIssue) obj { return obj{key: issueNode(g.r, g.iss)} }

	// editIssue applies the fields updateIssue and updatePullRequest share.
	edit := func(x *gqlExec, g gIssue, in map[string]any) error {
		act := x.actor()
		ed := issueEdit{}
		if v, ok := in["title"].(string); ok {
			ed.title = &v
		}
		if v, ok := in["body"].(string); ok {
			ed.body = &v
		}
		if v, ok := in["state"].(string); ok {
			s := strings.ToLower(v)
			ed.state = &s
		}
		if err := x.e.editIssue(g.r, g.iss, act, ed); err != nil {
			return gqlFromREST(err)
		}
		if _, ok := in["labelIds"]; ok {
			names, err := x.labelNames(g.r, strListArg(in, "labelIds"))
			if err != nil {
				return err
			}
			x.e.setLabels(g.r, g.iss, act, names)
		}
		if _, ok := in["assigneeIds"]; ok {
			us, err := x.usersByIDs(strListArg(in, "assigneeIds"))
			if err != nil {
				return err
			}
			x.e.setAssignees(g.r, g.iss, act, us)
		}
		return nil
	}

	repoArg := func(x *gqlExec, in map[string]any) (*repo, error) {
		id := strArg(in, "repositoryId")
		n, r, err := x.visible(id)
		if err != nil {
			return nil, err
		}
		if n.typ != "Repository" {
			return nil, notResolvable(id)
		}
		return r, nil
	}

	return map[string]gqlResolver{
		"createIssue": m(func(x *gqlExec, in map[string]any) (obj, error) {
			r, err := repoArg(x, in)
			if err != nil {
				return nil, err
			}
			if err := x.need("issues"); err != nil {
				return nil, err
			}
			labels, err := x.labelNames(r, strListArg(in, "labelIds"))
			if err != nil {
				return nil, err
			}
			assignees, err := x.usersByIDs(strListArg(in, "assigneeIds"))
			if err != nil {
				return nil, err
			}
			iss, rerr := x.e.openIssue(r, x.actor(), strArg(in, "title"), strArg(in, "body"), labels)
			if rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			x.e.setAssignees(r, iss, x.actor(), assignees)
			return issuePayload("issue", gIssue{r, iss}), nil
		}),
		"updateIssue": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "id", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			if err := edit(x, g, in); err != nil {
				return nil, err
			}
			return issuePayload("issue", g), nil
		}),
		"closeIssue": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "issueId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			closed, reason := "closed", strings.ToLower(strArg(in, "stateReason"))
			if err := x.e.editIssue(g.r, g.iss, x.actor(), issueEdit{state: &closed, stateReason: &reason}); err != nil {
				return nil, gqlFromREST(err)
			}
			return issuePayload("issue", g), nil
		}),
		"reopenIssue": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "issueId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			open := "open"
			if err := x.e.editIssue(g.r, g.iss, x.actor(), issueEdit{state: &open}); err != nil {
				return nil, gqlFromREST(err)
			}
			return issuePayload("issue", g), nil
		}),
		"addComment": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "subjectId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			c, rerr := x.e.addComment(g.r, g.iss, x.actor(), strArg(in, "body"))
			if rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			node := gqlNode{"IssueComment", gComment{g.r, g.iss, c}}
			return obj{"commentEdge": obj{"node": node, "cursor": ""}, "subject": issueNode(g.r, g.iss), "timelineEdge": obj{"node": node}}, nil
		}),
		"updateIssueComment": m(func(x *gqlExec, in map[string]any) (obj, error) {
			id := strArg(in, "id")
			n, _, err := x.visible(id)
			if err != nil {
				return nil, err
			}
			g, ok := n.v.(gComment)
			if !ok {
				return nil, notResolvable(id)
			}
			if err := x.needIssue(gIssue{g.r, g.iss}); err != nil {
				return nil, err
			}
			if rerr := x.e.editComment(g.r, g.iss, g.c, x.actor(), strArg(in, "body")); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return obj{"issueComment": n}, nil
		}),
		"addLabelsToLabelable": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "labelableId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			names, err := x.labelNames(g.r, strListArg(in, "labelIds"))
			if err != nil {
				return nil, err
			}
			x.e.addLabels(g.r, g.iss, x.actor(), names)
			return issuePayload("labelable", g), nil
		}),
		"removeLabelsFromLabelable": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "labelableId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			names, err := x.labelNames(g.r, strListArg(in, "labelIds"))
			if err != nil {
				return nil, err
			}
			for _, n := range names {
				_ = x.e.removeLabel(g.r, g.iss, x.actor(), n)
			}
			return issuePayload("labelable", g), nil
		}),
		"addAssigneesToAssignable": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "assignableId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			us, err := x.usersByIDs(strListArg(in, "assigneeIds"))
			if err != nil {
				return nil, err
			}
			for _, u := range us {
				x.e.assign(g.r, g.iss, x.actor(), u)
			}
			return issuePayload("assignable", g), nil
		}),
		"removeAssigneesFromAssignable": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "assignableId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			us, err := x.usersByIDs(strListArg(in, "assigneeIds"))
			if err != nil {
				return nil, err
			}
			for _, u := range us {
				x.e.unassign(g.r, g.iss, x.actor(), u)
			}
			return issuePayload("assignable", g), nil
		}),
		"replaceActorsForAssignable": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "assignableId", false)
			if err != nil {
				return nil, err
			}
			if err := x.needIssue(g); err != nil {
				return nil, err
			}
			us, err := x.usersByLogins(strListArg(in, "actorLogins"))
			if err != nil {
				return nil, err
			}
			if ids := strListArg(in, "actorIds"); len(ids) > 0 {
				more, err := x.usersByIDs(ids)
				if err != nil {
					return nil, err
				}
				us = append(us, more...)
			}
			x.e.setAssignees(g.r, g.iss, x.actor(), us)
			return issuePayload("assignable", g), nil
		}),

		"createPullRequest": m(func(x *gqlExec, in map[string]any) (obj, error) {
			r, err := repoArg(x, in)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			draft, _ := in["draft"].(bool)
			iss, rerr := x.e.openPR(r, x.actor(), strArg(in, "title"), strArg(in, "body"), strArg(in, "headRefName"), strArg(in, "baseRefName"), draft)
			if rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return issuePayload("pullRequest", gIssue{r, iss}), nil
		}),
		"updatePullRequest": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			if b := strArg(in, "baseRefName"); b != "" {
				if rerr := x.e.setBase(g.r, g.iss, x.actor(), b); rerr != nil {
					return nil, gqlFromREST(rerr)
				}
			}
			if err := edit(x, g, in); err != nil {
				return nil, err
			}
			return issuePayload("pullRequest", g), nil
		}),
		"closePullRequest": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			closed := "closed"
			if rerr := x.e.editIssue(g.r, g.iss, x.actor(), issueEdit{state: &closed}); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return issuePayload("pullRequest", g), nil
		}),
		"reopenPullRequest": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			open := "open"
			if rerr := x.e.editIssue(g.r, g.iss, x.actor(), issueEdit{state: &open}); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return issuePayload("pullRequest", g), nil
		}),
		"markPullRequestReadyForReview": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			if rerr := x.e.setDraft(g.r, g.iss, x.actor(), false); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return issuePayload("pullRequest", g), nil
		}),
		"convertPullRequestToDraft": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			if rerr := x.e.setDraft(g.r, g.iss, x.actor(), true); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return issuePayload("pullRequest", g), nil
		}),
		"requestReviews": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			us, err := x.usersByIDs(strListArg(in, "userIds"))
			if err != nil {
				return nil, err
			}
			return x.requestReviews(g, us, in["union"] == true)
		}),
		"requestReviewsByLogin": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			us, err := x.usersByLogins(strListArg(in, "userLogins"))
			if err != nil {
				return nil, err
			}
			return x.requestReviews(g, us, in["union"] == true)
		}),
		"addPullRequestReview": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("pull_requests"); err != nil {
				return nil, err
			}
			rv, rerr := x.e.addReview(g.r, g.iss, x.actor(), strArg(in, "event"), strArg(in, "body"), strArg(in, "commitOID"), reviewDrafts(in))
			if rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return obj{"pullRequestReview": gqlNode{"PullRequestReview", gReview{g.r, g.iss, rv}}}, nil
		}),
		"mergePullRequest": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("contents"); err != nil {
				return nil, err
			}
			// Take the repo's git lock as REST's merge does: git lock
			// first, then e.mu.
			x.e.mu.Unlock()
			g.r.gitMu.Lock()
			x.e.mu.Lock()
			defer g.r.gitMu.Unlock()
			x.e.pushRace(g.r, g.iss)
			method := strings.ToLower(strArg(in, "mergeMethod"))
			_, rerr := x.e.mergePR(g.r, g.iss, x.actor(), strArg(in, "expectedHeadOid"), method, strArg(in, "commitHeadline"), strArg(in, "commitBody"))
			if rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return issuePayload("pullRequest", g), nil
		}),
		"enqueuePullRequest": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("contents"); err != nil {
				return nil, err
			}
			x.e.mu.Unlock()
			g.r.gitMu.Lock()
			x.e.mu.Lock()
			defer g.r.gitMu.Unlock()
			if rerr := x.e.enqueue(g.r, g.iss, x.actor(), strArg(in, "expectedHeadOid")); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			// The queue may have merged it already.
			entry := queueNode(g)
			if entry == nil {
				entry = gqlNode{"MergeQueueEntry", gQueue{g.r, g.iss, queueEntry{by: x.actor().user, enqueuedAt: x.e.clock.Now()}, 0, "LOCKED"}}
			}
			return obj{"mergeQueueEntry": entry}, nil
		}),
		"dequeuePullRequest": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "id", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("contents"); err != nil {
				return nil, err
			}
			x.e.mu.Unlock()
			g.r.gitMu.Lock()
			x.e.mu.Lock()
			defer g.r.gitMu.Unlock()
			entry := queueNode(g)
			if entry == nil {
				return nil, gqlErrorf("UNPROCESSABLE", "Pull request is not in the merge queue")
			}
			x.e.dequeue(g.r, g.iss, x.actor(), "MANUAL")
			x.e.advanceQueue(g.r)
			e := entry.(gqlNode)
			gq := e.v.(gQueue)
			gq.state = "LOCKED"
			return obj{"mergeQueueEntry": gqlNode{"MergeQueueEntry", gq}}, nil
		}),
		"updatePullRequestBranch": m(func(x *gqlExec, in map[string]any) (obj, error) {
			g, err := x.issueArg(in, "pullRequestId", true)
			if err != nil {
				return nil, err
			}
			if err := x.need("contents"); err != nil {
				return nil, err
			}
			x.e.mu.Unlock()
			g.r.gitMu.Lock()
			x.e.mu.Lock()
			defer g.r.gitMu.Unlock()
			if rerr := x.e.updateBranch(g.r, g.iss, x.actor(), strArg(in, "expectedHeadOid"), strings.ToLower(strArg(in, "updateMethod"))); rerr != nil {
				return nil, gqlFromREST(rerr)
			}
			return issuePayload("pullRequest", g), nil
		}),
	}
}

func (x *gqlExec) requestReviews(g gIssue, us []*user, union bool) (obj, error) {
	act := x.actor()
	want := map[*user]bool{}
	for _, u := range us {
		want[u] = true
	}
	if !union {
		for _, u := range append([]*user(nil), g.iss.pr.requested...) {
			if !want[u] {
				x.e.unrequestReview(g.r, g.iss, act, u)
			}
		}
	}
	for _, u := range us {
		if err := x.e.requestReview(g.r, g.iss, act, u); err != nil {
			return nil, gqlFromREST(err)
		}
	}
	return obj{"pullRequest": issueNode(g.r, g.iss)}, nil
}

// updateBranch brings the PR's base into its head branch, as the "Update
// branch" button does: method merge (default) or rebase. r.gitMu and e.mu
// must both be held.
func (e *Emulator) updateBranch(r *repo, iss *issue, act actor, expected, method string) *Error {
	p := iss.pr
	if p.merged || iss.state != "open" {
		return validationFailed(map[string]any{"resource": "PullRequest", "code": "custom", "message": "Pull request is closed"})
	}
	if expected != "" && expected != p.headSHA {
		return &Error{Status: http.StatusUnprocessableEntity, Message: "expected head sha didn't match current head ref."}
	}
	base := e.branchSHA(r.gitDir, p.baseRef)
	if e.mergeBase(r.gitDir, base, p.headSHA) == base {
		return nil // up to date
	}
	internal := func(err error) *Error { return &Error{Status: http.StatusInternalServerError, Message: err.Error()} }
	who := e.userIdentity(act.user)
	var newSHA string
	if method == "rebase" {
		list, err := e.runGit(r.gitDir, nil, nil, "rev-list", "--reverse", "--topo-order", "--no-merges", e.mergeBase(r.gitDir, base, p.headSHA)+".."+p.headSHA)
		if err != nil {
			return internal(err)
		}
		cur := base
		for _, c := range strings.Fields(list) {
			ci, err := e.commitInfo(r.gitDir, c)
			if err != nil {
				return internal(err)
			}
			tree, ok, err := e.mergeTrees(r.gitDir, ci.parents[0], cur, c)
			if err != nil {
				return internal(err)
			}
			if !ok {
				return validationFailed(map[string]any{"resource": "PullRequest", "code": "custom", "message": "merge conflict between base and head"})
			}
			if cur, err = e.commitTree(r.gitDir, tree, []string{cur}, ci.message, ci.author, who); err != nil {
				return internal(err)
			}
		}
		newSHA = cur
	} else {
		tree, ok, err := e.mergeTrees(r.gitDir, "", p.headSHA, base)
		if err != nil {
			return internal(err)
		}
		if !ok {
			return validationFailed(map[string]any{"resource": "PullRequest", "code": "custom", "message": "merge conflict between base and head"})
		}
		msg := fmt.Sprintf("Merge branch '%s' into %s\n", p.baseRef, p.headRef)
		if newSHA, err = e.commitTree(r.gitDir, tree, []string{p.headSHA, base}, msg, who, e.githubIdentity()); err != nil {
			return internal(err)
		}
	}
	before := e.refs(r.gitDir)
	if err := e.updateRef(r.gitDir, p.headRef, newSHA, p.headSHA); err != nil {
		return &Error{Status: http.StatusConflict, Message: "Head branch was modified. Review and try the merge again."}
	}
	e.refsChanged(r, act, before, e.refs(r.gitDir))
	return nil
}
