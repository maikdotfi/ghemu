package ghemu

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The JSON shapes GitHub returns and sends, built as maps. Fields Sofa reads
// are real; the rest are there so the shape matches GitHub's (checked
// against testdata/fixtures), with empty or fixed values.

type obj = map[string]any

func ts(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// tsZero is t, or null for the zero time.
func tsZero(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

func tsp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func nodeID(kind string, id int64) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("0%s%d", kind, id)))
}

func (e *Emulator) hostname() string {
	u, err := url.Parse(e.url)
	if err != nil || u.Hostname() == "" {
		return "ghemu.invalid"
	}
	return u.Hostname()
}

func (e *Emulator) userJSON(u *user) any {
	if u == nil {
		return nil
	}
	api, h := e.api(), e.html()
	ua := api + "/users/" + u.login
	o := obj{
		"login": u.login, "id": u.id, "node_id": nodeID("U", u.id),
		"avatar_url":          h + "/avatars/u/" + fmt.Sprint(u.id),
		"gravatar_id":         "",
		"url":                 ua,
		"html_url":            h + "/" + u.login,
		"followers_url":       ua + "/followers",
		"following_url":       ua + "/following{/other_user}",
		"gists_url":           ua + "/gists{/gist_id}",
		"starred_url":         ua + "/starred{/owner}{/repo}",
		"subscriptions_url":   ua + "/subscriptions",
		"organizations_url":   ua + "/orgs",
		"repos_url":           ua + "/repos",
		"events_url":          ua + "/events{/privacy}",
		"received_events_url": ua + "/received_events",
		"type":                u.typ,
		"user_view_type":      "public",
		"site_admin":          false,
	}
	if u.typ == "Bot" {
		o["html_url"] = h + "/apps/" + strings.TrimSuffix(u.login, "[bot]")
	}
	return o
}

func (e *Emulator) usersJSON(us []*user) []any {
	out := []any{}
	for _, u := range us {
		out = append(out, e.userJSON(u))
	}
	return out
}

func (e *Emulator) orgJSON(u *user) obj {
	api := e.api()
	oa := api + "/orgs/" + u.login
	return obj{
		"login": u.login, "id": u.id, "node_id": nodeID("O", u.id),
		"url": oa, "repos_url": oa + "/repos", "events_url": oa + "/events", "hooks_url": oa + "/hooks",
		"issues_url": oa + "/issues", "members_url": oa + "/members{/member}",
		"public_members_url": oa + "/public_members{/member}",
		"avatar_url":         e.html() + "/avatars/u/" + fmt.Sprint(u.id), "description": nil,
	}
}

