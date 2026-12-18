# ghemu

`ghemu` is a GitHub emulator written in Go.

It is not meant to be general purpose (like my `kubemu` project is), instead it just implements whatever I need to.

It has a minimalistic web UI that only reads, apart from labeling issues and PRs, but it will never be _real_ in the sense that all security features and such would really work. It behaves like GitHub, but it can act in surprising ways under the hood that would be bad for actual forge.

## Status

ghemu implements both parts of Sofa's `docs/github.md` (in Sofa's repo), its brief:

- **Part 1, REST, git and events:** all 13 acceptance scenarios pass (`acceptance_test.go`).
- **Part 2, Actions and faults:** all 9 acceptance scenarios pass (`actions_test.go`), checked against
  Actions behaviour recorded from real GitHub (`testdata/fixtures/recorded/actions`).

Every response and payload has the shape of GitHub's own examples and of what real GitHub sent when
recorded (`fixtures_test.go`, see [`testdata/fixtures`](testdata/fixtures/README.md)).

Needs Go 1.27.5+ and git 2.40+ (for `merge-tree --merge-base`).

## In Go tests

```go
import (
	"github.com/maikdotfi/ghemu"
	"github.com/maikdotfi/ghemu/ghemutest"
)

clock := ghemu.NewManualClock(time.Now())
emu := ghemutest.New(t, ghemu.Options{Clock: clock, MaxPerPage: 2}) // served on a local port
emu.CreateRepo("kiesit/sopiix", ghemu.RepoOptions{
	Files:          map[string]string{".github/workflows/sofa-step.yml": stepYAML},
	Collaborators:  map[string]string{"alice": "write"},
	RequiredChecks: []string{"ci"}, // stands in for CI: each PR head gets a queued "ci" check run
})
app, _ := emu.CreateApp(ghemu.AppOptions{Slug: "sofa", // app.ID, app.PrivateKeyPEM for Sofa
	WebhookURL: sofaURL + "/webhook", WebhookSecret: "s3cret"}) // events are POSTed here
emu.Install(app.ID, "kiesit")

alice := emu.As("alice")                           // act as a human
n, _ := alice.OpenIssue("kiesit/sopiix", "Fix it", "body")
alice.AddLabels("kiesit/sopiix", n, "TODO")
ev, _ := emu.LastEvent()                           // issues.labeled
ev.WritePayload(dir + "/event.json")               // what GITHUB_EVENT_PATH holds

// Point Sofa at emu.APIURL() (GitHub Enterprise Server style, <url>/api/v3,
// or api.<host> with Options.Layout: ghemu.LayoutDotCom; see Host layouts)
// and clone from emu.CloneURL("kiesit/sopiix").
emu.CompleteChecks("kiesit/sopiix", sha, "success") // let a merge through
emu.Dispatches("kiesit/sopiix")                     // what was dispatched
emu.SetRunStatus("kiesit/sopiix", runID, "completed", "success")
env, _ := emu.JobEnv("kiesit/sopiix", runID, eventPath) // GITHUB_* for running a job by hand

// Run workflows: each `sofa ...` step starts the sofa binary. Faults come from the seed.
runner, _ := ghemu.ExecRunner("bin/sofa", os.Stderr)
emu = ghemutest.New(t, ghemu.Options{Clock: clock, Seed: 42, Runner: runner,
	Faults: ghemu.Faults{DuplicateEvent: 0.1, StatusLag: 0.2}})
clock.Advance(10 * time.Second) // runs queue, jobs start
emu.WaitJobs()                  // and the steps that finished are applied
emu.FaultLog()                  // what was injected
emu.WaitDeliveries()            // webhook deliveries sent so far have been attempted
emu.Deliveries(app.ID)          // and what the receiver answered
```

