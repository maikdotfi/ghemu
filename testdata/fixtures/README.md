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

The examples hold no private data: they are public examples, not recordings from `kiesit`.

## Recorded from real GitHub

`recorded/` holds payloads and responses recorded on 2026-12-12 from
[`kiesit/ghemu-scratch`](https://github.com/kiesit/ghemu-scratch), a private scratch repo with nothing
in it but what `record/record.sh` puts there. `fixtures_test.go` checks ghemu against these as well as
the examples, so they catch fields GitHub added after its examples were written.

- `recorded/webhooks/`: what GitHub wrote to `GITHUB_EVENT_PATH`, saved by `record/record.yml`.
  `issue_comment.created.pr.json` is a comment on a PR.
- `recorded/rest/`: responses from `gh api`. `issues-page1.link` is the `Link` header of a paged list.
- `recorded/errors/`: `{"status": <code>, "body": <body>}` of calls that fail.

Not recorded: `installation.json` and `installation-token.json`, which need the GitHub App's key; and
a merge refused while checks are pending (`405`), which needs branch protection or a ruleset, and
GitHub Free has neither on private repos.

What real GitHub does that Sofa's spec (`docs/github.md`) doesn't say:

- **A stranger's permission is not a `404`.** For a user who exists but isn't a collaborator,
  `GET /collaborators/{user}/permission` answers `200` with `"permission": "none"`
  (`recorded/rest/collaborator-permission-stranger.json`). Acceptance scenario 11 and ghemu still say
  `404`, and this fixture is not checked, until the spec is corrected.
- Error bodies carry `"status"` as a string, besides `message` and `documentation_url`.

### Recording again

**Keep `kiesit/ghemu-scratch`:** it is used again in Sofa's phase 4 to record Actions behaviour for part
2, and whenever these need refreshing. Every run adds an issue and a merged PR to it.

```sh
# once: record.yml must be on the scratch repo's default branch
cp testdata/fixtures/record/record.yml <scratch checkout>/.github/workflows/record.yml  # commit, push

testdata/fixtures/record/record.sh kiesit/ghemu-scratch /tmp/raw     # unscrubbed: never commit
testdata/fixtures/record/scrub.sh /tmp/raw testdata/fixtures/recorded
```

`scrub.sh` turns the recording account into `alice` (id `1001`), makes every email a noreply address,
and blanks `temp_clone_token`. It fails if the account's login, id or node id, or a token, is left.
Read the diff before committing anyway.