func (e *Emulator) repoJSON(r *repo) obj {
	ra := e.api() + "/repos/" + r.fullName()
	h := e.html() + "/" + r.fullName()
	open := 0
	for _, i := range r.issues {
		if i.state == "open" {
			open++
		}
	}
	visibility := "private"
	if !r.private {
		visibility = "public"
	}
	o := obj{
		"id": r.id, "node_id": nodeID("R", r.id), "name": r.name, "full_name": r.fullName(),
		"private": r.private, "owner": e.userJSON(r.owner), "html_url": h, "description": nil, "fork": false,
		"url":               ra,
		"forks_url":         ra + "/forks",
		"keys_url":          ra + "/keys{/key_id}",
		"collaborators_url": ra + "/collaborators{/collaborator}",
		"teams_url":         ra + "/teams",
		"hooks_url":         ra + "/hooks",
		"issue_events_url":  ra + "/issues/events{/number}",
		"events_url":        ra + "/events",
		"assignees_url":     ra + "/assignees{/user}",
		"branches_url":      ra + "/branches{/branch}",
		"tags_url":          ra + "/tags",
		"blobs_url":         ra + "/git/blobs{/sha}",
		"git_tags_url":      ra + "/git/tags{/sha}",
		"git_refs_url":      ra + "/git/refs{/sha}",
		"trees_url":         ra + "/git/trees{/sha}",
		"statuses_url":      ra + "/statuses/{sha}",
		"languages_url":     ra + "/languages",
		"stargazers_url":    ra + "/stargazers",
		"contributors_url":  ra + "/contributors",
		"subscribers_url":   ra + "/subscribers",
		"subscription_url":  ra + "/subscription",
		"commits_url":       ra + "/commits{/sha}",
		"git_commits_url":   ra + "/git/commits{/sha}",
		"comments_url":      ra + "/comments{/number}",
		"issue_comment_url": ra + "/issues/comments{/number}",
		"contents_url":      ra + "/contents/{+path}",
		"compare_url":       ra + "/compare/{base}...{head}",
		"merges_url":        ra + "/merges",
		"archive_url":       ra + "/{archive_format}{/ref}",
		"downloads_url":     ra + "/downloads",
		"issues_url":        ra + "/issues{/number}",
		"pulls_url":         ra + "/pulls{/number}",
		"milestones_url":    ra + "/milestones{/number}",
		"notifications_url": ra + "/notifications{?since,all,participating}",
		"labels_url":        ra + "/labels{/name}",
		"releases_url":      ra + "/releases{/id}",
		"deployments_url":   ra + "/deployments",
		"created_at":        ts(r.createdAt), "updated_at": ts(r.pushedAt), "pushed_at": ts(r.pushedAt),
		"git_url":          "git://" + e.hostname() + "/" + r.fullName() + ".git",
		"ssh_url":          "git@" + e.hostname() + ":" + r.fullName() + ".git",
		"clone_url":        e.html() + "/" + r.fullName() + ".git",
		"svn_url":          h,
		"homepage":         nil,
		"size":             0,
		"stargazers_count": 0, "watchers_count": 0, "language": nil,
		"has_issues": true, "has_projects": false, "has_downloads": true, "has_wiki": false, "has_pages": false, "has_discussions": false,
		"has_pull_requests": true, "pull_request_creation_policy": "all",
		"forks_count": 0, "mirror_url": nil, "archived": false, "disabled": false,
		"open_issues_count": open, "license": nil, "allow_forking": false, "is_template": false,
		"web_commit_signoff_required": false, "topics": []any{}, "visibility": visibility,
		"forks": 0, "open_issues": open, "watchers": 0, "default_branch": r.defaultBranch,
		"allow_squash_merge": true, "allow_merge_commit": true, "allow_rebase_merge": true,
		"allow_auto_merge": false, "delete_branch_on_merge": false, "allow_update_branch": false,
		"use_squash_pr_title_as_default": false, "squash_merge_commit_title": "COMMIT_OR_PR_TITLE",
		"squash_merge_commit_message": "COMMIT_MESSAGES", "merge_commit_title": "MERGE_MESSAGE", "merge_commit_message": "PR_TITLE",
		"custom_properties": obj{},
		"network_count":     0, "subscribers_count": 0, "temp_clone_token": nil,
		"permissions": obj{"admin": false, "maintain": false, "push": true, "triage": true, "pull": true},
	}
	if r.owner.typ == "Organization" {
		o["organization"] = e.userJSON(r.owner)
	}
	return o
}

func labelJSON(e *Emulator, r *repo, l *label) obj {
	var desc any
	if l.description != "" {
		desc = l.description
	}
	return obj{
		"id": l.id, "node_id": nodeID("LA", l.id), "name": l.name, "color": l.color, "default": false, "description": desc,
		"url": e.api() + "/repos/" + r.fullName() + "/labels/" + url.PathEscape(l.name),
	}
}

func (e *Emulator) labelsJSON(r *repo, ls []*label) []any {
	out := []any{}
	for _, l := range ls {
		out = append(out, labelJSON(e, r, l))
	}
	return out
}

func authorAssociation(r *repo, u *user) string {
	if u == nil {
		return "NONE"
	}
	if strings.EqualFold(u.login, r.owner.login) {
		return "OWNER"
	}
	if _, ok := r.collaborators[strings.ToLower(u.login)]; ok {
		return "COLLABORATOR"
	}
	return "NONE"
}

