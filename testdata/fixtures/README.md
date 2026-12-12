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

They hold no private data: they are public examples, not recordings from `kiesit`.

Still to do (Sofa's roadmap, phase 2): record real responses and payloads from the scratch repo in
`kiesit` with `gh api` and a workflow that saves its `GITHUB_EVENT_PATH`, scrub them of tokens, private
content and user details, and add them here.
