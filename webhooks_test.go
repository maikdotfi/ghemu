package ghemu_test

// Issues #6, #7 and #8: an App's webhook, its installations, and check
// events.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
)

// receiver is an App's webhook endpoint.
type receiver struct {
	mu     sync.Mutex
	got    []hookReq
	status int // what it answers; 0 means 200
}

type hookReq struct {
	header http.Header
	body   []byte
}

func (h hookReq) event() string { return h.header.Get("X-GitHub-Event") }

func (h hookReq) payload(t *testing.T) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(h.body, &p); err != nil {
		t.Fatalf("%s: %s", err, h.body)
	}
	return p
}

func newReceiver(t *testing.T) (*receiver, string) {
	rc := &receiver{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.got = append(rc.got, hookReq{r.Header.Clone(), b})
		st := rc.status
		rc.mu.Unlock()
		if st == 0 {
			st = 200
		}
		w.WriteHeader(st)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	return rc, srv.URL
}

func (rc *receiver) all() []hookReq {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]hookReq(nil), rc.got...)
}

// last returns the last delivery of event (and action, if not empty).
func (rc *receiver) last(t *testing.T, event, action string) hookReq {
	t.Helper()
	got := rc.all()
	for i := len(got) - 1; i >= 0; i-- {
		if got[i].event() == event && (action == "" || got[i].payload(t)["action"] == action) {
			return got[i]
		}
	}
	t.Fatalf("no %s.%s delivery among %d", event, action, len(got))
	return hookReq{}
}

const hookSecret = "It's a Secret to Everybody"

// hookApp creates an App with a webhook on rc's URL and installs it on
// kiesit.
func (w *world) hookApp(url string, events ...string) (ghemu.App, int64) {
	w.t.Helper()
	app, err := w.emu.CreateApp(ghemu.AppOptions{Slug: "sofa-service", WebhookURL: url, WebhookSecret: hookSecret, Events: events})
	if err != nil {
		w.t.Fatal(err)
	}
	inst, err := w.emu.Install(app.ID, "kiesit")
	if err != nil {
		w.t.Fatal(err)
	}
	return app, inst
}