func (e *Emulator) issueJSON(r *repo, iss *issue) obj {
	ra := e.api() + "/repos/" + r.fullName()
	ia := fmt.Sprintf("%s/issues/%d", ra, iss.number)
	kind := "issues"
	if iss.pr != nil {
		kind = "pull"
	}
	var body any
	if iss.body != "" {
		body = iss.body
	}
	var reason any
	if iss.stateReason != "" {
		reason = iss.stateReason
	}
	o := obj{
		"url": ia, "repository_url": ra, "labels_url": ia + "/labels{/name}", "comments_url": ia + "/comments",
		"events_url": ia + "/events", "timeline_url": ia + "/timeline",
		"html_url": fmt.Sprintf("%s/%s/%s/%d", e.html(), r.fullName(), kind, iss.number),
		"id":       iss.id, "node_id": nodeID("I", iss.id), "number": iss.number, "title": iss.title,
		"user": e.userJSON(iss.user), "labels": e.labelsJSON(r, iss.labels), "state": iss.state, "locked": false,
		"assignee": nil, "assignees": []any{}, "milestone": nil, "comments": len(iss.comments),
		"created_at": ts(iss.createdAt), "updated_at": ts(iss.updatedAt), "closed_at": tsp(iss.closedAt),
		"closed_by": e.userJSON(iss.closedBy), "author_association": authorAssociation(r, iss.user),
		"active_lock_reason": nil, "body": body, "reactions": reactionsJSON(ia, iss.reactions), "performed_via_github_app": nil,
		"state_reason": reason, "pinned_comment": nil, "type": nil,
		"sub_issues_summary":         obj{"total": 0, "completed": 0, "percent_completed": 0},
		"issue_dependencies_summary": obj{"blocked_by": 0, "blocking": 0, "total_blocked_by": 0, "total_blocking": 0},
		"issue_field_values":         []any{},
		// The issue's project status; ghemu has no projects.
		"status": nil,
	}
	if p := iss.pr; p != nil {
		pu := fmt.Sprintf("%s/%s/pull/%d", e.html(), r.fullName(), iss.number)
		o["pull_request"] = obj{
			"url": fmt.Sprintf("%s/pulls/%d", ra, iss.number), "html_url": pu,
			"diff_url": pu + ".diff", "patch_url": pu + ".patch", "merged_at": tsp(p.mergedAt),
		}
		o["draft"] = p.draft
	} else {
		o["draft"] = false
	}
	return o
}

func (e *Emulator) commentJSON(r *repo, iss *issue, c *comment) obj {
	ra := e.api() + "/repos/" + r.fullName()
	kind := "issues"
	if iss.pr != nil {
		kind = "pull"
	}
	cu := fmt.Sprintf("%s/issues/comments/%d", ra, c.id)
	return obj{
		"url": cu, "id": c.id, "node_id": nodeID("IC", c.id),
		"html_url":  fmt.Sprintf("%s/%s/%s/%d#issuecomment-%d", e.html(), r.fullName(), kind, iss.number, c.id),
		"issue_url": fmt.Sprintf("%s/issues/%d", ra, iss.number),
		"user":      e.userJSON(c.user), "created_at": ts(c.createdAt), "updated_at": ts(c.updatedAt),
		"author_association": authorAssociation(r, c.user), "body": c.body,
		"reactions": reactionsJSON(cu, c.reactions), "performed_via_github_app": nil, "pin": nil,
		"minimized": nil,
	}
}

func (e *Emulator) reviewJSON(r *repo, iss *issue, rv *review) obj {
	ra := e.api() + "/repos/" + r.fullName()
	ph := fmt.Sprintf("%s/%s/pull/%d", e.html(), r.fullName(), iss.number)
	return obj{
		"id": rv.id, "node_id": nodeID("PRR", rv.id), "user": e.userJSON(rv.user), "body": rv.body,
		"state": rv.state, "html_url": fmt.Sprintf("%s#pullrequestreview-%d", ph, rv.id),
		"pull_request_url":   fmt.Sprintf("%s/pulls/%d", ra, iss.number),
		"author_association": authorAssociation(r, rv.user), "submitted_at": tsZero(rv.submittedAt), "commit_id": rv.commitSHA,
		"_links": obj{"html": obj{"href": fmt.Sprintf("%s#pullrequestreview-%d", ph, rv.id)}, "pull_request": obj{"href": fmt.Sprintf("%s/pulls/%d", ra, iss.number)}},
	}
}