The Go API covers setup (`CreateRepo`, `CreateApp`, `Install`, `Uninstall`, `SetInstallationRepos`,
`SetCollaborator`, tokens), App user authorization (`UserToken`, `RevokeAuthorization`,
`SetAppPermissions`, `AcceptPermissions`, `SignIn`), acting as a
human (`As(...)`: issues, labels, comments, PRs, merges, commits), checks and statuses, runs and
dispatches, and reading state (`Issue`, `Branches`, `ReadFile`, `Events`). All methods are safe for
concurrent use.

## The binary

```sh
go run ./cmd/ghemu serve --listen 127.0.0.1:3000 --setup ghemu.yaml
```

| Flag | |
|---|---|
| `--listen` | address (default `127.0.0.1:3000`) |
| `--url` | external base URL, if not `http://<listen>` |
| `--data` | directory for the bare repos (default: temporary) |
| `--setup` | YAML file to apply at start, below |
| `--max-per-page` | cap `per_page`, to force paging |
| `--clock manual` | stop the clock; move it with `POST /_ghemu/clock` |
| `--seed` | seed for minted tokens, delays and faults |
| `--sofa` | the `sofa` binary: run workflows, starting it for each `sofa ...` step |
| `--faults` | faults to inject, such as `duplicate_event=0.1,server_error=0.05` (kinds below) |
| `--socket` | also serve on a Unix socket, for the `gh` CLI (below) |
| `--speed` | divide ghemu's own waits by this, such as `10` (below) |
| `--layout` | `enterprise` (default) or `dotcom`: the URLs ghemu hands out (see Host layouts) |
| `--tls` | serve HTTPS with a certificate for `<host>` and `api.<host>`, signed by `--tls-ca` |
| `--tls-ca` | the CA to sign with, made if missing, with its key in `<name>-key.pem` (default `ghemu-ca.pem`) |
| `--tls-cert`, `--tls-key` | serve HTTPS with this certificate instead |

```yaml
users: [alice]
repos:
  - name: kiesit/sopiix
    source: ../sopiix            # copy the branches of a local git repo; or `files:` for a first commit
    collaborators: {alice: write}
    required_checks: [ci]
    secrets: {SOFA_S3_BUCKET: test}  # for ${{ secrets.NAME }}
apps:
  - slug: sofa
    key_file: sofa.pem           # read if it exists, else written
    install: [kiesit]            # an account (all its repos) or owner/repo
    webhook_url: http://127.0.0.1:8080/webhook   # optional: deliver events here
    webhook_secret: s3cret
    events: [issues, pull_request, check_suite]  # optional: default every event ghemu sends
    client_id: Iv1.amp           # optional OAuth client ID and secret; default random, printed at start
    client_secret: s3cret
    callback_url: https://amp.test/auth/callback  # where /login/oauth/authorize sends the code
    setup_url: https://amp.test/setup             # where installing sends installation_id
    setup_on_update: false       # also send repo-selection changes to setup_url
signin: alice                    # who the authorize and install pages act as by default
tokens:
  - login: alice                 # a personal token, for acting as alice through REST or git
    value: ghp_alice
```

State lives in memory; the repos are on disk under `--data`. People act through the REST API itself with
their personal token (`curl -H "Authorization: Bearer ghp_alice" .../api/v3/repos/kiesit/sopiix/issues -d '{"title":"x"}'`).
Everything else goes through the control API, which has no authentication:

| Control API, under `/_ghemu` | |
|---|---|
| `POST /users`, `POST /repos`, `PUT /repos/{o}/{r}/collaborators/{user}` | setup |
| `POST /apps` (`webhook_url`, `webhook_secret`, `events`, `client_id`, `client_secret`, `callback_url`, `setup_url`, `setup_on_update`) → `id`, `client_id`, `client_secret`, `private_key`; `POST /apps/{id}/installations` | Apps |
| `POST /apps/{id}/authorizations` (`login`) → `access_token`, `refresh_token`; `DELETE /apps/{id}/authorizations/{login}` | user-to-server tokens without the browser; revoking an authorization |
| `PUT /apps/{id}/permissions`, `POST /installations/{id}/accept-permissions`; `PUT /signin` (`login`) | the App asking for new permissions and an account accepting them; who the web pages act as |
| `DELETE /installations/{id}`, `PUT /installations/{id}/repositories` (`repositories`: none for all) | uninstall, change the repo selection |
| `GET /apps/{id}/deliveries`, `POST /deliveries/wait` | webhook deliveries, and waiting for those queued |
| `POST /tokens` (`kind`: `personal`, `workflow`, `installation`); `POST /tokens/{t}/expire` | tokens |
| `POST /repos/{o}/{r}/commits` | push a commit as someone, without git |
| `POST /repos/{o}/{r}/check-runs`, `PATCH .../check-runs/{id}`, `POST .../checks/complete`, `POST .../statuses` | checks |
| `GET/POST /repos/{o}/{r}/runs`, `PATCH/DELETE .../runs/{id}`, `POST .../runs/{id}/cancel`, `GET .../runs/{id}/env`, `GET .../dispatches` | Actions |
| `PUT /faults` (`{"kind": probability}`), `GET /faults` (the log), `POST /jobs/wait` | faults, and waiting for running steps |
| `GET /events?since=N`, `GET /events/{seq}/payload` | events, and one payload as `GITHUB_EVENT_PATH` holds it |
| `POST /clock` (`advance`, `set`) | the manual clock |

## Host layouts

ghemu serves two layouts at once, picked by each request's `Host` header and path:

- **GitHub Enterprise Server:** REST at `<url>/api/v3`, GraphQL at `<url>/api/graphql`, on any host.
- **github.com and GHE.com:** on `api.<host>`, REST at the root and GraphQL at `/graphql`, as
  `api.github.com` and `api.company.ghe.com` serve them. `<host>` itself serves the web pages and git.

The URLs in REST and GraphQL responses (`url`, `html_url`, `clone_url`, `Link` and `Location`) follow
the layout and host the request came in on, so a client that only knows github.com or GHE.com stays
on it. Event payloads, webhooks, `GITHUB_API_URL` and `APIURL()` use the configured layout:
`Options.Layout` or `--layout`, `enterprise` by default.

A client such as Amp that takes a GHE.com host (`company.ghe.com`) and calls `https://api.<host>`
needs both names to reach ghemu over HTTPS. `--tls` makes a CA on first start (`ghemu-ca.pem`, reused
after) and serves a certificate it signs for `<host>`, `api.<host>`, `localhost` and `127.0.0.1`:

```sh
ghemu serve --listen 127.0.0.1:443 --url https://ghemu.test --layout dotcom --tls --setup ghemu.yaml
echo '127.0.0.1 ghemu.test api.ghemu.test' | sudo tee -a /etc/hosts  # or the client's own resolve option
curl --cacert ghemu-ca.pem -H 'Authorization: Bearer ghp_alice' https://api.ghemu.test/repos/kiesit/sopiix
git -c http.sslCAInfo=$PWD/ghemu-ca.pem clone https://alice:ghp_alice@ghemu.test/kiesit/sopiix.git
export NODE_EXTRA_CA_CERTS=$PWD/ghemu-ca.pem  # for a Node client, such as Amp
```

A port works too (`--url https://ghemu.test:3443`, `api.ghemu.test:3443`) for clients that accept one.
In Go, `NewCA`, `IssueCert` and `TLSHosts` make the same certificate for an `httptest` TLS server.

## What it serves

REST at `/api/v3`, everything in `docs/github.md` part 1:

- **Apps:** `GET /repos/{o}/{r}/installation`, `GET /app/installations` and
  `POST /app/installations/{id}/access_tokens` (JWT); `GET /installation/repositories` (installation
  token, paged, with `total_count`). Webhook config and deliveries: see App webhooks below.
  JWTs are checked: RS256 by the App's key, `iss`, `iat` in the past, `exp` in the future and at most 10
  minutes after `iat`. Installation tokens last an hour (`Options.TokenTTL`).