func (w *world) jwtFor(app ghemu.App) string {
	jwt, err := ghemu.SignAppJWT(app.ID, app.PrivateKeyPEM, w.clock.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	return jwt
}

func TestWebhookDelivery(t *testing.T) {
	w := newWorld(t)
	rc, url := newReceiver(t)
	app, inst := w.hookApp(url)

	n, _ := w.alice.OpenIssue(repoName, "Fix it", "body")
	w.alice.AddLabels(repoName, n, "TODO")
	// A GITHUB_TOKEN's events start no workflows, but webhooks get them.
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/issues/"+itoa(int64(n))+"/comments", gh, map[string]any{"body": "from CI"}), 201)
	w.emu.WaitDeliveries()

	h := rc.last(t, "issues", "labeled")
	mac := hmac.New(sha256.New, []byte(hookSecret))
	mac.Write(h.body)
	if got, want := h.header.Get("X-Hub-Signature-256"), "sha256="+hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Fatalf("signature %s, want %s", got, want)
	}
	for k, v := range map[string]string{
		"Content-Type": "application/json", "X-GitHub-Hook-Installation-Target-Type": "integration",
		"X-GitHub-Hook-Installation-Target-ID": itoa(app.ID),
	} {
		if h.header.Get(k) != v {
			t.Errorf("%s: %q, want %q", k, h.header.Get(k), v)
		}
	}
	if h.header.Get("X-GitHub-Delivery") == "" || h.header.Get("X-GitHub-Hook-ID") == "" || h.header.Get("User-Agent")[:16] != "GitHub-Hookshot/" {
		t.Errorf("headers %v", h.header)
	}
	p := h.payload(t)
	if dig(p, "installation", "id") != float64(inst) || dig(p, "label", "name") != "TODO" || dig(p, "issue", "number") != float64(n) {
		t.Fatalf("payload %s", h.body)
	}
	// The body is the event's payload plus the installation.
	ev := lastEvent(t, w, "issues", "labeled")
	var want map[string]any
	json.Unmarshal(ev.Payload, &want)
	delete(p, "installation")
	if a, b := mustMarshal(t, p), mustMarshal(t, want); a != b {
		t.Fatalf("delivered %s\nevent %s", a, b)
	}
	if c := rc.last(t, "issue_comment", "created"); dig(c.payload(t), "comment", "body") != "from CI" {
		t.Fatalf("comment delivery %s", c.body)
	}
	// Every installation's App gets its events: Sofa's own App has no webhook.
	for _, d := range w.emu.Deliveries(w.app.ID) {
		t.Fatalf("an App without a webhook URL got %+v", d)
	}

	jwt := w.jwtFor(app)
	var cfg map[string]any
	w.mustJSON(w.call("GET", "/app/hook/config", jwt, nil), 200, &cfg)
	if cfg["url"] != url || cfg["content_type"] != "json" || cfg["secret"] != "********" {
		t.Fatalf("config %v", cfg)
	}
	checkShape(t, "rest/webhook-config.json", w.call("GET", "/app/hook/config", jwt, nil).body)
	// An installation token is not the App.
	w.wantStatus(w.call("GET", "/app/hook/deliveries", w.token, nil), 401)
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type apiDelivery struct {
	ID             int64
	GUID           string
	Redelivery     bool
	Status         string
	StatusCode     int `json:"status_code"`
	Event          string
	Action         string
	InstallationID int64  `json:"installation_id"`
	RepositoryID   *int64 `json:"repository_id"`
	Request        struct {
		Headers map[string]string
		Payload map[string]any
	}
	Response struct{ Payload string }
}

// A receiver that was down catches up through the deliveries API.
func TestWebhookDeliveriesAPI(t *testing.T) {
	w := newWorld(t) // MaxPerPage 2
	rc, url := newReceiver(t)
	app, inst := w.hookApp(url)
	jwt := w.jwtFor(app)

	rc.mu.Lock()
	rc.status = 503
	rc.mu.Unlock()
	n, _ := w.alice.OpenIssue(repoName, "One", "")
	w.alice.AddLabels(repoName, n, "a")
	w.alice.AddLabels(repoName, n, "b")
	w.emu.WaitDeliveries()
	rc.mu.Lock()
	rc.status = 0
	rc.mu.Unlock()

	// installation.created, issues.opened, issues.labeled ×2: newest first,
	// two to a page, with the cursor in Link.
	var all []apiDelivery
	path := "/app/hook/deliveries?per_page=2"
	for range 5 {
		r := w.call("GET", path, jwt, nil)
		var page []apiDelivery
		w.mustJSON(r, 200, &page)
		all = append(all, page...)
		next := nextLink(r.header.Get("Link"))
		if next == "" {
			break
		}
		path = next[len(w.emu.APIURL()):]
	}
	if len(all) != 4 {
		t.Fatalf("%d deliveries: %+v", len(all), all)
	}
	for i := 1; i < len(all); i++ {
		if all[i].ID >= all[i-1].ID {
			t.Fatalf("not newest first: %+v", all)
		}
	}
	// installation.created came before the receiver went down.
	if all[3].Event != "installation" || all[3].Action != "created" || all[3].RepositoryID != nil || all[3].StatusCode != 200 {
		t.Fatalf("oldest %+v", all[3])
	}
	newest := all[0]
	if newest.Event != "issues" || newest.Action != "labeled" || newest.StatusCode != 503 || newest.Status == "OK" ||
		newest.InstallationID != inst || newest.RepositoryID == nil || newest.Redelivery {
		t.Fatalf("newest %+v", newest)
	}
	checkShape(t, "rest/hook-deliveries.json", w.call("GET", "/app/hook/deliveries", jwt, nil).body)

	var one apiDelivery
	r := w.call("GET", "/app/hook/deliveries/"+itoa(newest.ID), jwt, nil)
	w.mustJSON(r, 200, &one)
	checkShape(t, "rest/hook-delivery.json", r.body)
	if one.Request.Headers["X-GitHub-Delivery"] != newest.GUID || dig(one.Request.Payload, "label", "name") != "b" || one.Response.Payload != "ok" {
		t.Fatalf("delivery %+v", one)
	}
	w.wantStatus(w.call("GET", "/app/hook/deliveries/1", jwt, nil), 404)

	// Redeliver the newest: the same GUID, marked as a redelivery.
	before := len(rc.all())
	w.wantStatus(w.call("POST", "/app/hook/deliveries/"+itoa(newest.ID)+"/attempts", jwt, nil), 202)
	w.emu.WaitDeliveries()
	got := rc.all()
	if len(got) != before+1 || got[before].header.Get("X-GitHub-Delivery") != newest.GUID ||
		dig(got[before].payload(t), "label", "name") != "b" {
		t.Fatalf("redelivered %d: %v", len(got)-before, got[len(got)-1].header)
	}
	var page []apiDelivery
	w.mustJSON(w.call("GET", "/app/hook/deliveries?per_page=1", jwt, nil), 200, &page)
	if page[0].GUID != newest.GUID || !page[0].Redelivery || page[0].StatusCode != 200 || page[0].Status != "OK" || page[0].ID == newest.ID {
		t.Fatalf("redelivery listed as %+v", page[0])
	}
}

var nextRe = regexp.MustCompile(`<([^>]+)>; rel="next"`)

func nextLink(link string) string {
	if m := nextRe.FindStringSubmatch(link); m != nil {
		return m[1]
	}
	return ""
}

// first returns the first element of the array at path.
func first(m any, path ...string) any {
	a, _ := dig(m, path...).([]any)
	if len(a) == 0 {
		return nil
	}
	return a[0]
}

func TestWebhookFaults(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		faults ghemu.Faults
	}{
		{"dropped_delivery", ghemu.Faults{DropDelivery: 1}},
		{"duplicate_delivery", ghemu.Faults{DuplicateDelivery: 1}},
		{"late_delivery", ghemu.Faults{LateDelivery: 1, LateDeliveryMax: 20 * time.Second}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			w := newWorld(t)
			rc, url := newReceiver(t)
			app, _ := w.hookApp(url, "issues")
			w.emu.WaitDeliveries()
			start := len(rc.all())
			w.emu.SetFaults(tc.faults)
			w.alice.OpenIssue(repoName, "x", "")
			w.emu.SetFaults(ghemu.Faults{})
			w.emu.WaitDeliveries()
			got := rc.all()[start:]
			ds := w.emu.Deliveries(app.ID)
			last := ds[len(ds)-1]
			log := w.emu.FaultLog()
			if len(log) != 1 || log[0].Kind != tc.kind {
				t.Fatalf("fault log %+v", log)
			}
			switch tc.kind {
			case "dropped_delivery":
				w.clock.Advance(time.Minute)
				w.emu.WaitDeliveries()
				if len(rc.all()) != start || last.StatusCode != 0 || last.Status == "OK" || last.Event != "issues" {
					t.Fatalf("dropped: received %d, listed %+v", len(rc.all())-start, last)
				}
			case "duplicate_delivery":
				if len(got) != 1 {
					t.Fatalf("%d before the duplicate", len(got))
				}
				w.clock.Advance(30 * time.Second)
				w.emu.WaitDeliveries()
				got = rc.all()[start:]
				if len(got) != 2 || got[0].header.Get("X-GitHub-Delivery") != got[1].header.Get("X-GitHub-Delivery") || string(got[0].body) != string(got[1].body) {
					t.Fatalf("duplicate: %d deliveries", len(got))
				}
			case "late_delivery":
				if len(got) != 0 {
					t.Fatal("a late delivery came at once")
				}
				w.clock.Advance(4 * time.Second)
				w.emu.WaitDeliveries()
				if len(rc.all()) != start {
					t.Fatal("a late delivery came within 5 s")
				}
				w.clock.Advance(16 * time.Second)
				w.emu.WaitDeliveries()
				if len(rc.all()) != start+1 {
					t.Fatalf("late: %d deliveries after 20 s", len(rc.all())-start)
				}
			}
		})
	}
}