func (e *Emulator) branchJSON(r *repo, ref, sha string) obj {
	return obj{"label": r.owner.login + ":" + ref, "ref": ref, "sha": sha, "user": e.userJSON(r.owner), "repo": e.repoJSON(r)}
}

// pullJSON is a pull request: the list endpoint's simple shape, or with
// full the shape of GET /pulls/{n} and of webhook payloads.
func (e *Emulator) pullJSON(r *repo, iss *issue, full bool) obj {
	p := iss.pr
	ra := e.api() + "/repos/" + r.fullName()
	pa := fmt.Sprintf("%s/pulls/%d", ra, iss.number)
	ph := fmt.Sprintf("%s/%s/pull/%d", e.html(), r.fullName(), iss.number)
	ia := fmt.Sprintf("%s/issues/%d", ra, iss.number)
	baseSHA := p.baseAtMerge
	if baseSHA == "" {
		baseSHA = e.branchSHA(r.gitDir, p.baseRef)
	}
	var mergeSHA any
	if p.mergeSHA != "" {
		mergeSHA = p.mergeSHA
	}
	var body any
	if iss.body != "" {
		body = iss.body
	}
	o := obj{
		"url": pa, "id": p.id, "node_id": nodeID("PR", p.id), "html_url": ph,
		"diff_url": ph + ".diff", "patch_url": ph + ".patch", "issue_url": ia,
		"commits_url": pa + "/commits", "review_comments_url": pa + "/comments",
		"review_comment_url": ra + "/pulls/comments{/number}", "comments_url": ia + "/comments",
		"statuses_url": ra + "/statuses/" + p.headSHA,
		"number":       iss.number, "state": iss.state, "locked": false, "title": iss.title,
		"user": e.userJSON(iss.user), "body": body, "labels": e.labelsJSON(r, iss.labels),
		"milestone": nil, "active_lock_reason": nil,
		"created_at": ts(iss.createdAt), "updated_at": ts(iss.updatedAt), "closed_at": tsp(iss.closedAt),
		"merged_at": tsp(p.mergedAt), "merge_commit_sha": mergeSHA,
		"assignee": nil, "assignees": []any{}, "requested_reviewers": e.usersJSON(p.requested), "requested_teams": []any{},
		"head": e.branchJSON(r, p.headRef, p.headSHA), "base": e.branchJSON(r, p.baseRef, baseSHA),
		"_links": obj{
			"self": obj{"href": pa}, "html": obj{"href": ph}, "issue": obj{"href": ia},
			"comments": obj{"href": ia + "/comments"}, "review_comments": obj{"href": pa + "/comments"},
			"review_comment": obj{"href": ra + "/pulls/comments{/number}"}, "commits": obj{"href": pa + "/commits"},
			"statuses": obj{"href": ra + "/statuses/" + p.headSHA},
		},
		"author_association": authorAssociation(r, iss.user), "auto_merge": nil, "draft": p.draft,
	}
	if !full {
		return o
	}
	o["merged"] = p.merged
	o["merged_by"] = e.userJSON(p.mergedBy)
	o["comments"] = len(iss.comments)
	o["review_comments"] = 0
	for _, rc := range p.comments {
		if rc.review.state != "PENDING" {
			o["review_comments"] = o["review_comments"].(int) + 1
		}
	}
	o["maintainer_can_modify"] = false
	if p.merged || iss.state != "open" {
		o["mergeable"], o["rebaseable"], o["mergeable_state"] = nil, nil, "unknown"
	} else {
		ok, state := e.mergeState(r, iss)
		o["mergeable"], o["rebaseable"], o["mergeable_state"] = ok, ok, state
	}
	commits, additions, deletions := 0, 0, 0
	files, _ := e.prFiles(r, p)
	for _, f := range files {
		additions += f.additions
		deletions += f.deletions
	}
	if mb := e.prMergeBase(r, p); mb != "" {
		if n, err := e.runGit(r.gitDir, nil, nil, "rev-list", "--count", mb+".."+p.headSHA); err == nil {
			fmt.Sscan(n, &commits)
		}
	}
	o["commits"], o["additions"], o["deletions"], o["changed_files"] = commits, additions, deletions, len(files)
	return o
}