- **Issues:** list (issues and PRs, newest first: `state`, `labels`, `sort`, `direction`, `since`,
  `assignee`, `creator`, `mentioned`), labels (add, remove: `404` when absent), comments (list, add,
  `GET` and `PATCH` by id), `PATCH` (close), `GET`, and reactions on issues, PRs and comments (`GET`,
  `POST`: `201`, or `200` for one the user already gave; `DELETE`).
- A path or method ghemu does not serve answers `404 {"message": "Not Found"}`, as GitHub does.
- **PRs:** find by head (`state`, `sort`, `direction`, `base`), files, merge (`merge`, `squash`,
  `rebase`; `405` while checks are pending or failing or on a conflict, `409` when `sha` is not the head;
  a merge into the default branch closes the issues the body names with `close`, `fixes`, `resolved`
  and the like, followed by `#N`), create (`422` for a duplicate head or no commits), `PATCH` (title,
  body, state, base), `requested_reviewers` (list, request, remove; `422` for a non-collaborator), and
  `commits`.
- **Review comments** on lines of a PR's diff: list (`sort`, `direction`, `since`), create by `line` and
  `side` (with `start_line` for a range), by `position` in the file's patch, or on the file
  (`subject_type: file`); reply with `in_reply_to` or `POST .../comments/{id}/replies`; `GET`, `PATCH`,
  `DELETE /pulls/comments/{id}`, and reactions. As on GitHub, each single comment or reply is a review of
  its own, a thread moves to each new head while its file is unchanged there, and goes outdated
  (`position` and `line` null, `original_*` kept) once it changes. `diff_hunk` runs from the hunk's
  header to the line.
- **Reviews:** list, create (`event` `APPROVE`, `REQUEST_CHANGES`, `COMMENT`, or none to leave it
  `PENDING`, with `comments`), `GET`, its comments, and `POST .../reviews/{id}/events` to submit a pending
  one. Only its author sees a pending review and its comments.
- **Commits:** list (`sha`, `path`, `author`, `since`, `until`), `GET /commits/{ref}` with `files` and
  `stats` (or as a diff or patch with `Accept`), the PRs a commit belongs to (`/commits/{ref}/pulls`),
  and its check suites. `GET /compare/{base}...{head}` gives `status`, `ahead_by`, `behind_by`, the merge
  base, up to 250 commits and the files, as JSON, a diff or a patch; it compares a PR's previous head to
  its new one as well as branches.
- **Search:** `GET /search/issues` with words and the qualifiers `repo`, `org`/`user`, `is` and `type`
  (`pr`, `issue`, `open`, `closed`, `merged`, `draft`), `state`, `author`, `assignee`, `involves`,
  `mentions`, `commenter`, `label`, `no`, `base`, `head`, `review-requested`, `reviewed-by`, `review`, and
  `-` to negate; `sort` (`created`, `updated`, `comments`) and `order`.
- **Checks:** check runs (latest per name) and the combined status, of a sha or a branch.
- **Actions:** `workflow_dispatch` (checked against the workflow file at `ref`: `404` missing, `422`
  without the trigger or with wrong inputs; `200` with the run's id for `return_run_details`),
  `GET`/`DELETE /actions/runs/{id}`, `POST .../cancel` (`202`) and `GET .../jobs`.
- **Collaborator permission**, **the repo** (`default_branch`, `clone_url`).
- Paged lists honour `per_page`/`page` and send `Link`.

Beyond the spec, to drive tests: `POST /repos/{o}/{r}/issues`, `GET /repos/{o}/{r}/pulls/{n}`,
`GET /app`, and `POST /repos/{o}/{r}/dispatches` (`repository_dispatch`, whose payload the spec's event
table reads).

**Tokens and permissions.** An installation token has its App's permissions (by default Sofa's:
Contents, Pull requests, Issues write, Metadata read) and sees the installation's repos, or those it was
minted for. A `GITHUB_TOKEN` (`WorkflowToken`) sees one repo, acts as `github-actions[bot]` and has
`actions: write`. Neither has *Workflows*. A personal token sees everything and has every permission.
Permissions are enforced per endpoint (`403 Resource not accessible by integration`): issues, pull
requests, contents (merge, push, `repository_dispatch`) and actions (dispatch, run status). Reading check
runs and statuses is not gated.