// Issue #7: an App lists its installations and their repos, and hears when
// they change.
func TestInstallations(t *testing.T) {
	w := newWorld(t)
	rc, url := newReceiver(t)
	app, inst := w.hookApp(url, "issues")
	jwt := w.jwtFor(app)
	w.emu.WaitDeliveries()

	h := rc.last(t, "installation", "created")
	p := h.payload(t)
	if dig(p, "installation", "id") != float64(inst) || dig(p, "installation", "account", "login") != "kiesit" ||
		len(p["repositories"].([]any)) != 1 || dig(first(p, "repositories"), "full_name") != repoName {
		t.Fatalf("installation.created %s", h.body)
	}
	checkShape(t, "webhooks/installation.created.json", h.body)

	var ins []struct {
		ID                  int64
		Account             struct{ Login string }
		RepositorySelection string `json:"repository_selection"`
		Events              []string
		Permissions         map[string]string
	}
	r := w.call("GET", "/app/installations", jwt, nil)
	w.mustJSON(r, 200, &ins)
	checkShape(t, "rest/installations.json", r.body)
	if len(ins) != 1 || ins[0].ID != inst || ins[0].Account.Login != "kiesit" || ins[0].RepositorySelection != "all" ||
		len(ins[0].Events) != 1 || ins[0].Events[0] != "issues" || ins[0].Permissions["issues"] != "write" {
		t.Fatalf("installations %+v", ins)
	}

	// A repo created in the org joins the "all" installation.
	if err := w.emu.CreateRepo("kiesit/other", ghemu.RepoOptions{}); err != nil {
		t.Fatal(err)
	}
	w.emu.WaitDeliveries()
	h = rc.last(t, "installation_repositories", "added")
	checkShape(t, "webhooks/installation_repositories.added.json", h.body)
	if p := h.payload(t); p["repository_selection"] != "all" {
		t.Fatalf("added %s", h.body)
	}
	if added := h.payload(t)["repositories_added"].([]any); len(added) != 1 || added[0].(map[string]any)["full_name"] != "kiesit/other" {
		t.Fatalf("added %s", h.body)
	}

	tok, _, err := w.emu.InstallationToken(inst)
	if err != nil {
		t.Fatal(err)
	}
	var repos struct {
		TotalCount   int `json:"total_count"`
		Repositories []struct {
			FullName string `json:"full_name"`
		}
	}
	r = w.call("GET", "/installation/repositories?per_page=1", tok, nil)
	w.mustJSON(r, 200, &repos)
	checkShape(t, "rest/installation-repositories.json", r.body)
	if repos.TotalCount != 2 || len(repos.Repositories) != 1 || repos.Repositories[0].FullName != repoName || nextLink(r.header.Get("Link")) == "" {
		t.Fatalf("repositories %+v, Link %q", repos, r.header.Get("Link"))
	}
	// w.token is minted for sopiix alone; a personal token is not an installation's.
	w.mustJSON(w.call("GET", "/installation/repositories", w.token, nil), 200, &repos)
	if repos.TotalCount != 1 {
		t.Fatalf("a token for one repo sees %+v", repos)
	}
	w.wantStatus(w.call("GET", "/installation/repositories", w.emu.PersonalToken("alice", ""), nil), 403)

	// Narrowing the selection removes kiesit/other.
	if err := w.emu.SetInstallationRepos(inst, "sopiix"); err != nil {
		t.Fatal(err)
	}
	w.emu.WaitDeliveries()
	h = rc.last(t, "installation_repositories", "removed")
	checkShape(t, "webhooks/installation_repositories.removed.json", h.body)
	if p := h.payload(t); p["repository_selection"] != "selected" || len(p["repositories_removed"].([]any)) != 1 ||
		p["repositories_removed"].([]any)[0].(map[string]any)["full_name"] != "kiesit/other" {
		t.Fatalf("removed %s", h.body)
	}

	// Uninstalling sends installation.deleted, and its tokens stop working.
	if err := w.emu.Uninstall(inst); err != nil {
		t.Fatal(err)
	}
	w.emu.WaitDeliveries()
	checkShape(t, "webhooks/installation.deleted.json", rc.last(t, "installation", "deleted").body)
	w.wantStatus(w.call("GET", "/installation/repositories", tok, nil), 401)
	w.mustJSON(w.call("GET", "/app/installations", jwt, nil), 200, &ins)
	if len(ins) != 0 {
		t.Fatalf("installations after uninstalling %+v", ins)
	}
	// Installation events go to the App alone, not to workflows.
	for _, ev := range w.emu.Events(0) {
		if ev.Name == "installation" || ev.Name == "installation_repositories" {
			t.Fatalf("event %s.%s", ev.Name, ev.Action)
		}
	}
	// The App subscribes to issues only.
	for _, d := range w.emu.Deliveries(app.ID) {
		if d.Event != "issues" && d.Event != "installation" && d.Event != "installation_repositories" {
			t.Fatalf("delivered %s", d.Event)
		}
	}
}