func (e *Emulator) fileJSON(r *repo, headSHA string, f fileChange) obj {
	h := e.html() + "/" + r.fullName()
	esc := (&url.URL{Path: f.filename}).EscapedPath()
	o := obj{
		"sha": f.sha, "filename": f.filename, "status": f.status,
		"additions": f.additions, "deletions": f.deletions, "changes": f.additions + f.deletions,
		"blob_url":     h + "/blob/" + headSHA + "/" + esc,
		"raw_url":      h + "/raw/" + headSHA + "/" + esc,
		"contents_url": e.api() + "/repos/" + r.fullName() + "/contents/" + esc + "?ref=" + headSHA,
	}
	if f.patch != "" {
		o["patch"] = f.patch
	}
	if f.previous != "" {
		o["previous_filename"] = f.previous
	}
	return o
}

// actionsAppJSON is the GitHub Actions App, which owns the check runs ghemu
// makes.
func (e *Emulator) actionsAppJSON() obj {
	return obj{
		"id": 15368, "slug": "github-actions", "node_id": "MDM6QXBwMTUzNjg=", "client_id": "Iv1.actions",
		"owner": e.userJSON(&user{id: 9919, login: "github", typ: "Organization"}), "name": "GitHub Actions",
		"description": "Automate your workflow from idea to production", "external_url": e.html() + "/features/actions",
		"html_url": e.html() + "/apps/github-actions", "created_at": "2018-07-30T09:30:17Z", "updated_at": "2019-12-10T19:04:12Z",
		"permissions": obj{"actions": "write", "checks": "write", "contents": "write", "issues": "write", "metadata": "read", "pull_requests": "write", "statuses": "write"},
		"events":      []any{"check_run", "check_suite", "pull_request", "push", "workflow_dispatch"},
	}
}

func (e *Emulator) checkRunJSON(r *repo, c *checkRun) obj {
	ra := e.api() + "/repos/" + r.fullName()
	var concl any
	if c.conclusion != "" {
		concl = c.conclusion
	}
	var title, summary any
	if c.title != "" {
		title = c.title
	}
	if c.summary != "" {
		summary = c.summary
	}
	prs := e.checkPRs(r, c.sha)
	cu := fmt.Sprintf("%s/check-runs/%d", ra, c.id)
	return obj{
		"id": c.id, "head_sha": c.sha, "node_id": nodeID("CR", c.id), "external_id": "",
		"url": cu, "html_url": fmt.Sprintf("%s/%s/runs/%d", e.html(), r.fullName(), c.id),
		"details_url": c.detailsURL, "status": c.status, "conclusion": concl,
		"started_at": ts(c.startedAt), "completed_at": tsp(c.completedAt),
		"output": obj{"title": title, "summary": summary, "text": nil, "annotations_count": 0, "annotations_url": cu + "/annotations"},
		"name":   c.name, "check_suite": obj{"id": c.suiteID}, "app": e.actionsAppJSON(), "pull_requests": prs,
	}
}

// checkPRs are the open PRs whose head is sha, as check runs and suites
// list them.
func (e *Emulator) checkPRs(r *repo, sha string) []any {
	ra := e.api() + "/repos/" + r.fullName()
	prs := []any{}
	for _, iss := range r.issues {
		if iss.pr != nil && iss.state == "open" && iss.pr.headSHA == sha {
			base := e.branchSHA(r.gitDir, iss.pr.baseRef)
			mini := obj{"id": r.id, "url": ra, "name": r.name}
			prs = append(prs, obj{
				"url": fmt.Sprintf("%s/pulls/%d", ra, iss.number), "id": iss.pr.id, "number": iss.number,
				"head": obj{"ref": iss.pr.headRef, "sha": iss.pr.headSHA, "repo": mini},
				"base": obj{"ref": iss.pr.baseRef, "sha": base, "repo": mini},
			})
		}
	}
	return prs
}

// checkRunEventJSON is a check run as check_run events carry it: with its
// whole suite.
func (e *Emulator) checkRunEventJSON(r *repo, c *checkRun) obj {
	o := e.checkRunJSON(r, c)
	o["check_suite"] = e.checkSuiteJSON(r, c)
	return o
}