**Git** is served over smart HTTP at `/{owner}/{repo}.git` by running `git upload-pack` and
`git receive-pack` (not `git http-backend`, whose CGI host in Go refuses the chunked bodies git sends for
large pushes). Basic auth with any user and a token as the password, or a bearer header. Partial clone and
protocol v2 work. Non-fast-forward pushes are refused even when forced, and a pre-receive hook refuses
new commits under `.github/workflows/` from a token without *Workflows*, with GitHub's message.

**Events** are emitted on every state change, whoever causes it (REST, GraphQL, git, the Go API):
`push` on every branch update (a git push, a merge, a REST ref update, a commit through the Go or control
API, the merge queue), with `before`, `after`, `created`, `deleted`, `forced`, the `compare` URL, up to
20 `commits` with their added, removed and modified files, and `head_commit`; `create` and `delete` for
branches; `issues` (`opened`, `labeled`, `unlabeled`, `edited`, `closed`, `reopened`), `pull_request`
(the same, plus `synchronize` on a push to its head, `closed` with `merged: true`, `review_requested`,
`review_request_removed`, `ready_for_review`, `converted_to_draft`, `edited` with `changes` to the title,
body or base, and `enqueued` and `dequeued` with a `reason`), `pull_request_review.submitted`,
`pull_request_review_comment` (`created` when its review is submitted, `edited`, `deleted`),
`issue_comment.created`, `workflow_dispatch` (with its run's id), `repository_dispatch`,
`workflow_run.completed`, `workflow_job` (`queued`, `in_progress`, `completed`, for each Actions job),
`merge_group` (`checks_requested`, `destroyed` with reason `merged`, `dequeued` or `invalidated`), `check_run`
(`created`, `completed`: CI's stand-in checks, checks made through the control API or Go API, and each
workflow job, whose check run is in its run's suite), `check_suite.completed` (when the suite's last check
run completes, with `head_branch`, `conclusion` and `pull_requests`) and `status`. Check events start no
workflows. Adding a label that is there emits nothing. Payloads are in the shape GitHub writes to `GITHUB_EVENT_PATH`. Each event records whether a
`GITHUB_TOKEN` caused it, for part 2.

**The merge queue** is simplified: any open, non-draft PR on any repo can be enqueued, with GraphQL's
`enqueuePullRequest` and `dequeuePullRequest` or `Human.Enqueue` and `Dequeue` (`MergeQueue` lists it;
`isInMergeQueue` and `mergeQueueEntry` read it). Each queued PR gets a merge group: a merge commit of its
head onto the group ahead of it, or its base branch, on `gh-readonly-queue/<base>/pr-<n>-<head sha>`,
and `merge_group.checks_requested`, which starts `on: merge_group` workflows and the required checks'
stand-in runs on it. When every check and run on the front group is done, a passing group fast-forwards
the base branch to it and merges its PR (`dequeued` with reason `MERGE`); a failing one leaves the queue
(`CI_FAILURE`) and the groups behind it are rebuilt (`invalidated`). A PR that no longer merges leaves
with `MERGE_CONFLICT`. `github-merge-queue[bot]` makes the groups and merges.

## App webhooks

An App with a webhook URL gets every event on the repos it is installed on, for the events it
subscribes to (`AppOptions.Events`; nil means every event ghemu sends, `pull_request_review`,
`pull_request_review_comment`, `push`,
`workflow_job` and `merge_group` included), POSTed as GitHub does: `X-GitHub-Event`,
`X-GitHub-Delivery` (a GUID), `X-GitHub-Hook-ID`, `X-GitHub-Hook-Installation-Target-Type: integration`
and `-Target-ID`, `X-Hub-Signature-256` (HMAC-SHA256 of the body with the secret), and
`User-Agent: GitHub-Hookshot/...`. The body is the event's payload plus `installation`. Events a
`GITHUB_TOKEN` caused are delivered too. Deliveries go out one at a time, in order, in the background
(`WaitDeliveries` waits for them); one fails when the receiver doesn't answer `2xx` within 10 s, and is
not retried.

The App also gets `installation` (`created`, `deleted`) when it is installed or uninstalled, and
`installation_repositories` (`added`, `removed`) when its repo selection changes or a repo is created in
an account it is installed on for all repos. These go only to the App, not to workflows or
`GET /_ghemu/events`.

With the App's JWT: `GET /app/hook/config`, `GET /app/hook/deliveries` (newest first, paged with
`per_page` and `cursor`, the next page in `Link`), `GET /app/hook/deliveries/{id}` (with `request` and
`response`), and `POST /app/hook/deliveries/{id}/attempts`, which redelivers with the same GUID and
`redelivery: true` and answers `202`.