// Issue #8: CI finishing on a PR's branch sends check_run and check_suite.
func TestCheckEvents(t *testing.T) {
	w := newWorld(t, func(_ *ghemu.Options, ro *ghemu.RepoOptions) { ro.RequiredChecks = []string{"ci", "lint"} })
	rc, url := newReceiver(t)
	w.hookApp(url, "check_run", "check_suite", "status")
	pr, sha := w.openPR("feature", map[string]string{"f.txt": "f\n"})

	created := lastEvent(t, w, "check_run", "created")
	checkShape(t, "webhooks/check_run.created.json", created.Payload)
	if p := payload(t, created); dig(p, "check_run", "head_sha") != sha || dig(p, "check_run", "status") != "queued" {
		t.Fatalf("created %s", created.Payload)
	}

	var runs struct {
		CheckRuns []struct {
			ID   int64
			Name string
		} `json:"check_runs"`
	}
	w.mustJSON(w.call("GET", "/repos/"+repoName+"/commits/"+sha+"/check-runs", w.token, nil), 200, &runs)
	var lint int64
	for _, c := range runs.CheckRuns {
		if c.Name == "lint" {
			lint = c.ID
		}
	}
	before := len(w.emu.Events(0))
	if err := w.emu.UpdateCheckRun(repoName, lint, "", "failure"); err != nil {
		t.Fatal(err)
	}
	// lint's stand-in run completes too; the suite is not done yet.
	evs := w.emu.Events(int64(before))
	if len(evs) != 2 || evs[0].Name != "check_run" || evs[0].Action != "completed" || evs[1].Name != "workflow_run" {
		t.Fatalf("after one of two checks: %s.%s, %d events", evs[0].Name, evs[0].Action, len(evs))
	}
	checkShape(t, "webhooks/check_run.completed.json", evs[0].Payload)
	if err := w.emu.CompleteChecks(repoName, sha, "success"); err != nil {
		t.Fatal(err)
	}
	suite := lastEvent(t, w, "check_suite", "completed")
	checkShape(t, "webhooks/check_suite.completed.json", suite.Payload)
	p := payload(t, suite)
	if dig(p, "check_suite", "head_branch") != "feature" || dig(p, "check_suite", "head_sha") != sha ||
		dig(p, "check_suite", "conclusion") != "failure" || dig(first(p, "check_suite", "pull_requests"), "number") != float64(pr) {
		t.Fatalf("check_suite %s", suite.Payload)
	}
	n := 0
	for _, ev := range w.emu.Events(int64(before)) {
		if ev.Name == "check_suite" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d check_suite events for one suite", n)
	}

	if err := w.emu.SetStatus(repoName, sha, ghemu.Status{Context: "ext", State: "success"}); err != nil {
		t.Fatal(err)
	}
	st := lastEvent(t, w, "status", "")
	checkShape(t, "webhooks/status.json", st.Payload)
	if p := payload(t, st); p["sha"] != sha || p["state"] != "success" || dig(first(p, "branches"), "name") != "feature" {
		t.Fatalf("status %s", st.Payload)
	}

	w.emu.WaitDeliveries()
	if h := rc.last(t, "check_suite", "completed"); dig(h.payload(t), "check_suite", "conclusion") != "failure" {
		t.Fatalf("delivered %s", h.body)
	}
	rc.last(t, "status", "")
}