// checkSuiteJSON is the suite of check run c, as check_suite events carry
// it.
func (e *Emulator) checkSuiteJSON(r *repo, c *checkRun) obj {
	runs := suiteRuns(r, c.suiteID)
	status, created, updated := "completed", c.createdAt, c.createdAt
	for _, x := range runs {
		if x.status != "completed" && status == "completed" {
			status = "queued"
		}
		if x.status == "in_progress" {
			status = "in_progress"
		}
		if x.createdAt.Before(created) {
			created = x.createdAt
		}
		if x.completedAt != nil && x.completedAt.After(updated) {
			updated = *x.completedAt
		}
	}
	var concl any
	if status == "completed" {
		concl = suiteConclusion(runs)
	}
	su := fmt.Sprintf("%s/repos/%s/check-suites/%d", e.api(), r.fullName(), c.suiteID)
	return obj{
		"id": c.suiteID, "node_id": nodeID("CS", c.suiteID), "head_branch": e.headBranch(r, c), "head_sha": c.sha,
		"status": status, "conclusion": concl, "url": su, "before": nil, "after": c.sha,
		"pull_requests": e.checkPRs(r, c.sha), "app": e.actionsAppJSON(), "deployment": nil,
		"created_at": ts(created), "updated_at": ts(updated), "latest_check_runs_count": len(runs),
		"check_runs_url": su + "/check-runs", "head_commit": e.headCommitJSON(r, c.sha),
		"rerequestable": true, "runs_rerequestable": true,
	}
}

// headCommitJSON is a commit as workflow runs and check suites carry it.
func (e *Emulator) headCommitJSON(r *repo, sha string) any {
	ci, err := e.commitInfo(r.gitDir, sha)
	if err != nil {
		return nil
	}
	return obj{
		"id": ci.sha, "tree_id": ci.tree, "message": strings.TrimRight(ci.message, "\n"), "timestamp": ts(ci.committer.when),
		"author":    obj{"name": ci.author.name, "email": ci.author.email},
		"committer": obj{"name": ci.committer.name, "email": ci.committer.email},
	}
}

// statusEventJSON is a status event's payload, without repository and
// sender.
func (e *Emulator) statusEventJSON(r *repo, s *commitStatus) obj {
	ra := e.api() + "/repos/" + r.fullName()
	var desc, target, commit any
	if s.description != "" {
		desc = s.description
	}
	if s.targetURL != "" {
		target = s.targetURL
	}
	if ci, err := e.commitInfo(r.gitDir, s.sha); err == nil {
		person := func(id identity) obj { return obj{"name": id.name, "email": id.email, "date": ts(id.when)} }
		parents := []any{}
		for _, p := range ci.parents {
			parents = append(parents, obj{"sha": p, "url": ra + "/commits/" + p, "html_url": e.html() + "/" + r.fullName() + "/commit/" + p})
		}
		commit = obj{
			"sha": ci.sha, "node_id": nodeID("C", s.id), "url": ra + "/commits/" + ci.sha,
			"html_url": e.html() + "/" + r.fullName() + "/commit/" + ci.sha, "comments_url": ra + "/commits/" + ci.sha + "/comments",
			"commit": obj{
				"author": person(ci.author), "committer": person(ci.committer), "message": strings.TrimRight(ci.message, "\n"),
				"tree": obj{"sha": ci.tree, "url": ra + "/git/trees/" + ci.tree}, "url": ra + "/git/commits/" + ci.sha,
				"comment_count": 0, "verification": obj{"verified": false, "reason": "unsigned", "signature": nil, "payload": nil, "verified_at": nil},
			},
			"author": e.userJSON(s.creator), "committer": e.userJSON(s.creator), "parents": parents,
		}
	}
	branches := []any{}
	refs := e.refs(r.gitDir)
	for _, b := range slices.Sorted(maps.Keys(refs)) {
		if refs[b] == s.sha {
			branches = append(branches, obj{"name": b, "commit": obj{"sha": s.sha, "url": ra + "/commits/" + s.sha}, "protected": false})
		}
	}
	return obj{
		"id": s.id, "sha": s.sha, "name": r.fullName(), "target_url": target, "context": s.context, "description": desc,
		"state": s.state, "commit": commit, "branches": branches, "created_at": ts(s.createdAt), "updated_at": ts(s.updatedAt),
		"avatar_url": e.html() + "/avatars/u/" + fmt.Sprint(s.creator.id),
	}
}