## App user authorization

An App with a `callback_url` can act as a person, as GitHub Apps do for products like Amp. Nothing is
secured beyond echoing `state`: no PKCE, no real consent, and the pages have no sign-in. They act as the
user `?login=` names (remembered in a cookie), else the one `SignIn` or `signin:` picks, else they
ask.

- `GET /login/oauth/authorize?client_id=...&state=...` shows an Authorize button the first time,
  then sends the user to the callback URL (or a `redirect_uri` under it) with `code` and `state`.
- `POST /login/oauth/access_token` takes `client_id`, `client_secret` and either
  `grant_type=authorization_code` with `code` or `grant_type=refresh_token` with `refresh_token`, as
  a form, JSON or Basic auth. It answers JSON when `Accept` asks for it, otherwise urlencoded, as
  GitHub does: a `ghu_` token lasting 8 hours (`expires_in: 28800`) and a single-use `ghr_` refresh
  token lasting six months. Errors are `200` with `error` (`bad_verification_code`,
  `bad_refresh_token`, `incorrect_client_credentials`).
- A `ghu_` token acts as the user. It reaches a repo only when an installation of the App covers the
  repo and the user can see it (a collaborator, or the repo is public; org membership is not
  modelled). On that repo it has the installation's permissions capped by the user's role: `read`
  reads, `triage` also writes issues and PRs, `write` and `maintain` write. REST, GraphQL and git
  enforce this.
- With that token: `GET /user`, `GET /user/installations` (those the user reaches, with
  `total_count`), and `GET /user/installations/{id}/repositories` (with the user's `permissions` on
  each).
- `/apps/{slug}/installations/new` (and `select_target`) picks an account (the user or any org),
  then all or selected repos, installs the App, and sends the user to the setup URL with
  `installation_id`, `setup_action=install` and `state`. `/settings/installations/{id}` changes the
  repo selection (to the setup URL with `setup_action=update` when `setup_on_update` is set) and
  accepts new permissions.
- Revoking (`RevokeAuthorization`, or `DELETE /_ghemu/apps/{id}/authorizations/{login}`) makes the
  user's tokens `401`, voids their refresh tokens and codes, and sends the App
  `github_app_authorization.revoked`. After `SetAppPermissions`, installations keep their permissions
  until `AcceptPermissions` or the settings page accepts the new ones, which sends
  `installation.new_permissions_accepted`.

The device flow is not emulated.

