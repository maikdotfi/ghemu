package ghemu_test

// The acceptance scenarios of part 2 (Actions and faults) of Sofa's
// docs/github.md, numbered as there. Each is checked against what real
// GitHub did, recorded in testdata/fixtures/recorded/actions.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
)

// The workflows as Sofa generates them, without the secrets and installs
// that only matter on real GitHub.
const (
	recordWF = `name: sofa-record
on:
  issues:
    types: [labeled]
  issue_comment:
    types: [created]
  workflow_run:
    workflows: ["CI"]
    types: [completed]
permissions:
  actions: write
  contents: read
jobs:
  record:
    if: ${{ (github.event_name == 'issues' && (github.event.action == 'labeled' && contains(fromJSON('["TODO"]'), github.event.label.name))) || (github.event_name == 'issue_comment' && contains(github.event.comment.body, '/sofa')) || (github.event_name == 'workflow_run' && startsWith(github.event.workflow_run.head_branch, 'sofa/')) }}
    runs-on: ubuntu-latest
    timeout-minutes: 10
    env:
      SOFA_PREFIX: sofa/test
      GITHUB_TOKEN: ${{ github.token }}
      SOFA_S3_BUCKET: ${{ secrets.SOFA_S3_BUCKET }}
    steps:
      - name: Install sofa
        run: gh release download --pattern sofa-linux-amd64
      - run: sofa record
`
	reconcileWF = `name: sofa-reconcile
on:
  workflow_dispatch:
  schedule:
    - cron: '*/15 * * * *'
concurrency:
  group: sofa-reconcile
  cancel-in-progress: false
permissions:
  actions: write
  contents: read
jobs:
  reconcile:
    runs-on: ubuntu-latest
    timeout-minutes: 15
    env:
      GITHUB_TOKEN: ${{ github.token }}
    steps:
      - run: sofa reconcile
`
	stepWF = `name: sofa-step
run-name: sofa step ${{ inputs.run }} ${{ inputs.step }}/${{ inputs.attempt }}
on:
  workflow_dispatch:
    inputs:
      run: { required: true, type: string }
      step: { required: true, type: string }
      attempt: { required: true, type: string }
permissions:
  actions: write
  contents: read
jobs:
  step:
    runs-on: ubuntu-latest
    timeout-minutes: 70
    env:
      GITHUB_TOKEN: ${{ github.token }}
      SOFA_INPUT_RUN: ${{ inputs.run }}
      SOFA_INPUT_STEP: ${{ inputs.step }}
      SOFA_INPUT_ATTEMPT: ${{ inputs.attempt }}
      CODE: ${{ inputs.step == 'fail' && '3' || '0' }}
    steps:
      - name: Install claude
        run: npm install -g @anthropic-ai/claude-code
      - run: sofa step --run "$SOFA_INPUT_RUN" --step "$SOFA_INPUT_STEP" --attempt "$SOFA_INPUT_ATTEMPT"
`
)

// fakeRunner runs no processes: each step returns at once with 0, or, when
// hold is set, waits for finish or for its job to be cancelled.
type fakeRunner struct {
	mu      sync.Mutex
	hold    bool
	jobs    []ghemu.Job
	release map[int64]chan int // by run id
	do      func(ghemu.Job) int
}

func (f *fakeRunner) run(ctx context.Context, j ghemu.Job) int {
	f.mu.Lock()
	f.jobs = append(f.jobs, j)
	var ch chan int
	if f.hold {
		ch = make(chan int, 1)
		f.release[j.RunID] = ch
	}
	do := f.do
	f.mu.Unlock()
	if ch == nil {
		if do != nil {
			return do(j)
		}
		return 0
	}
	select {
	case c := <-ch:
		return c
	case <-ctx.Done():
		return -1
	}
}