func (e *Emulator) statusJSON(r *repo, s *commitStatus) obj {
	var desc, target any
	if s.description != "" {
		desc = s.description
	}
	if s.targetURL != "" {
		target = s.targetURL
	}
	return obj{
		"url":        e.api() + "/repos/" + r.fullName() + "/statuses/" + s.sha,
		"avatar_url": e.html() + "/avatars/u/" + fmt.Sprint(s.creator.id),
		"id":         s.id, "node_id": nodeID("SC", s.id), "state": s.state, "description": desc,
		"target_url": target, "context": s.context, "created_at": ts(s.createdAt), "updated_at": ts(s.updatedAt),
		"creator": e.userJSON(s.creator),
	}
}

func (e *Emulator) runJSON(r *repo, ru *run) obj {
	ra := e.api() + "/repos/" + r.fullName()
	rua := fmt.Sprintf("%s/actions/runs/%d", ra, ru.id)
	var concl any
	if ru.conclusion != "" {
		concl = ru.conclusion
	}
	head := e.headCommitJSON(r, ru.headSHA)
	mini := e.minimalRepoJSON(r)
	return obj{
		"id": ru.id, "name": ru.name, "node_id": nodeID("WFR", ru.id), "head_branch": ru.headBranch, "head_sha": ru.headSHA,
		"path": ru.path, "display_title": ru.displayTitle, "run_number": ru.runNumber, "event": ru.event,
		"status": ru.status, "conclusion": concl, "workflow_id": ru.workflowID,
		"check_suite_id": ru.id + 1, "check_suite_node_id": nodeID("CS", ru.id+1),
		"url": rua, "html_url": fmt.Sprintf("%s/%s/actions/runs/%d", e.html(), r.fullName(), ru.id),
		"pull_requests": []any{}, "created_at": ts(ru.createdAt), "updated_at": ts(ru.updatedAt),
		"actor": e.userJSON(ru.actor), "triggering_actor": e.userJSON(ru.actor),
		"run_attempt": ru.attempt, "referenced_workflows": []any{}, "run_started_at": ts(ru.startedAt),
		"jobs_url": rua + "/jobs", "logs_url": rua + "/logs", "check_suite_url": fmt.Sprintf("%s/check-suites/%d", ra, ru.id+1),
		"artifacts_url": rua + "/artifacts", "cancel_url": rua + "/cancel", "rerun_url": rua + "/rerun",
		"previous_attempt_url": nil, "workflow_url": fmt.Sprintf("%s/actions/workflows/%d", ra, ru.workflowID),
		"head_commit": head, "repository": mini, "head_repository": mini,
	}
}

// minimalRepoJSON is the repo without its counts and settings, as workflow
// runs carry it.
func (e *Emulator) minimalRepoJSON(r *repo) obj {
	full := e.repoJSON(r)
	for _, k := range []string{
		"created_at", "updated_at", "pushed_at", "clone_url", "svn_url", "homepage", "size",
		"stargazers_count", "watchers_count", "language", "has_issues", "has_projects", "has_downloads", "has_wiki",
		"has_pages", "has_discussions", "has_pull_requests", "pull_request_creation_policy", "forks_count", "mirror_url", "archived", "disabled", "open_issues_count",
		"license", "allow_forking", "is_template", "web_commit_signoff_required", "topics", "visibility", "forks",
		"open_issues", "watchers", "default_branch", "allow_squash_merge", "allow_merge_commit", "allow_rebase_merge",
		"allow_auto_merge", "delete_branch_on_merge", "allow_update_branch", "use_squash_pr_title_as_default",
		"squash_merge_commit_title", "squash_merge_commit_message", "merge_commit_title", "merge_commit_message",
		"custom_properties", "network_count", "subscribers_count", "temp_clone_token", "permissions", "organization",
	} {
		delete(full, k)
	}
	return full
}

