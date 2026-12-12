#!/usr/bin/env bash
# Records real GitHub responses and webhook payloads from a scratch repo.
#
#   record.sh <owner/repo> <raw-dir>
#
# The repo must already have record.yml as .github/workflows/record.yml on its
# default branch. Runs as whoever `gh` is logged in as, who must be able to
# write to the repo. Writes unscrubbed files to <raw-dir>: never commit them,
# run scrub.sh on them first.
set -euo pipefail

R=$1
OUT=$2
mkdir -p "$OUT/rest" "$OUT/errors" "$OUT/webhooks"
START=$(date -u +%Y-%m-%dT%H:%M:%SZ)
ME=$(gh api user --jq .login)

export GH_NO_HINTS=1 GH_PROMPT_DISABLED=1
api() { gh api -H "X-GitHub-Api-Version: 2022-11-28" "$@"; }
# err <file> <args...>: save the body of a call that must fail, with its status.
err() {
	local f=$1
	shift
	local status
	if api -i "$@" >"$OUT/errors/$f.http" 2>/dev/null; then
		echo "expected $* to fail" >&2
		exit 1
	fi
	status=$(head -1 "$OUT/errors/$f.http" | awk '{print $2}')
	sed '1,/^\r\{0,1\}$/d' "$OUT/errors/$f.http" | jq --argjson s "$status" '{status: $s, body: .}' >"$OUT/errors/$f.json"
	rm "$OUT/errors/$f.http"
}
step() { echo "== $*" >&2; sleep 4; }

api -X POST "repos/$R/labels" -f name=TODO -f color=ededed >/dev/null 2>&1 || true
api -X POST "repos/$R/labels" -f name=sofa:implement -f color=0e8a16 >/dev/null 2>&1 || true

step "issue: open, label, unlabel, comment, close, reopen"
N=$(api -X POST "repos/$R/issues" -f title="Recorded issue" -f body="An issue for ghemu's fixtures." --jq .number)
step label
api -X POST "repos/$R/issues/$N/labels" -f 'labels[]=TODO' >"$OUT/rest/labels.json"
step unlabel
api -X DELETE "repos/$R/issues/$N/labels/TODO" >/dev/null
err label-not-on-issue -X DELETE "repos/$R/issues/$N/labels/TODO"
step comment
api -X POST "repos/$R/issues/$N/comments" -f body="A comment." >"$OUT/rest/issue-comment.json"
step close
api -X PATCH "repos/$R/issues/$N" -f state=closed >/dev/null
step reopen
api -X PATCH "repos/$R/issues/$N" -f state=open >/dev/null

step "pull request: branch, open, label, unlabel, comment, push"
MAIN=$(api "repos/$R/git/ref/heads/main" --jq .object.sha)
BRANCH=feature-$(date +%s)
api -X POST "repos/$R/git/refs" -f ref="refs/heads/$BRANCH" -f sha="$MAIN" >/dev/null
put_file() { # put_file <path> <content> <message>
	local sha
	sha=$(api "repos/$R/contents/$1?ref=$BRANCH" --jq .sha 2>/dev/null || true)
	api -X PUT "repos/$R/contents/$1" -f message="$3" -f branch="$BRANCH" \
		-f content="$(printf '%s' "$2" | base64)" ${sha:+-f sha="$sha"} >/dev/null
}
put_file f.txt "f
" "Add f.txt"
PR=$(api -X POST "repos/$R/pulls" -f title="Recorded PR" -f body="A PR for ghemu's fixtures." \
	-f head="$BRANCH" -f base=main --jq .number)
step label
api -X POST "repos/$R/issues/$PR/labels" -f 'labels[]=sofa:implement' >/dev/null
step unlabel
api -X DELETE "repos/$R/issues/$PR/labels/sofa:implement" >/dev/null
step comment
api -X POST "repos/$R/issues/$PR/comments" -f body="/sofa retry" >/dev/null
step push
put_file g.txt "g
" "Add g.txt"
sleep 5
HEAD=$(api "repos/$R/pulls/$PR" --jq .head.sha)
api -X POST "repos/$R/statuses/$HEAD" -f state=success -f context=ext -f description=ok \
	-f target_url=https://ci.example/1 >/dev/null