## The gh CLI

The `gh` CLI works against ghemu for the everyday work of a person or a coding agent: `gh issue`
(create, list, view, comment, edit, close, reopen, status), `gh label`, `gh pr` (create, list, view,
diff, checks, comment, edit, review, ready, merge, checkout, close, reopen, status), `gh workflow`
(list, view, run, enable, disable), `gh run` (list, view, `--log`, `--log-failed`, watch, rerun,
cancel, delete) and `gh api`. For this ghemu serves GraphQL at `/api/graphql` (the part of GitHub's
schema `gh` uses, plus the introspection it does to pick features) and the REST endpoints `gh` calls:
`/user`, `/meta`, labels, branches and git refs, contents, workflows, runs, jobs and their logs.

GraphQL also covers what an agent reads for a PR or commit preview and review: `reviewThreads` with
their comments (`path`, `line`, `diffSide`, `isResolved`, `isOutdated`, `diffHunk`, `replyTo`),
`resolveReviewThread`, `unresolveReviewThread`, `addPullRequestReviewThread`,
`addPullRequestReviewThreadReply`, `addPullRequestReviewComment`, `updatePullRequestReviewComment`,
`deletePullRequestReviewComment`, `submitPullRequestReview`, `addPullRequestReview` with `threads`,
`addReaction`, `removeReaction` and `reactionGroups`; `repository.object(oid:|expression:)` as a
`Commit` with `author`, `committer`, `additions`, `deletions`, `changedFilesIfAvailable`, `parents`,
`associatedPullRequests`, `checkSuites` and `status`; and `statusCheckRollup.contexts` with
`checkRunCount`, `statusContextCount` and the counts by state.

`gh` speaks only HTTPS to a GitHub Enterprise host, unless it is told to use a Unix socket, and it
matches git remotes to its host without the port. So serve ghemu on a socket too, and point `gh` at
the socket with the host of the clone URL:

```sh
ghemu serve --listen 127.0.0.1:3000 --socket /tmp/ghemu.sock --setup ghemu.yaml
export GH_CONFIG_DIR=/tmp/gh GH_HOST=127.0.0.1 GH_ENTERPRISE_TOKEN=ghp_alice
gh config set http_unix_socket /tmp/ghemu.sock
git clone http://alice:ghp_alice@127.0.0.1:3000/kiesit/sopiix.git && cd sopiix
gh pr list
```

Step output a Runner writes to `Job.Log` (`ExecRunner` writes it there) is the step's log. Not there:
forks, milestones, projects, releases, artifacts (always none), and
`gh issue delete`. A field ghemu does not know is a GraphQL error, so a gap shows at once.

## The web UI

Open the emulator's base URL in a browser. The pages are laid out like GitHub's and live at GitHub's
URLs, so every `html_url` ghemu returns opens one: the repos and recent events (`/`), an owner's repos
(`/{owner}`), code (`/{o}/{r}`, `/tree/{ref}/{path}`, `/blob/{ref}/{path}`, `/commits/{ref}`,
`/commit/{sha}`, `/compare/{base}...{head}`), issues and pull requests with their timeline, reviews,
checks and diff, review threads in the conversation and on their lines (`/issues`, `/pulls`,
`/issues/{n}`, `/pull/{n}`, `/pull/{n}/files`), and Actions (`/actions`, `/actions/runs/{id}`, its jobs
and steps). Times are on the emulator's clock. The UI only changes labels: an issue's or PR's sidebar
adds and removes them as the repo owner, since the UI has no sign-in. Do everything else through the
REST API or git.
Templates are embedded in the binary (`ui/`) and use no JavaScript.

## Actions

With `Options.Runner` (or `--sofa`), ghemu runs workflows as GitHub does for Sofa:

- **Triggers.** An event starts the workflows on the default branch whose `on:` matches (event, `types`,
  `branches`, `workflows`); a `push` and a `merge_group` start those of the commit they are about, on its
  branch; a job whose `if:` is false is `skipped`. Events a `GITHUB_TOKEN` caused start
  nothing, except `workflow_dispatch` and `repository_dispatch`. Expressions cover what Sofa's generated
  workflows use: contexts (`github`, `inputs`, `secrets`, `env`), operators, and `contains`,
  `startsWith`, `endsWith`, `fromJSON`, `toJSON`, `format`, `join`.
- **Timing**, as recorded on an idle queue: the run exists at once, its job is created about 3 s later
  and starts about 3 s after that. `Options.Speed` (`--speed`) divides these waits, the wait of a
  pending run in a concurrency group, cron's lateness and the `Retry-After` of `rate_limit`, to trade
  realism for a faster suite; fault delays keep their own maximums.
- **Concurrency groups:** one run active; a new run cancels the one pending before it (which ends with
  no jobs) and waits as `pending`; `cancel-in-progress: true` cancels the active one instead.
- **Jobs.** Each step whose `run:` starts with `sofa` is handed to the Runner, with `GITHUB_*`, the
  `env:` blocks and `${{ }}` evaluated, and a `GITHUB_TOKEN` that ends with the job. Other steps
  (installs) succeed without running. A non-zero exit fails the job. `ExecRunner(sofaPath, out)` runs
  steps with `bash -e -c`, with that binary as `sofa` on `PATH`.
- **Timeouts and cancels** end the step, job and run `cancelled` and kill the step's process group.
  `timeout-minutes` defaults to 360.
- **Cron** fires 1 to 10 minutes after each slot.
- **CI.** Each required check gets a stand-in run named after it; completing the check completes the
  run and emits `workflow_run.completed` with its `head_branch`.

Without a Runner, a dispatch only makes a queued run, as in v0.2.0.

**The virtual clock and seeded scheduler.** On a `ManualClock`, everything scheduled (jobs starting,
timeouts, cron, delayed faults) happens as `Advance` passes its time, in order. A step's result is
applied when the clock next moves or on `WaitJobs()`, never in between, so the same seed and the same
calls replay the same runs. Delays and faults draw from `Options.Seed`.

**Faults** (`Options.Faults`, `SetFaults`, `--faults`), each a probability. `FaultLog()` lists those
injected.

| Kind | Field | What happens |
|---|---|---|
| `duplicate_event` | `DuplicateEvent` | an event starts its workflow a second time, 1 to 30 s later |
| `late_event` | `LateEvent` | an event starts its workflow 5 s to `LateEventMax` (2 min) late |
| `delayed_dispatch` | `DelayDispatch` | a queued run waits 10 s to `DispatchDelayMax` (5 min) longer |
| `cancelled_pending` | `CancelPending` | a queued run is cancelled before its jobs exist |
| `status_lag` | `StatusLag` | `GET /actions/runs/{id}` shows the run as it was 1 s to `StatusLagMax` (1 min) ago |
| `server_error` | `ServerError` | a REST call answers `500`, `502` or `503` and does nothing |
| `rate_limit` | `RateLimit` | a REST call answers `429` with `Retry-After` (60 s ÷ `Speed`) and does nothing |
| `expired_token` | `ExpireToken` | a new token stops working 30 s to 10 min after it is minted |
| `push_race` | `PushRace` | a commit lands on a PR's head just before a merge through the API |
| `skipped_cron` | `SkipCron` | a cron slot is dropped |
| `dropped_delivery` | `DropDelivery` | a webhook delivery is sent nowhere and listed as timed out |
| `duplicate_delivery` | `DuplicateDelivery` | a webhook delivery is sent again, same GUID, 1 to 30 s later |
| `late_delivery` | `LateDelivery` | a webhook delivery is sent 5 s to `LateDeliveryMax` (2 min) late |

## Developing

```sh
go test ./...
```

The tests use the real git client against a served emulator.