func (e *Emulator) installationJSON(in *installation) obj {
	sel := "all"
	if in.repos != nil {
		sel = "selected"
	}
	acct := e.userJSON(in.account).(obj)
	if in.account.typ == "Organization" {
		acct["url"] = e.api() + "/orgs/" + in.account.login
		acct["repos_url"] = e.api() + "/orgs/" + in.account.login + "/repos"
		acct["events_url"] = e.api() + "/orgs/" + in.account.login + "/events"
	}
	return obj{
		"id": in.id, "account": acct, "repository_selection": sel,
		"access_tokens_url": fmt.Sprintf("%s/app/installations/%d/access_tokens", e.api(), in.id),
		"repositories_url":  e.api() + "/installation/repositories",
		"html_url":          fmt.Sprintf("%s/organizations/%s/settings/installations/%d", e.html(), in.account.login, in.id),
		"app_id":            in.app.id, "app_slug": in.app.slug, "client_id": in.app.clientID,
		"target_id": in.account.id, "target_type": in.account.typ,
		"permissions": in.perms, "events": in.app.eventsJSON(), "created_at": ts(in.createdAt), "updated_at": ts(in.createdAt),
		"single_file_name": nil, "has_multiple_single_files": false, "single_file_paths": []any{},
		"suspended_by": nil, "suspended_at": nil,
	}
}

func (e *Emulator) jobJSON(r *repo, ru *run, j *job) obj {
	ra := e.api() + "/repos/" + r.fullName()
	tsOrNil := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return ts(t)
	}
	var concl, completed any
	if j.status == "completed" {
		concl, completed = j.conclusion, ts(j.completedAt)
	}
	steps := []any{}
	for i, s := range j.steps {
		var sc any
		if s.status == "completed" {
			sc = s.conclusion
		}
		steps = append(steps, obj{
			"name": s.name, "status": s.status, "conclusion": sc, "number": i + 1,
			"started_at": tsOrNil(s.startedAt), "completed_at": tsOrNil(s.completedAt),
		})
	}
	var runnerID, runnerName, groupID, groupName any
	if j.status != "queued" {
		runnerID, runnerName, groupID, groupName = 1, "ghemu", 1, "GitHub Actions"
	}
	return obj{
		"id": j.id, "run_id": ru.id, "run_url": fmt.Sprintf("%s/actions/runs/%d", ra, ru.id), "run_attempt": ru.attempt,
		"node_id": nodeID("CR", j.id), "head_sha": ru.headSHA, "head_branch": ru.headBranch, "workflow_name": ru.name,
		"url": fmt.Sprintf("%s/actions/jobs/%d", ra, j.id), "html_url": fmt.Sprintf("%s/%s/actions/runs/%d/job/%d", e.html(), r.fullName(), ru.id, j.id),
		"status": j.status, "conclusion": concl, "created_at": ts(j.createdAt), "started_at": ts(j.startedAt), "completed_at": completed,
		"name": j.name, "steps": steps, "check_run_url": fmt.Sprintf("%s/check-runs/%d", ra, j.id),
		"labels": []any{"ubuntu-latest"}, "runner_id": runnerID, "runner_name": runnerName,
		"runner_group_id": groupID, "runner_group_name": groupName,
	}
}

func (e *Emulator) workflowJSON(r *repo, ru *run) obj {
	return e.workflowObj(r, ru.workflowID, ru.name, ru.path)
}

func (e *Emulator) workflowObj(r *repo, id int64, name, path string) obj {
	ra := e.api() + "/repos/" + r.fullName()
	state := "active"
	if r.disabled[path] {
		state = "disabled_manually"
	}
	return obj{
		"id": id, "node_id": nodeID("W", id), "name": name, "path": path, "state": state,
		"created_at": ts(r.createdAt), "updated_at": ts(r.createdAt),
		"url": fmt.Sprintf("%s/actions/workflows/%d", ra, id), "html_url": e.html() + "/" + r.fullName() + "/blob/" + r.defaultBranch + "/" + path,
		"badge_url": e.html() + "/" + r.fullName() + "/workflows/" + name + "/badge.svg",
	}
}
