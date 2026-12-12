package ghemu_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
	"github.com/maikdotfi/ghemu/ghemutest"
)

const repoName = "kiesit/sopiix"

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// world is an emulator set up as Sofa sees GitHub: an org repo, Sofa's App
// installed on it, a human collaborator.
type world struct {
	t      *testing.T
	emu    *ghemu.Emulator
	clock  *ghemu.ManualClock
	app    ghemu.App
	instID int64
	token  string // an installation token
	alice  *ghemu.Human
}

func newWorld(t *testing.T, opts ...func(*ghemu.Options, *ghemu.RepoOptions)) *world {
	t.Helper()
	clock := ghemu.NewManualClock(t0)
	o := ghemu.Options{Clock: clock, Seed: 1, MaxPerPage: 2}
	ro := ghemu.RepoOptions{
		Files: map[string]string{
			"README.md":                            "# sopiix\n",
			".github/workflows/sofa-step.yml":      stepWorkflow,
			".github/workflows/sofa-reconcile.yml": "name: sofa-reconcile\non:\n  workflow_dispatch:\n  schedule:\n    - cron: '*/15 * * * *'\njobs: {}\n",
		},
		Collaborators: map[string]string{"alice": "write"},
	}
	for _, f := range opts {
		f(&o, &ro)
	}
	emu := ghemutest.New(t, o)
	if err := emu.CreateRepo(repoName, ro); err != nil {
		t.Fatal(err)
	}
	app, err := emu.CreateApp(ghemu.AppOptions{Slug: "sofa"})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := emu.Install(app.ID, "kiesit")
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, emu: emu, clock: clock, app: app, instID: inst, alice: emu.As("alice")}
	w.token = w.installationToken()
	return w
}

const stepWorkflow = `name: sofa-step
on:
  workflow_dispatch:
    inputs:
      run:
        required: true
      step:
        required: true
      attempt:
        required: true
jobs:
  step:
    runs-on: ubuntu-latest
    steps:
      - run: sofa step
`

// installationToken mints a token the way Sofa does: through a JWT.
func (w *world) installationToken() string {
	w.t.Helper()
	jwt, err := ghemu.SignAppJWT(w.app.ID, w.app.PrivateKeyPEM, w.clock.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	var inst struct{ ID int64 }
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/installation", jwt, nil), 200, &inst)
	var tok struct {
		Token     string
		ExpiresAt string `json:"expires_at"`
	}
	w.mustJSON(w.call("POST", "/app/installations/"+itoa(inst.ID)+"/access_tokens", jwt, map[string]any{"repositories": []string{"sopiix"}}), 201, &tok)
	if tok.Token == "" || tok.ExpiresAt != w.clock.Now().Add(time.Hour).Format(time.RFC3339) {
		w.t.Fatalf("token %+v", tok)
	}
	return tok.Token
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (w *world) call(method, path, token string, body any) resp {
	w.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, w.emu.APIURL()+path, rd)
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, header: res.Header, body: b}
}

func (w *world) mustJSON(r resp, status int, v any) {
	w.t.Helper()
	if r.status != status {
		w.t.Fatalf("status %d, want %d: %s", r.status, status, r.body)
	}
	if v != nil {
		if err := json.Unmarshal(r.body, v); err != nil {
			w.t.Fatalf("decode %s: %v", r.body, err)
		}
	}
}

func (w *world) wantStatus(r resp, status int) {
	w.t.Helper()
	if r.status != status {
		w.t.Fatalf("status %d, want %d: %s", r.status, status, r.body)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// git runs the git client in dir.
func git(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=agent", "-c", "user.email=agent@example.com", "-c", "protocol.version=2"}, args...)...)
	cmd.Dir = dir
	env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t, dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

// payload decodes an event's payload.
func payload(t *testing.T, ev ghemu.Event) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func dig(m any, path ...string) any {
	for _, p := range path {
		mm, ok := m.(map[string]any)
		if !ok {
			return nil
		}
		m = mm[p]
	}
	return m
}