// finish lets run id's held step return code.
func (f *fakeRunner) finish(t *testing.T, id int64, code int) {
	t.Helper()
	for range 500 {
		f.mu.Lock()
		ch := f.release[id]
		f.mu.Unlock()
		if ch != nil {
			ch <- code
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("run %d has no step running", id)
}

func newActionsWorld(t *testing.T, runner ghemu.Runner, faults ghemu.Faults, files map[string]string) *world {
	t.Helper()
	return newWorld(t, func(o *ghemu.Options, ro *ghemu.RepoOptions) {
		o.Runner, o.Faults = runner, faults
		ro.Files = map[string]string{
			"README.md":                            "# sopiix\n",
			".github/workflows/sofa-record.yml":    recordWF,
			".github/workflows/sofa-reconcile.yml": reconcileWF,
			".github/workflows/sofa-step.yml":      stepWF,
		}
		for k, v := range files {
			ro.Files[k] = v
		}
		ro.RequiredChecks = []string{"CI"}
	})
}

func newFake() *fakeRunner { return &fakeRunner{release: map[int64]chan int{}} }

type apiRun struct {
	ID              int64
	Name, Path      string
	Event, Status   string
	Conclusion      *string
	DisplayTitle    string    `json:"display_title"`
	HeadBranch      string    `json:"head_branch"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	Actor           struct{ Login string }
	TriggeringActor struct{ Login string } `json:"triggering_actor"`
}

type apiJob struct {
	ID          int64
	Status      string
	Conclusion  *string
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	Steps       []struct {
		Name, Status string
		Conclusion   *string
	}
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// pat is a personal token for reading what Sofa would read.
func (w *world) pat() string { return w.emu.PersonalToken("alice", "ghp_alice") }

func (w *world) getRun(id int64) (apiRun, []byte) {
	w.t.Helper()
	r := w.call("GET", "/repos/"+repoName+"/actions/runs/"+itoa(id), w.pat(), nil)
	var ru apiRun
	w.mustJSON(r, 200, &ru)
	return ru, r.body
}

func (w *world) getJobs(id int64) ([]apiJob, []byte) {
	w.t.Helper()
	r := w.call("GET", "/repos/"+repoName+"/actions/runs/"+itoa(id)+"/jobs", w.pat(), nil)
	var js struct {
		TotalCount int `json:"total_count"`
		Jobs       []apiJob
	}
	w.mustJSON(r, 200, &js)
	if js.TotalCount != len(js.Jobs) {
		w.t.Fatalf("total_count %d, %d jobs", js.TotalCount, len(js.Jobs))
	}
	return js.Jobs, r.body
}

// dispatch dispatches a workflow as a job's GITHUB_TOKEN would and returns
// the run it made.
func (w *world) dispatch(wf string, inputs map[string]any) int64 {
	w.t.Helper()
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	body := map[string]any{"ref": "main", "return_run_details": true}
	if inputs != nil {
		body["inputs"] = inputs
	}
	var d struct {
		ID int64 `json:"workflow_run_id"`
	}
	w.mustJSON(w.call("POST", "/repos/"+repoName+"/actions/workflows/"+wf+"/dispatches", gh, body), 200, &d)
	return d.ID
}

func stepInputs(step string) map[string]any {
	return map[string]any{"run": "01J", "step": step, "attempt": "1"}
}

// recorded reads a fixture recorded from real GitHub.
func recorded(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "fixtures", "recorded", "actions", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// combine joins response bodies under the keys a recorded fixture uses.
func combine(parts map[string]any) []byte {
	m := map[string]any{}
	for k, v := range parts {
		if b, ok := v.([]byte); ok {
			v = json.RawMessage(b)
		}
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

type fixtureJob struct {
	Conclusion *string
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  time.Time  `json:"started_at"`
	Completed  *time.Time `json:"completed_at"`
	Steps      []struct {
		Name       string
		Conclusion *string
	}
}

type fixtureRun struct {
	Run struct {
		ID              int64
		Status          string
		Conclusion      *string
		Actor           string
		TriggeringActor string `json:"triggering_actor"`
	}
	Jobs struct {
		TotalCount int `json:"total_count"`
		Jobs       []fixtureJob
	}
}

func stepConclusions[S ~[]E, E any](steps S, f func(E) *string) []string {
	var out []string
	for _, s := range steps {
		out = append(out, str(f(s)))
	}
	return out
}

// 1. A dispatch returns 204, or 200 with the run's ID when
// return_run_details is set; the run is queued and then in_progress.
func TestActions01Dispatch(t *testing.T) {
	fake := newFake()
	fake.hold = true
	w := newActionsWorld(t, fake.run, ghemu.Faults{}, nil)
	gh, _ := w.emu.WorkflowToken(repoName, 1, nil)
	path := "/repos/" + repoName + "/actions/workflows/sofa-step.yml/dispatches"

	for _, name := range []string{"dispatch-no-details.json", "dispatch-run-details.json"} {
		var fx struct {
			Status  int
			Request map[string]any
		}
		recorded(t, name, &fx)
		req := map[string]any{"ref": "main", "inputs": stepInputs("x")}
		if v, ok := fx.Request["return_run_details"]; ok {
			req["return_run_details"] = v
		}
		r := w.call("POST", path, gh, req)
		w.wantStatus(r, fx.Status)
		if fx.Status == 204 {
			if len(r.body) != 0 {
				t.Fatalf("204 with a body: %s", r.body)
			}
			continue
		}
		checkShape(t, "recorded/actions/"+name, combine(map[string]any{"status": r.status, "request": req, "body": r.body}))
		var d struct {
			ID     int64  `json:"workflow_run_id"`
			RunURL string `json:"run_url"`
		}
		w.mustJSON(r, 200, &d)
		if d.RunURL != w.emu.APIURL()+"/repos/"+repoName+"/actions/runs/"+itoa(d.ID) {
			t.Fatalf("run_url %s", d.RunURL)
		}
	}

	// From dispatch to a running job, as timeline-plain.json saw it.
	var tl struct {
		Dispatched time.Time
		Observed   []struct {
			JobStartedAt time.Time `json:"job_started_at"`
		}
	}
	recorded(t, "timeline-plain.json", &tl)
	githubDelay := tl.Observed[0].JobStartedAt.Sub(tl.Dispatched)

	at := w.clock.Now()
	id := w.dispatch("sofa-step.yml", stepInputs("implement"))
	if ru, _ := w.getRun(id); ru.Status != "queued" || ru.DisplayTitle != "sofa step 01J implement/1" {
		t.Fatalf("just dispatched: %+v", ru)
	}
	w.clock.Advance(2 * time.Second)
	if ru, _ := w.getRun(id); ru.Status != "queued" {
		t.Fatalf("after 2s: %s", ru.Status)
	}
	w.clock.Advance(8 * time.Second)
	ru, runBody := w.getRun(id)
	jobs, jobsBody := w.getJobs(id)
	if ru.Status != "in_progress" || len(jobs) != 1 || jobs[0].Status != "in_progress" {
		t.Fatalf("after 10s: run %s, jobs %+v", ru.Status, jobs)
	}
	if d := jobs[0].StartedAt.Sub(at); d < githubDelay-1500*time.Millisecond || d > githubDelay+1500*time.Millisecond {
		t.Fatalf("job started %s after the dispatch; GitHub took %s", d, githubDelay)
	}
	checkShape(t, "recorded/actions/run-in-progress.json", combine(map[string]any{"run": runBody, "jobs": jobsBody}))
	checkShape(t, "rest/workflow-run.json", runBody)
	checkShape(t, "rest/jobs.json", jobsBody)

	for _, d := range w.emu.Dispatches(repoName) {
		fake.finish(t, d.RunID, 0)
	}
	w.emu.WaitJobs()
	ru, runBody = w.getRun(id)
	jobs, jobsBody = w.getJobs(id)
	var fx fixtureRun
	recorded(t, "run-completed-success.json", &fx)
	if ru.Status != fx.Run.Status || str(ru.Conclusion) != str(fx.Run.Conclusion) ||
		!reflect.DeepEqual(stepConclusions(jobs[0].Steps, func(s struct {
			Name, Status string
			Conclusion   *string
		}) *string {
			return s.Conclusion
		}), []string{"success", "success", "success", "success"}) {
		t.Fatalf("completed: run %s/%s, steps %+v", ru.Status, str(ru.Conclusion), jobs[0].Steps)
	}
	checkShape(t, "recorded/actions/run-completed-success.json", combine(map[string]any{"run": runBody, "jobs": jobsBody}))
	if len(fake.jobs) != 3 || fake.jobs[2].Step != `Run sofa step --run "$SOFA_INPUT_RUN" --step "$SOFA_INPUT_STEP" --attempt "$SOFA_INPUT_ATTEMPT"` {
		t.Fatalf("runner got %+v", fake.jobs)
	}
}

// 2. A dispatch made from a job with its GITHUB_TOKEN starts the workflow.
func TestActions02DispatchFromGitHubToken(t *testing.T) {
	fake := newFake()
	var w *world
	fake.do = func(j ghemu.Job) int {
		if !strings.HasSuffix(j.Workflow, "sofa-step.yml") {
			return 0
		}
		// The step dispatches the reconciler with its own GITHUB_TOKEN.
		tok := envOf(j.Env, "GITHUB_TOKEN")
		r := w.call("POST", "/repos/"+repoName+"/actions/workflows/sofa-reconcile.yml/dispatches", tok, map[string]any{"ref": "main"})
		if r.status != 204 {
			return 1
		}
		return 0
	}
	w = newActionsWorld(t, fake.run, ghemu.Faults{}, nil)
	step := w.dispatch("sofa-step.yml", stepInputs("implement"))
	w.clock.Advance(10 * time.Second)
	w.emu.WaitJobs()
	w.clock.Advance(10 * time.Second)
	w.emu.WaitJobs()

	if ru, _ := w.getRun(step); str(ru.Conclusion) != "success" {
		t.Fatalf("step run %+v", ru)
	}
	var reconcile int64
	for _, r := range w.emu.Runs(repoName) {
		if r.Workflow == ".github/workflows/sofa-reconcile.yml" {
			reconcile = r.ID
		}
	}
	if reconcile == 0 {
		t.Fatal("the reconciler didn't run")
	}
	var fx fixtureRun
	recorded(t, "run-from-github-token.json", &fx)
	ru, _ := w.getRun(reconcile)
	if ru.Event != "workflow_dispatch" || ru.Actor.Login != fx.Run.Actor || ru.TriggeringActor.Login != fx.Run.TriggeringActor ||
		ru.Status != fx.Run.Status || str(ru.Conclusion) != str(fx.Run.Conclusion) {
		t.Fatalf("reconciler run %+v, GitHub's %+v", ru, fx.Run)
	}
}

func envOf(env []string, key string) string {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == key {
			return v
		}
	}
	return ""
}

// 3. In a group with cancel-in-progress: false, with one run in progress,
// dispatching three more leaves the first running, cancels the first two
// pending ones with no jobs, and starts the third once the first completes.
// 4. A pending run in a concurrency group has no jobs and status: pending.
func TestActions03And04ConcurrencyGroup(t *testing.T) {
	var tl struct {
		Dispatched []struct {
			T   time.Time
			Run int64
		}
		Observed []struct {
			Run                   int64
			Status                string
			Conclusion, JobStatus *string
			CreatedAt             time.Time  `json:"created_at"`
			JobStartedAt          *time.Time `json:"job_started_at"`
			JobCompletedAt        *time.Time `json:"job_completed_at"`
		}
	}
	recorded(t, "timeline-concurrency.json", &tl)

	fake := newFake()
	fake.hold = true
	w := newActionsWorld(t, fake.run, ghemu.Faults{}, nil)
	c1 := w.dispatch("sofa-reconcile.yml", nil)
	w.clock.Advance(10 * time.Second)
	var pending []int64
	for range 3 {
		pending = append(pending, w.dispatch("sofa-reconcile.yml", nil))
		w.clock.Advance(5500 * time.Millisecond)
	}
	if ru, _ := w.getRun(c1); ru.Status != "in_progress" {
		t.Fatalf("first run %s", ru.Status)
	}
	var superseded, waiting fixtureRun
	recorded(t, "run-cancelled-superseded.json", &superseded)
	recorded(t, "run-pending-concurrency.json", &waiting)
	for i, id := range pending[:2] {
		ru, body := w.getRun(id)
		jobs, jobsBody := w.getJobs(id)
		if ru.Status != superseded.Run.Status || str(ru.Conclusion) != str(superseded.Run.Conclusion) || len(jobs) != superseded.Jobs.TotalCount {
			t.Fatalf("pending run %d: %s/%s, %d jobs", i+1, ru.Status, str(ru.Conclusion), len(jobs))
		}
		// Cancelled as the next one was created.
		next, _ := w.getRun(pending[i+1])
		if d := ru.UpdatedAt.Sub(next.CreatedAt); d < 0 || d > 2*time.Second {
			t.Fatalf("cancelled %s after the next run was created", d)
		}
		checkShape(t, "recorded/actions/run-cancelled-superseded.json", combine(map[string]any{"run": body, "jobs": jobsBody}))
	}
	last := pending[2]
	ru, body := w.getRun(last)
	jobs, jobsBody := w.getJobs(last)
	if ru.Status != waiting.Run.Status || ru.Conclusion != nil || len(jobs) != waiting.Jobs.TotalCount {
		t.Fatalf("newest run: %s, %d jobs", ru.Status, len(jobs))
	}
	checkShape(t, "recorded/actions/run-pending-concurrency.json", combine(map[string]any{"run": body, "jobs": jobsBody}))

	// The first completes; the newest starts. GitHub created its job about
	// 1 s later and started it 2 s after that.
	fake.finish(t, c1, 0)
	w.emu.WaitJobs()
	first, _ := w.getJobs(c1)
	w.clock.Advance(10 * time.Second)
	ru, _ = w.getRun(last)
	jobs, _ = w.getJobs(last)
	if ru.Status != "in_progress" || len(jobs) != 1 || jobs[0].Status != "in_progress" {
		t.Fatalf("newest run after the first completed: %s, jobs %+v", ru.Status, jobs)
	}
	var ghWait time.Duration
	for _, o := range tl.Observed {
		if o.Run == tl.Dispatched[3].Run && o.JobStartedAt != nil {
			for _, p := range tl.Observed {
				if p.Run == tl.Dispatched[0].Run && p.JobCompletedAt != nil {
					ghWait = o.JobStartedAt.Sub(*p.JobCompletedAt)
				}
			}
		}
	}
	if d := jobs[0].StartedAt.Sub(*first[0].CompletedAt); d <= 0 || d > ghWait+2*time.Second {
		t.Fatalf("newest job started %s after the first's completed; GitHub took %s", d, ghWait)
	}
	fake.finish(t, last, 0)
	w.emu.WaitJobs()
	if ru, _ := w.getRun(last); str(ru.Conclusion) != "success" {
		t.Fatalf("newest run %+v", ru)
	}
}

// 5. Cancelling a queued run and a running run both return 202 and end the
// run and its job cancelled.
func TestActions05Cancel(t *testing.T) {
	fake := newFake()
	fake.hold = true
	w := newActionsWorld(t, fake.run, ghemu.Faults{}, nil)
	cancel := func(id int64) {
		t.Helper()
		w.wantStatus(w.call("POST", "/repos/"+repoName+"/actions/runs/"+itoa(id)+"/cancel", w.pat(), nil), 202)
	}

	var queuedFx, runningFx fixtureRun
	recorded(t, "run-cancelled-queued.json", &queuedFx)
	recorded(t, "run-cancelled-running.json", &runningFx)

	// Queued, with its job created and not started.
	queued := w.dispatch("sofa-step.yml", stepInputs("q"))
	w.clock.Advance(4 * time.Second)
	before, beforeBody := w.getRun(queued)
	if jobs, _ := w.getJobs(queued); before.Status != "queued" || len(jobs) != 1 || jobs[0].Status != "queued" {
		t.Fatalf("before cancel: %s, %+v", before.Status, jobs)
	}
	cancel(queued)
	w.clock.Advance(5 * time.Second)
	ru, body := w.getRun(queued)
	jobs, jobsBody := w.getJobs(queued)
	if ru.Status != queuedFx.Run.Status || str(ru.Conclusion) != str(queuedFx.Run.Conclusion) ||
		len(jobs) != 1 || str(jobs[0].Conclusion) != str(queuedFx.Jobs.Jobs[0].Conclusion) || len(jobs[0].Steps) != len(queuedFx.Jobs.Jobs[0].Steps) {
		t.Fatalf("cancelled queued run: %s/%s, jobs %+v", ru.Status, str(ru.Conclusion), jobs)
	}
	checkShape(t, "recorded/actions/run-cancelled-queued.json", combine(map[string]any{
		"run_before_cancel": beforeBody, "cancel_status": 202, "run": body, "jobs": jobsBody,
	}))

	// Running.
	running := w.dispatch("sofa-step.yml", stepInputs("r"))
	w.clock.Advance(10 * time.Second)
	before, beforeBody = w.getRun(running)
	if before.Status != "in_progress" {
		t.Fatalf("before cancel: %s", before.Status)
	}
	cancel(running)
	w.emu.WaitJobs() // the step's process is gone
	ru, body = w.getRun(running)
	jobs, jobsBody = w.getJobs(running)
	want := stepConclusions(runningFx.Jobs.Jobs[0].Steps, func(s struct {
		Name       string
		Conclusion *string
	}) *string {
		return s.Conclusion
	})
	// ghemu reports the step that only installs things, which the recording's job lacks.
	got := stepConclusions(jobs[0].Steps, func(s struct {
		Name, Status string
		Conclusion   *string
	}) *string {
		return s.Conclusion
	})
	got = append(got[:1], got[2:]...)
	if ru.Status != runningFx.Run.Status || str(ru.Conclusion) != str(runningFx.Run.Conclusion) ||
		str(jobs[0].Conclusion) != "cancelled" || !reflect.DeepEqual(got, want) {
		t.Fatalf("cancelled running run: %s/%s, job %s, steps %v (GitHub's %v)", ru.Status, str(ru.Conclusion), str(jobs[0].Conclusion), got, want)
	}
	checkShape(t, "recorded/actions/run-cancelled-running.json", combine(map[string]any{
		"run_before_cancel": beforeBody, "cancel_status": 202, "run": body, "jobs": jobsBody,
	}))
	w.wantStatus(w.call("POST", "/repos/"+repoName+"/actions/runs/"+itoa(running)+"/cancel", w.pat(), nil), 409)
}

// fakeSofa writes a sofa binary (a shell script) that runs body.
func fakeSofa(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sofa")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func alive(pid string) bool {
	b, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(b), ") ")
	return !strings.HasPrefix(rest, "Z")
}

func waitFile(t *testing.T, p string) string {
	t.Helper()
	for range 1000 {
		if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", p)
	return ""
}

// 6. A job that runs past timeout-minutes ends cancelled, the step it was in
// cancelled, and the process it started is killed without running anything
// after it.
func TestActions06Timeout(t *testing.T) {
	mark := t.TempDir()
	sofa := fakeSofa(t, `echo $$ > "$MARK/pid"
sleep 150 &
echo $! > "$MARK/sleep"
wait
echo late > "$MARK/late"
`)
	runner, err := ghemu.ExecRunner(sofa, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := newActionsWorld(t, runner, ghemu.Faults{}, map[string]string{".github/workflows/probe-timeout.yml": `name: probe-timeout
on: workflow_dispatch
jobs:
  probe:
    timeout-minutes: 1
    env:
      MARK: ` + mark + `
    steps:
      - run: |
          sofa record
          echo after > "$MARK/after"
      - run: sofa reconcile > "$MARK/second"
`})
	id := w.dispatch("probe-timeout.yml", nil)
	w.clock.Advance(10 * time.Second)
	pid, sleepPID := waitFile(t, filepath.Join(mark, "pid")), waitFile(t, filepath.Join(mark, "sleep"))
	w.clock.Advance(30 * time.Second)
	if ru, _ := w.getRun(id); ru.Status != "in_progress" {
		t.Fatalf("before the timeout: %s", ru.Status)
	}
	w.clock.Advance(31 * time.Second)
	w.emu.WaitJobs()

	var fx fixtureRun
	recorded(t, "run-cancelled-timeout.json", &fx)
	ru, body := w.getRun(id)
	jobs, jobsBody := w.getJobs(id)
	got := stepConclusions(jobs[0].Steps, func(s struct {
		Name, Status string
		Conclusion   *string
	}) *string {
		return s.Conclusion
	})
	if ru.Status != fx.Run.Status || str(ru.Conclusion) != str(fx.Run.Conclusion) || str(jobs[0].Conclusion) != str(fx.Jobs.Jobs[0].Conclusion) ||
		!reflect.DeepEqual(got, []string{"success", "cancelled", "success"}) {
		t.Fatalf("timed out: %s/%s, job %s, steps %v", ru.Status, str(ru.Conclusion), str(jobs[0].Conclusion), got)
	}
	if d := jobs[0].CompletedAt.Sub(jobs[0].StartedAt); d < time.Minute || d > 75*time.Second {
		t.Fatalf("job ran %s with timeout-minutes: 1", d)
	}
	checkShape(t, "recorded/actions/run-cancelled-timeout.json", combine(map[string]any{"run": body, "jobs": jobsBody}))
	if alive(pid) || alive(sleepPID) {
		t.Fatal("the step's processes are still running")
	}
	time.Sleep(200 * time.Millisecond)
	for _, f := range []string{"late", "after", "second"} {
		if _, err := os.Stat(filepath.Join(mark, f)); err == nil {
			t.Fatalf("%s ran after the timeout", f)
		}
	}
}

// 7. An unknown or deleted run returns 404.
func TestActions07RunGone(t *testing.T) {
	w := newActionsWorld(t, newFake().run, ghemu.Faults{}, nil)
	var fx struct {
		Status int
		Body   map[string]any
	}
	recorded(t, "run-unknown.json", &fx)
	check := func(id int64) {
		t.Helper()
		r := w.call("GET", "/repos/"+repoName+"/actions/runs/"+itoa(id), w.pat(), nil)
		var got map[string]any
		w.mustJSON(r, fx.Status, &got)
		if !reflect.DeepEqual(got, fx.Body) {
			t.Fatalf("body %v, GitHub's %v", got, fx.Body)
		}
	}
	check(999999)
	id := w.dispatch("sofa-reconcile.yml", nil)
	w.clock.Advance(10 * time.Second)
	w.emu.WaitJobs()
	w.wantStatus(w.call("DELETE", "/repos/"+repoName+"/actions/runs/"+itoa(id), w.pat(), nil), 204)
	check(id)
}

// 8. A job runs sofa record|reconcile|step as a process with
// GITHUB_EVENT_PATH, GITHUB_RUN_ID, GITHUB_REPOSITORY, GITHUB_TOKEN and the
// job's env: set, and its exit code is the job's conclusion.
func TestActions08JobProcess(t *testing.T) {
	mark := t.TempDir()
	sofa := fakeSofa(t, `out="`+mark+`/$GITHUB_RUN_ID"
mkdir -p "$out"
echo "$@" > "$out/args"
env > "$out/env"
cp "$GITHUB_EVENT_PATH" "$out/event.json"
if command -v curl >/dev/null; then
  curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $GITHUB_TOKEN" "$GITHUB_API_URL/repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID" > "$out/api"
fi
exit "${CODE:-0}"
`)
	runner, err := ghemu.ExecRunner(sofa, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := newActionsWorld(t, runner, ghemu.Faults{}, nil)
	settle := func() {
		for range 3 {
			w.clock.Advance(10 * time.Second)
			w.emu.WaitJobs()
		}
	}
	type ran struct {
		args, api string
		env       map[string]string
		event     []byte
	}
	read := func(id int64) (ran, bool) {
		dir := filepath.Join(mark, itoa(id))
		if _, err := os.Stat(dir); err != nil {
			return ran{}, false
		}
		var r ran
		b, _ := os.ReadFile(filepath.Join(dir, "args"))
		r.args = strings.TrimSpace(string(b))
		b, _ = os.ReadFile(filepath.Join(dir, "api"))
		r.api = string(b)
		r.event, _ = os.ReadFile(filepath.Join(dir, "event.json"))
		r.env = map[string]string{}
		b, _ = os.ReadFile(filepath.Join(dir, "env"))
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(l, "="); ok {
				r.env[k] = v
			}
		}
		return r, true
	}
	runOf := func(wf, event string) ghemu.Run {
		t.Helper()
		var found ghemu.Run
		for _, r := range w.emu.Runs(repoName) {
			if strings.HasSuffix(r.Workflow, wf) && r.Event == event {
				found = r
			}
		}
		if found.ID == 0 {
			t.Fatalf("no %s run for %s", wf, event)
		}
		return found
	}

	// sofa step, from a dispatch: inputs reach the job's env, the exit code
	// is the conclusion.
	ok := w.dispatch("sofa-step.yml", stepInputs("implement"))
	failed := w.dispatch("sofa-step.yml", stepInputs("fail"))
	settle()
	r, ran1 := read(ok)
	if !ran1 || r.args != "step --run 01J --step implement --attempt 1" || r.env["GITHUB_RUN_ID"] != itoa(ok) ||
		r.env["GITHUB_REPOSITORY"] != repoName || !strings.HasPrefix(r.env["GITHUB_TOKEN"], "ghs_") ||
		r.env["SOFA_INPUT_STEP"] != "implement" || r.env["GITHUB_EVENT_NAME"] != "workflow_dispatch" {
		t.Fatalf("sofa step ran with args %q env %v", r.args, r.env)
	}
	if r.api != "" && r.api != "200" {
		t.Fatalf("the job's GITHUB_TOKEN got %s reading its run", r.api)
	}
	var ev map[string]any
	if err := json.Unmarshal(r.event, &ev); err != nil || dig(ev, "inputs", "step") != "implement" {
		t.Fatalf("GITHUB_EVENT_PATH held %s", r.event)
	}
	if ru, _ := w.getRun(ok); str(ru.Conclusion) != "success" {
		t.Fatalf("exit 0: %+v", ru)
	}
	if ru, _ := w.getRun(failed); str(ru.Conclusion) != "failure" {
		t.Fatalf("exit 3: %+v", ru)
	}

	// sofa record, from a label: on: and the job's if: decide.
	n, _ := w.alice.OpenIssue(repoName, "Fix it", "body")
	w.alice.AddLabels(repoName, n, "TODO")
	labeled := lastEvent(t, w, "issues", "labeled")
	settle()
	rec := runOf("sofa-record.yml", "issues")
	r, ran1 = read(rec.ID)
	if !ran1 || r.args != "record" || r.env["SOFA_PREFIX"] != "sofa/test" || string(r.event) != string(labeled.Payload) ||
		r.env["GITHUB_EVENT_NAME"] != "issues" || rec.Conclusion != "success" {
		t.Fatalf("sofa record for issues.labeled: %+v, args %q, event %.80s", rec, r.args, r.event)
	}
	w.alice.AddLabels(repoName, n, "other")
	settle()
	if other := runOf("sofa-record.yml", "issues"); other.ID == rec.ID || other.Conclusion != "skipped" {
		t.Fatalf("label other: %+v", other)
	} else if _, ran := read(other.ID); ran {
		t.Fatal("sofa record ran for label other")
	}
	w.alice.Comment(repoName, n, "just a comment")
	w.alice.Comment(repoName, n, "/sofa retry")
	settle()
	comments := 0
	for _, x := range w.emu.Runs(repoName) {
		if x.Event == "issue_comment" {
			if _, ran := read(x.ID); ran {
				comments++
			}
		}
	}
	if comments != 1 {
		t.Fatalf("sofa record ran for %d comments, want the /sofa one", comments)
	}

	// sofa record, from CI completing on a sofa/* branch: workflow_run.
	_, sha := w.openPR("sofa/01J", map[string]string{"a.txt": "a\n"})
	if err := w.emu.CompleteChecks(repoName, sha, "success"); err != nil {
		t.Fatal(err)
	}
	wr := lastEvent(t, w, "workflow_run", "completed")
	checkShape(t, "webhooks/workflow_run.completed.json", wr.Payload)
	if p := payload(t, wr); dig(p, "workflow_run", "head_branch") != "sofa/01J" || dig(p, "workflow_run", "name") != "CI" {
		t.Fatalf("workflow_run %s", wr.Payload)
	}
	settle()
	if r, ran := read(runOf("sofa-record.yml", "workflow_run").ID); !ran || r.args != "record" {
		t.Fatal("sofa record didn't run for CI on sofa/01J")
	}
	_, sha = w.openPR("feature", map[string]string{"b.txt": "b\n"})
	w.emu.CompleteChecks(repoName, sha, "success")
	settle()
	if x := runOf("sofa-record.yml", "workflow_run"); x.Conclusion != "skipped" {
		t.Fatalf("CI on feature: %+v", x)
	}

	// sofa reconcile, from cron.
	w.clock.Advance(20 * time.Minute)
	w.emu.WaitJobs()
	settle()
	if r, ran := read(runOf("sofa-reconcile.yml", "schedule").ID); !ran || r.args != "reconcile" || r.env["GITHUB_EVENT_NAME"] != "schedule" {
		t.Fatal("sofa reconcile didn't run from cron")
	}
}

// 9. With the virtual clock, the default dispatch-to-running delay is a few
// seconds (scenario 1), and a seed can stretch it, deliver an event twice, or
// make run status lag behind the run.
func TestActions09Faults(t *testing.T) {
	t.Run("delayed dispatch", func(t *testing.T) {
		w := newActionsWorld(t, newFake().run, ghemu.Faults{DelayDispatch: 1}, nil)
		id := w.dispatch("sofa-reconcile.yml", nil)
		w.clock.Advance(10 * time.Second)
		if ru, _ := w.getRun(id); ru.Status != "queued" {
			t.Fatalf("after 10s: %s", ru.Status)
		}
		w.clock.Advance(6 * time.Minute)
		w.emu.WaitJobs()
		if ru, _ := w.getRun(id); str(ru.Conclusion) != "success" {
			t.Fatalf("after 6 min: %+v", ru)
		}
		if f := w.emu.FaultLog(); len(f) != 1 || f[0].Kind != "delayed_dispatch" || f[0].RunID != id {
			t.Fatalf("faults %+v", f)
		}
	})
	t.Run("maximum below the floor caps the delay", func(t *testing.T) {
		w := newActionsWorld(t, newFake().run, ghemu.Faults{
			DelayDispatch: 1, DispatchDelayMax: 3 * time.Second,
			LateEvent: 1, LateEventMax: 3 * time.Second,
		}, nil)
		id := w.dispatch("sofa-reconcile.yml", nil)
		n, _ := w.alice.OpenIssue(repoName, "Fix it", "body")
		w.alice.AddLabels(repoName, n, "TODO")
		w.clock.Advance(4 * time.Second)
		started := false
		for _, r := range w.emu.Runs(repoName) {
			started = started || r.Event == "issues"
		}
		if !started {
			t.Fatal("issues run not started 4s after a late event capped at 3s")
		}
		w.clock.Advance(6 * time.Second)
		if ru, _ := w.getRun(id); ru.Status == "queued" {
			t.Fatal("run still queued 10s after a dispatch delay capped at 3s")
		}
		w.emu.WaitJobs()
	})
	t.Run("speed divides the queue and job start waits", func(t *testing.T) {
		for _, speed := range []float64{0, 10} {
			w := newWorld(t, func(o *ghemu.Options, ro *ghemu.RepoOptions) {
				o.Runner, o.Speed = newFake().run, speed
				ro.Files[".github/workflows/sofa-reconcile.yml"] = reconcileWF
			})
			id := w.dispatch("sofa-reconcile.yml", nil)
			w.clock.Advance(700 * time.Millisecond) // 10x: at most 0.35 s queued + 0.35 s to start
			w.emu.WaitJobs()
			ru, _ := w.getRun(id)
			if done := str(ru.Conclusion) == "success"; done != (speed == 10) {
				t.Fatalf("speed %v, after 0.7s: %s %s", speed, ru.Status, str(ru.Conclusion))
			}
		}
	})
	t.Run("event twice", func(t *testing.T) {
		w := newActionsWorld(t, newFake().run, ghemu.Faults{DuplicateEvent: 1}, nil)
		n, _ := w.alice.OpenIssue(repoName, "Fix it", "body")
		w.alice.AddLabels(repoName, n, "TODO")
		w.clock.Advance(time.Minute)
		w.emu.WaitJobs()
		w.clock.Advance(time.Minute)
		var ids []int64
		for _, r := range w.emu.Runs(repoName) {
			if r.Event == "issues" && r.Conclusion == "success" {
				ids = append(ids, r.ID)
			}
		}
		if len(ids) != 2 || ids[0] == ids[1] {
			t.Fatalf("issues.labeled started %v", ids)
		}
	})
	t.Run("status lags", func(t *testing.T) {
		w := newActionsWorld(t, newFake().run, ghemu.Faults{StatusLag: 1}, nil)
		id := w.dispatch("sofa-reconcile.yml", nil)
		w.clock.Advance(10 * time.Second)
		w.emu.WaitJobs()
		if rs := w.emu.Runs(repoName); rs[len(rs)-1].Conclusion != "success" {
			t.Fatalf("run %+v", rs[len(rs)-1])
		}
		if ru, _ := w.getRun(id); ru.Status == "completed" {
			t.Fatal("status doesn't lag")
		}
		w.clock.Advance(time.Minute)
		if ru, _ := w.getRun(id); str(ru.Conclusion) != "success" {
			t.Fatalf("a minute later: %+v", ru)
		}
	})
	t.Run("same seed same failure", func(t *testing.T) {
		trace := func(seed uint64) string {
			all := ghemu.Faults{DuplicateEvent: .3, LateEvent: .3, DelayDispatch: .3, CancelPending: .2, StatusLag: .3, SkipCron: .3}
			w := newWorld(t, func(o *ghemu.Options, ro *ghemu.RepoOptions) {
				o.Runner, o.Faults, o.Seed = newFake().run, all, seed
				ro.Files = map[string]string{".github/workflows/sofa-record.yml": recordWF, ".github/workflows/sofa-reconcile.yml": reconcileWF}
			})
			var b strings.Builder
			for i := range 6 {
				n, _ := w.alice.OpenIssue(repoName, "Issue "+strconv.Itoa(i), "")
				w.alice.AddLabels(repoName, n, "TODO")
				w.dispatch("sofa-reconcile.yml", nil)
				w.clock.Advance(20 * time.Second)
				w.emu.WaitJobs()
				st, _ := w.getRun(w.emu.Runs(repoName)[0].ID)
				b.WriteString(st.Status + " ")
			}
			w.clock.Advance(time.Hour)
			w.emu.WaitJobs()
			w.clock.Advance(time.Hour)
			for _, r := range w.emu.Runs(repoName) {
				b.WriteString(r.Event + "/" + r.Status + "/" + r.Conclusion + " ")
			}
			for _, f := range w.emu.FaultLog() {
				b.WriteString(f.Kind + ":" + f.Detail + "@" + f.At.Format(time.RFC3339Nano) + " ")
			}
			return b.String()
		}
		a, b, c := trace(7), trace(7), trace(8)
		if a != b {
			t.Fatalf("seed 7 replayed differently:\n%s\n%s", a, b)
		}
		if a == c {
			t.Fatal("seeds 7 and 8 failed the same way")
		}
		if !strings.Contains(a, "duplicate_event") || !strings.Contains(a, "skipped_cron") {
			t.Fatalf("seed 7 injected too little: %s", a)
		}
	})
}

// The faults part 2 lists beyond scenario 9: 5xx and 429, tokens that expire
// mid-step, a push racing a merge, and cron that fires late or not at all.
func TestFaults(t *testing.T) {
	t.Run("5xx and 429", func(t *testing.T) {
		w := newWorld(t)
		w.emu.SetFaults(ghemu.Faults{ServerError: 1})
		r := w.call("GET", "/repos/"+repoName, w.token, nil)
		if r.status < 500 || r.status > 503 {
			t.Fatalf("status %d", r.status)
		}
		w.emu.SetFaults(ghemu.Faults{RateLimit: 1})
		r = w.call("GET", "/repos/"+repoName, w.token, nil)
		if r.status != 429 || r.header.Get("Retry-After") != "60" {
			t.Fatalf("status %d, Retry-After %q", r.status, r.header.Get("Retry-After"))
		}
		for speed, want := range map[float64]string{7: "9", 1000: "1"} { // rounded up, at least 1
			fast := newWorld(t, func(o *ghemu.Options, _ *ghemu.RepoOptions) { o.Speed = speed })
			fast.emu.SetFaults(ghemu.Faults{RateLimit: 1})
			if got := fast.call("GET", "/repos/"+repoName, fast.token, nil).header.Get("Retry-After"); got != want {
				t.Fatalf("speed %v: Retry-After %q, want %q", speed, got, want)
			}
		}
		w.emu.SetFaults(ghemu.Faults{})
		w.wantStatus(w.call("GET", "/repos/"+repoName, w.token, nil), 200)
		if f := w.emu.FaultLog(); len(f) != 2 || f[0].Kind != "server_error" || f[1].Kind != "rate_limit" {
			t.Fatalf("faults %+v", f)
		}
	})
	t.Run("token expires mid-step", func(t *testing.T) {
		w := newWorld(t)
		w.emu.SetFaults(ghemu.Faults{ExpireToken: 1})
		tok := w.installationToken() // its expires_at still says an hour
		w.wantStatus(w.call("GET", "/repos/"+repoName, tok, nil), 200)
		w.clock.Advance(10 * time.Minute)
		w.wantStatus(w.call("GET", "/repos/"+repoName, tok, nil), 401)
		if _, err := git(t, t.TempDir(), "clone", "-q", w.emu.AuthCloneURL(repoName, tok), "c"); err == nil {
			t.Fatal("git accepted the expired token")
		}
	})
	t.Run("push races a merge", func(t *testing.T) {
		w := newWorld(t, func(_ *ghemu.Options, ro *ghemu.RepoOptions) { ro.RequiredChecks = []string{"CI"} })
		pr, sha := w.openPR("sofa/race", map[string]string{"a.txt": "a\n"})
		w.emu.CompleteChecks(repoName, sha, "success")
		w.emu.SetFaults(ghemu.Faults{PushRace: 1})
		w.wantStatus(w.call("PUT", "/repos/"+repoName+"/pulls/"+itoa(int64(pr))+"/merge", w.token, map[string]any{"sha": sha}), 409)
		var p struct{ Head struct{ SHA string } }
		w.mustJSON(w.call("GET", "/repos/"+repoName+"/pulls/"+itoa(int64(pr)), w.token, nil), 200, &p)
		if p.Head.SHA == sha {
			t.Fatal("no push raced the merge")
		}
		if st, _ := w.emu.Checks(repoName, p.Head.SHA); st != ghemu.ChecksPending {
			t.Fatalf("the new head's checks are %s", st)
		}
	})
	t.Run("cron fires late", func(t *testing.T) {
		w := newActionsWorld(t, newFake().run, ghemu.Faults{}, nil) // t0 is 03:04:05, */15
		w.clock.Advance(70 * time.Minute)
		var slots []time.Time
		for _, r := range w.emu.Runs(repoName) {
			if r.Event == "schedule" {
				ru, _ := w.getRun(r.ID)
				slots = append(slots, ru.CreatedAt)
			}
		}
		if len(slots) != 4 {
			t.Fatalf("%d cron runs in 70 min of */15", len(slots))
		}
		for i, at := range slots {
			slot := time.Date(2026, 1, 2, 3, 15, 0, 0, time.UTC).Add(time.Duration(i) * 15 * time.Minute)
			if d := at.Sub(slot); d < time.Minute || d > 10*time.Minute {
				t.Fatalf("slot %s fired %s late", slot, d)
			}
		}
		w2 := newActionsWorld(t, newFake().run, ghemu.Faults{SkipCron: 1}, nil)
		w2.clock.Advance(70 * time.Minute)
		for _, r := range w2.emu.Runs(repoName) {
			if r.Event == "schedule" {
				t.Fatal("a skipped slot ran")
			}
		}
		if f := w2.emu.FaultLog(); len(f) != 4 || f[0].Kind != "skipped_cron" {
			t.Fatalf("faults %+v", f)
		}
	})
}