// A workflow's jobs are check runs in its run's suite.
func TestJobCheckRuns(t *testing.T) {
	fake := newFake()
	w := newActionsWorld(t, fake.run, ghemu.Faults{}, nil)
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/actions/workflows/sofa-step.yml/dispatches", gh,
		map[string]any{"ref": "main", "inputs": map[string]any{"run": "r", "step": "s", "attempt": "1"}}), 204)
	runID := w.emu.Dispatches(repoName)[0].RunID
	w.clock.Advance(10 * time.Second)
	w.emu.WaitJobs()
	w.clock.Advance(time.Second)

	created := lastEvent(t, w, "check_run", "created")
	completed := lastEvent(t, w, "check_run", "completed")
	suite := lastEvent(t, w, "check_suite", "completed")
	if dig(payload(t, created), "check_run", "id") != dig(payload(t, completed), "check_run", "id") ||
		dig(payload(t, completed), "check_run", "conclusion") != "success" ||
		dig(payload(t, suite), "check_suite", "id") != float64(runID+1) || dig(payload(t, suite), "check_suite", "head_branch") != "main" {
		t.Fatalf("created %s\ncompleted %s\nsuite %s", created.Payload, completed.Payload, suite.Payload)
	}
	// check events start no workflows: the only runs are the dispatch's.
	if runs := w.emu.Runs(repoName); len(runs) != 1 {
		t.Fatalf("runs %+v", runs)
	}
}
