package ghemu

import (
	"fmt"
	"strings"
)

// Push events. Every branch update (a git push, a merge, an API ref
// update, a commit through the Go or control API, the merge queue) emits
// push, and creating or deleting a branch also emits create or delete, as
// GitHub does.

const zeroSHA = "0000000000000000000000000000000000000000"

// maxPushCommits is how many commits a push payload lists, as on GitHub.
const maxPushCommits = 20

// branchEvents emits push, and create or delete, for a branch that moved
// from old to sha ("" for none). others are the shas of the branches that
// existed before, for the commits a new branch brings. e.mu must be held.
func (e *Emulator) branchEvents(r *repo, act actor, branch, old, sha string, others []string) {
	before, after := old, sha
	if before == "" {
		before = zeroSHA
	}
	if after == "" {
		after = zeroSHA
	}
	h := e.html() + "/" + r.fullName()
	compare := fmt.Sprintf("%s/compare/%s...%s", h, before[:12], after[:12])
	var rangeArgs []string
	switch {
	case old == "":
		compare = h + "/commit/" + sha
		rangeArgs = append([]string{sha, "--not"}, others...)
	case sha != "":
		rangeArgs = []string{sha, "--not", old}
	}
	commits := []any{}
	var head any
	if sha != "" {
		list, _ := e.runGit(r.gitDir, nil, nil, append([]string{"rev-list", "--reverse", "--topo-order"}, rangeArgs...)...)
		shas := strings.Fields(list)
		if len(shas) > maxPushCommits {
			shas = shas[len(shas)-maxPushCommits:]
		}
		for _, c := range shas {
			commits = append(commits, e.pushCommitJSON(r, c))
		}
		head = e.pushCommitJSON(r, sha)
	}
	forced := old != "" && sha != "" && e.mergeBase(r.gitDir, old, sha) != old
	repo := e.repoJSON(r)
	// A push payload's repository is the old shape: times as Unix seconds,
	// with stargazers and master_branch.
	repo["created_at"], repo["pushed_at"] = r.createdAt.Unix(), r.pushedAt.Unix()
	repo["stargazers"], repo["master_branch"] = 0, r.defaultBranch
	owner := e.userJSON(r.owner).(obj)
	owner["name"], owner["email"] = r.owner.login, nil
	repo["owner"] = owner
	pusher := obj{"name": act.user.login, "email": e.userIdentity(act.user).email}
	if act.user.typ == "Bot" {
		pusher = obj{"name": act.user.login, "email": nil}
	}
	pusherType := "user"
	if act.user.typ == "Bot" {
		pusherType = "bot"
	}
	if old == "" {
		e.emit(r, "create", "", act, obj{"ref": branch, "ref_type": "branch", "master_branch": r.defaultBranch, "description": nil, "pusher_type": pusherType})
	}
	e.emit(r, "push", "", act, obj{
		"ref": "refs/heads/" + branch, "before": before, "after": after,
		"created": old == "", "deleted": sha == "", "forced": forced, "base_ref": nil, "compare": compare,
		"commits": commits, "head_commit": head, "pusher": pusher, "repository": repo,
	})
	if sha == "" {
		e.emit(r, "delete", "", act, obj{"ref": branch, "ref_type": "branch", "pusher_type": pusherType})
	}
}

// pushCommitJSON is a commit as a push payload lists it, with the files it
// added, removed and modified against its first parent.
func (e *Emulator) pushCommitJSON(r *repo, sha string) obj {
	ci, err := e.commitInfo(r.gitDir, sha)
	if err != nil {
		return obj{"id": sha}
	}
	added, removed, modified := []any{}, []any{}, []any{}
	out, _ := e.runGit(r.gitDir, nil, nil, "diff-tree", "-r", "--root", "--no-commit-id", "--name-status", "--diff-merges=first-parent", sha)
	for _, line := range strings.Split(out, "\n") {
		st, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		switch st[0] {
		case 'A':
			added = append(added, path)
		case 'D':
			removed = append(removed, path)
		default:
			modified = append(modified, path)
		}
	}
	person := func(id identity) obj {
		o := obj{"name": id.name, "email": id.email}
		if u := e.users[strings.ToLower(id.name)]; u != nil && strings.HasPrefix(id.email, fmt.Sprintf("%d+", u.id)) {
			o["username"] = u.login
		} else if id.email == e.githubIdentity().email {
			o["username"] = "web-flow"
		}
		return o
	}
	return obj{
		"id": ci.sha, "tree_id": ci.tree, "distinct": true, "message": strings.TrimRight(ci.message, "\n"),
		"timestamp": ts(ci.committer.when), "url": e.html() + "/" + r.fullName() + "/commit/" + ci.sha,
		"author": person(ci.author), "committer": person(ci.committer),
		"added": added, "removed": removed, "modified": modified,
	}
}