echo "== waiting for the PR's check runs to finish" >&2
for _ in $(seq 60); do
	n=$(api "repos/$R/commits/$HEAD/check-runs" --jq '[.check_runs[] | select(.status != "completed")] | length')
	total=$(api "repos/$R/commits/$HEAD/check-runs" --jq .total_count)
	[ "$total" -gt 0 ] && [ "$n" -eq 0 ] && break
	sleep 5
done

api "repos/$R" >"$OUT/rest/repository.json"
api "repos/$R/issues/$PR" >"$OUT/rest/issue.json"
api "repos/$R/pulls?head=${R%%/*}:$BRANCH&state=all" >"$OUT/rest/pulls-list.json"
api "repos/$R/pulls/$PR" >"$OUT/rest/pull-request.json"
api "repos/$R/pulls/$PR/files" >"$OUT/rest/pull-files.json"
api "repos/$R/commits/$HEAD/check-runs" >"$OUT/rest/check-runs.json"
api "repos/$R/commits/$HEAD/status" >"$OUT/rest/combined-status.json"
api "repos/$R/commits/$MAIN/status" >"$OUT/rest/combined-status-none.json"
api "repos/$R/collaborators/$ME/permission" >"$OUT/rest/collaborator-permission.json"
# Not a 404: GitHub answers 200 with permission "none".
api "repos/$R/collaborators/octocat/permission" >"$OUT/rest/collaborator-permission-stranger.json"
err issue-not-found "repos/$R/issues/999999"
api -i "repos/$R/issues?state=all&per_page=1" | tr -d '\r' | grep -i '^link:' >"$OUT/rest/issues-page1.link" || true

step merge
err merge-sha-not-head -X PUT "repos/$R/pulls/$PR/merge" -f sha="$MAIN" -f merge_method=squash
api -X PUT "repos/$R/pulls/$PR/merge" -f sha="$HEAD" -f merge_method=squash >"$OUT/rest/pull-merge.json"
api "repos/$R/pulls?head=${R%%/*}:$BRANCH&state=all" >"$OUT/rest/pulls-list-merged.json"
api -X DELETE "repos/$R/git/refs/heads/$BRANCH" >/dev/null

step "dispatches"
api -X POST "repos/$R/actions/workflows/record.yml/dispatches" -f ref=main \
	-f 'inputs[run]=r' -f 'inputs[step]=s' -f 'inputs[attempt]=1'
api -X POST "repos/$R/dispatches" -f event_type=implement -F 'client_payload[issue]=1'
err workflow-run-not-found "repos/$R/actions/runs/1"

echo "== waiting for all record runs since $START" >&2
for _ in $(seq 120); do
	runs=$(api "repos/$R/actions/runs?created=>=$START&per_page=100")
	pending=$(jq '[.workflow_runs[] | select(.status != "completed")] | length' <<<"$runs")
	dispatched=$(jq '[.workflow_runs[] | select(.event == "workflow_dispatch")] | length' <<<"$runs")
	[ "$pending" -eq 0 ] && [ "$dispatched" -gt 0 ] && break
	sleep 5
done
RUN=$(jq '[.workflow_runs[] | select(.event == "workflow_dispatch")][0].id' <<<"$runs")
api "repos/$R/actions/runs/$RUN" >"$OUT/rest/workflow-run.json"

echo "== downloading payloads" >&2
dl=$(mktemp -d)
for id in $(jq '.workflow_runs[].id' <<<"$runs"); do
	gh run download "$id" -R "$R" -D "$dl" >/dev/null
done
for d in "$dl"/*/; do
	name=$(basename "$d")          # <event>.<action>.<run id>
	ev=${name%.*}                  # <event>.<action>, action may be empty
	ev=${ev%.}
	f="$OUT/webhooks/$ev.json"
	# Two issue_comment.created: one on the issue, one on the PR.
	if [ "$ev" = issue_comment.created ] && jq -e '.issue.pull_request' "$d/event.json" >/dev/null; then
		f="$OUT/webhooks/issue_comment.created.pr.json"
	fi
	cp "$d/event.json" "$f"
done
rm -rf "$dl"
echo "== done: $OUT" >&2
