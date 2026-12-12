# ghemu

`ghemu` is a GitHub emulator written in Go.

It is not meant to be general purpose (like my `kubemu` project is), instead it just implements whatever I need to.

Plan is that it will also have a minimalistic UI, but it will never be _real_ in the sense that all security features and such would really work. It behaves like GitHub, but it can act in surprising ways under the hood that would be bad for actual forge.

## Status

ghemu implements **part 1 (REST, git and events)** of Sofa's
[`docs/github.md`](https://github.com/kiesit/sofa/blob/main/docs/github.md), its brief. All 12 of that
part's acceptance scenarios pass (`acceptance_test.go`), and every response and payload has the shape of
GitHub's own examples and of what real GitHub sent when recorded (`fixtures_test.go`, see
[`testdata/fixtures`](testdata/fixtures/README.md)).

Part 2 (Actions and faults) is not started: workflows don't run, `workflow_dispatch` only records the
request and makes a queued run, and there are no faults or seeded scheduler yet.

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
app, _ := emu.CreateApp(ghemu.AppOptions{Slug: "sofa"}) // app.ID, app.PrivateKeyPEM for Sofa
emu.Install(app.ID, "kiesit")

alice := emu.As("alice")                           // act as a human
n, _ := alice.OpenIssue("kiesit/sopiix", "Fix it", "body")
alice.AddLabels("kiesit/sopiix", n, "TODO")
ev, _ := emu.LastEvent()                           // issues.labeled
ev.WritePayload(dir + "/event.json")               // what GITHUB_EVENT_PATH holds

// Point Sofa at emu.APIURL() (GitHub Enterprise Server style, <url>/api/v3)
// and clone from emu.CloneURL("kiesit/sopiix").
emu.CompleteChecks("kiesit/sopiix", sha, "success") // let a merge through
emu.Dispatches("kiesit/sopiix")                     // what was dispatched
emu.SetRunStatus("kiesit/sopiix", runID, "completed", "success")
env, _ := emu.JobEnv("kiesit/sopiix", runID, eventPath) // GITHUB_* for running a job by hand
```

The Go API covers setup (`CreateRepo`, `CreateApp`, `Install`, `SetCollaborator`, tokens), acting as a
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
| `--seed` | seed for minted tokens |

```yaml
users: [alice]
repos:
  - name: kiesit/sopiix
    source: ../sopiix            # copy the branches of a local git repo; or `files:` for a first commit
    collaborators: {alice: write}
    required_checks: [ci]
apps:
  - slug: sofa
    key_file: sofa.pem           # read if it exists, else written
    install: [kiesit]            # an account (all its repos) or owner/repo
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
| `POST /apps` → `id`, `private_key`; `POST /apps/{id}/installations` | Apps |
| `POST /tokens` (`kind`: `personal`, `workflow`, `installation`); `POST /tokens/{t}/expire` | tokens |
| `POST /repos/{o}/{r}/commits` | push a commit as someone, without git |
| `POST /repos/{o}/{r}/check-runs`, `PATCH .../check-runs/{id}`, `POST .../checks/complete`, `POST .../statuses` | checks |
| `GET/POST /repos/{o}/{r}/runs`, `PATCH/DELETE .../runs/{id}`, `GET .../runs/{id}/env`, `GET .../dispatches` | Actions |
| `GET /events?since=N`, `GET /events/{seq}/payload` | events, and one payload as `GITHUB_EVENT_PATH` holds it |
| `POST /clock` (`advance`, `set`) | the manual clock |

## What it serves

REST at `/api/v3`, everything in `docs/github.md` part 1:

- **Apps:** `GET /repos/{o}/{r}/installation` and `POST /app/installations/{id}/access_tokens` (JWT).
  JWTs are checked: RS256 by the App's key, `iss`, `iat` in the past, `exp` in the future and at most 10
  minutes after `iat`. Installation tokens last an hour (`Options.TokenTTL`).
- **Issues:** labels (add, remove: `404` when absent), comments, `PATCH` (close), `GET`.
- **PRs:** find by head (`state`, `sort`, `direction`, `base`), files, merge (`merge`, `squash`,
  `rebase`; `405` while checks are pending or failing or on a conflict, `409` when `sha` is not the head),
  create (`422` for a duplicate head or no commits).
- **Checks:** check runs (latest per name) and the combined status, of a sha or a branch.
- **Actions:** `workflow_dispatch` (checked against the workflow file at `ref`: `404` missing, `422`
  without the trigger or with wrong inputs) and `GET /actions/runs/{id}`.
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

**Events** are emitted on every state change, whoever causes it (REST, git, the Go API): `issues`
(`opened`, `labeled`, `unlabeled`, `edited`, `closed`, `reopened`), `pull_request` (the same, plus
`synchronize` on a push to its head, and `closed` with `merged: true`), `issue_comment.created`,
`workflow_dispatch` (with its run's id) and `repository_dispatch`. Adding a label that is there emits
nothing. Payloads are in the shape GitHub writes to `GITHUB_EVENT_PATH`. Each event records whether a
`GITHUB_TOKEN` caused it, for part 2.

## Developing

```sh
go test ./...
```

The tests use the real git client against a served emulator.
