# Fixtures

GitHub's own examples, which `fixtures_test.go` checks ghemu's shapes against: every field here must be
in ghemu's output, with the same JSON type. Values are not compared.

- `webhooks/`: example payloads from [octokit/webhooks](https://github.com/octokit/webhooks)
  (`payload-examples/api.github.com/`), MIT licensed. These are the webhook payloads, which are what
  GitHub writes to `GITHUB_EVENT_PATH`. Copied unchanged.
- `rest/`: response examples from GitHub's OpenAPI description,
  [github/rest-api-description](https://github.com/github/rest-api-description)
  (`descriptions/api.github.com/api.github.com.json`, `components.examples`), MIT licensed. Each file is
  one example's `value`.

The examples hold no private data: they are public examples, not recordings.

## Recorded from real GitHub

`recorded/` holds payloads and responses recorded on 2026-12-12 from a private scratch repo with nothing
in it but what `record/record.sh` puts there. `fixtures_test.go` checks ghemu against these as well as
the examples, so they catch fields GitHub added after its examples were written.

- `recorded/webhooks/`: what GitHub wrote to `GITHUB_EVENT_PATH`, saved by `record/record.yml`.
  `issue_comment.created.pr.json` is a comment on a PR.
- `recorded/rest/`: responses from `gh api`. `issues-page1.link` is the `Link` header of a paged list.
- `recorded/errors/`: `{"status": <code>, "body": <body>}` of calls that fail.
- `recorded/actions/`: Actions behaviour recorded on 2026-12-13 with GitHub-hosted runners and an idle
  queue, for part 2: dispatches, runs and their jobs while queued, pending in a concurrency group,
  running, cancelled, timed out and gone, and `timeline-*.json`, what polling a run every second or two
  showed. Runs and jobs keep only the fields Sofa reads and the timing fields; every ID is a small fake
  (runs from `1001`, jobs from `5001`). `actions_test.go` checks ghemu's statuses, conclusions, timing
  and shapes against them.

GitHub's examples also give `webhooks/workflow_run.completed.json` (octokit/webhooks) and
`rest/jobs.json` (the `job-paginated` example), and, for App webhooks, `webhooks/check_run.*`,
`check_suite.completed`, `status`, `installation.*` and `installation_repositories.*`, and
`rest/installations.json`, `installation-repositories.json`, `webhook-config.json`, `hook-deliveries.json`
and `hook-delivery.json` (the `base-installation-items`, `repository-paginated-2`, `webhook-config`,
`hook-delivery-items` and `hook-delivery` examples). None of these are recorded yet. Nor are the
examples for the events Amp's GitHub subscriptions use: `webhooks/push.json` (octokit's
`push/with-new-branch`), `create`, `delete`, `workflow_job.*`, `merge_group.checks_requested`,
`pull_request_review.submitted` and `pull_request.{review_requested,review_request_removed,
ready_for_review,converted_to_draft}`. Nor are `webhooks/pull_request_review_comment.{created,edited,
deleted}` and the REST examples for review comments, reviews, commits, compare, check suites, reactions
and issue search: `rest/review-comment.json` and `review-comments.json`
(`pull-request-review-comment`, `-items`), `review.json` and `reviews.json` (`pull-request-review`,
`-items`), `requested-reviewers.json` (`pull-request-review-request`), `commit.json`, `commits.json`
(`commit-items`), `commit-pulls.json` (`pull-request-simple-items`), `compare.json`
(`commit-comparison`), `check-suites.json` (`check-suite-paginated`), `reaction.json`, `reactions.json`
(`reaction-items`) and `search-issues.json` (`issue-search-result-item-paginated`).

Not recorded: `installation.json` and `installation-token.json`, which need the GitHub App's key; and
a merge refused while checks are pending (`405`), which needs branch protection or a ruleset, and
GitHub Free has neither on private repos.

Real GitHub answers `200` with `"permission": "none"` for a user who exists but isn't a collaborator
(`recorded/rest/collaborator-permission-stranger.json`), not `404`. Sofa's spec said `404` until this
was recorded, and now matches.

### Recording again

**Keep the scratch repo:** it is used again in Sofa's phase 4 to record Actions behaviour for part
2, and whenever these need refreshing. Every run adds an issue and a merged PR to it.

```sh
# once: record.yml must be on the scratch repo's default branch
cp testdata/fixtures/record/record.yml <scratch checkout>/.github/workflows/record.yml  # commit, push

testdata/fixtures/record/record.sh <owner>/<scratch repo> /tmp/raw     # unscrubbed: never commit
testdata/fixtures/record/scrub.sh /tmp/raw testdata/fixtures/recorded
```

`scrub.sh` turns the recording account into `alice` (id `1001`), makes every email a noreply address,
and blanks `temp_clone_token`. It fails if the account's login, id or node id, or a token, is left.
Read the diff before committing anyway.
