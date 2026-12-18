package ghemu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Actions. With Options.Runner set, ghemu runs workflows as GitHub does for
// Sofa: events and dispatches start the workflows whose on: and job if:
// match, runs wait in their concurrency group, jobs are queued and started
// after a few seconds, each `sofa ...` step is handed to the Runner, jobs
// time out, cron fires (late), and runs can be cancelled or deleted.
// Without a Runner, a dispatch only makes a queued run, and tests move runs
// along with SetRunStatus.

type run struct {
	id           int64
	workflowID   int64
	name         string
	path         string
	event        string
	status       string
	conclusion   string
	headBranch   string
	headSHA      string
	runNumber    int
	attempt      int
	actor        *user
	displayTitle string
	createdAt    time.Time
	updatedAt    time.Time
	startedAt    time.Time

	def              *workflowDef // nil for runs made by CreateRun
	payload          []byte       // what GITHUB_EVENT_PATH holds
	group            string       // concurrency group, evaluated
	cancelInProgress bool
	jobs             []*job
	history          []runState    // every status the run had, for status lag
	lag              time.Duration // how far behind GET /actions/runs/{id} is
	deleted          bool
}

type runState struct {
	at                 time.Time
	status, conclusion string
}

type job struct {
	id                                int64
	def                               *jobDef
	name, status, conclusion          string
	createdAt, startedAt, completedAt time.Time
	steps                             []*jobStep
	tok                               *token
	env                               map[string]string
	dir                               string
	ctx                               context.Context
	cancel                            context.CancelFunc
	cancelled, failed                 bool
	check                             *checkRun // the job's check run
}

type jobStep struct {
	name, status, conclusion string
	startedAt, completedAt   time.Time
	log                      []byte // what the Runner wrote, served as the step's log
}

// stepResult is a Runner's answer for one step, waiting to be applied.
type stepResult struct {
	r    *repo
	ru   *run
	j    *job
	st   *jobStep
	i    int
	code int
	log  []byte
}

// Dispatch is a recorded workflow_dispatch request.
type Dispatch struct {
	// Workflow is the workflow file's name, such as "sofa-step.yml".
	Workflow string
	// Ref is the ref as sent, such as "main".
	Ref    string
	Inputs map[string]any
	// RunID is the run the dispatch made.
	RunID int64
	// Actor is who dispatched: a login such as "github-actions[bot]".
	Actor string
	// ByGitHubToken is true when a workflow's GITHUB_TOKEN dispatched.
	ByGitHubToken bool
	At            time.Time
}

// Run is a workflow run.
type Run struct {
	ID           int64
	Workflow     string // the workflow file's path, .github/workflows/x.yml
	Name         string // the workflow's name
	DisplayTitle string // run-name, or the workflow's name
	Event        string
	Status       string
	Conclusion   string
	HeadBranch   string
	HeadSHA      string
	Actor        string
	// Group is the run's concurrency group, if any.
	Group string
}

var (
	runStatuses    = map[string]bool{"queued": true, "in_progress": true, "completed": true, "waiting": true, "requested": true, "pending": true}
	runConclusions = map[string]bool{"action_required": true, "cancelled": true, "failure": true, "neutral": true, "success": true, "skipped": true, "stale": true, "timed_out": true, "startup_failure": true}
)

func (e *Emulator) workflowID(r *repo, p string) int64 {
	k := strings.ToLower(r.fullName()) + ":" + p
	id := e.workflows[k]
	if id == 0 {
		id = e.newID()
		e.workflows[k] = id
	}
	return id
}

// workflowPath turns the {workflow_id} of a dispatch URL (a file name or a
// numeric id) into the workflow's path.
func (e *Emulator) workflowPath(r *repo, wid string) string {
	if n, err := strconv.ParseInt(wid, 10, 64); err == nil {
		prefix := strings.ToLower(r.fullName()) + ":"
		for k, id := range e.workflows {
			if id == n && strings.HasPrefix(k, prefix) {
				return strings.TrimPrefix(k, prefix)
			}
		}
		return ""
	}
	return ".github/workflows/" + path.Base(wid)
}

func (e *Emulator) newRun(r *repo, act actor, p, name, event, branch, sha string) *run {
	if name == "" {
		name = p
	}
	now := e.clock.Now()
	wid := e.workflowID(r, p)
	n := 1
	for _, x := range r.runs {
		if x.workflowID == wid {
			n++
		}
	}
	ru := &run{
		id: e.newID(), workflowID: wid, name: name, path: p, event: event, status: "queued",
		headBranch: branch, headSHA: sha, runNumber: n, attempt: 1, actor: act.user, displayTitle: name,
		createdAt: now, updatedAt: now, startedAt: now, history: []runState{{at: now, status: "queued"}},
	}
	r.runs = append(r.runs, ru)
	return ru
}

func (e *Emulator) setState(ru *run, status, conclusion string) {
	now := e.clock.Now()
	ru.status, ru.conclusion, ru.updatedAt = status, conclusion, now
	ru.history = append(ru.history, runState{at: now, status: status, conclusion: conclusion})
}

// lagged is the run as GET /actions/runs/{id} reports it: as it was ru.lag ago.
func (e *Emulator) lagged(ru *run) *run {
	if ru.lag == 0 {
		return ru
	}
	cut := e.clock.Now().Add(-ru.lag)
	st := ru.history[0]
	for _, h := range ru.history {
		if !h.at.After(cut) {
			st = h
		}
	}
	v := *ru
	v.status, v.conclusion, v.updatedAt = st.status, st.conclusion, st.at
	return &v
}

// dispatch handles POST .../actions/workflows/{id}/dispatches. e.mu must be held.
func (e *Emulator) dispatch(r *repo, act actor, wid, ref string, inputs map[string]any) (*run, *Error) {
	p := e.workflowPath(r, wid)
	if p == "" {
		return nil, errNotFound
	}
	if _, ok := e.showFile(r.gitDir, "refs/heads/"+r.defaultBranch, p); !ok {
		return nil, errNotFound
	}
	if ref == "" {
		return nil, validationFailed(map[string]any{"resource": "WorkflowDispatch", "field": "ref", "code": "missing_field"})
	}
	branch := strings.TrimPrefix(ref, "refs/heads/")
	sha := e.branchSHA(r.gitDir, branch)
	if sha == "" {
		if sha = e.resolve(r.gitDir, strings.TrimPrefix(ref, "refs/tags/")); sha == "" {
			return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "No ref found for: " + ref}
		}
	}
	b, ok := e.showFile(r.gitDir, sha, p)
	if !ok {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Workflow does not have 'workflow_dispatch' trigger"}
	}
	def, err := parseWorkflow(b)
	if err != nil {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Invalid workflow file: " + err.Error()}
	}
	def.path = p
	if !def.events["workflow_dispatch"] {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Workflow does not have 'workflow_dispatch' trigger"}
	}
	if r.disabled[p] {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Cannot trigger a 'workflow_dispatch' on a disabled workflow"}
	}
	var unexpected []string
	for k := range inputs {
		if _, ok := def.dispatch[k]; !ok {
			unexpected = append(unexpected, k)
		}
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		q, _ := json.Marshal(unexpected)
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Unexpected inputs provided: " + string(q)}
	}
	var payloadInputs map[string]any
	if def.dispatch != nil {
		payloadInputs = map[string]any{}
		for _, k := range slices.Sorted(maps.Keys(def.dispatch)) {
			in := def.dispatch[k]
			v, given := inputs[k]
			switch {
			case given:
				payloadInputs[k] = v
			case in.hasDef:
				payloadInputs[k] = in.def
			case in.required:
				return nil, &Error{Status: http.StatusUnprocessableEntity, Message: fmt.Sprintf("Required input '%s' not provided", k)}
			}
		}
	}
	ru := e.newRun(r, act, p, def.name, "workflow_dispatch", branch, sha)
	byToken := act.tok != nil && act.tok.kind == workflowToken
	r.dispatches = append(r.dispatches, Dispatch{
		Workflow: path.Base(p), Ref: ref, Inputs: inputs, RunID: ru.id, Actor: act.user.login, ByGitHubToken: byToken, At: e.clock.Now(),
	})
	fullRef := ref
	if !strings.HasPrefix(fullRef, "refs/") {
		fullRef = "refs/heads/" + branch
	}
	var in any
	if payloadInputs != nil {
		in = payloadInputs
	}
	ev := e.emitRun(r, "workflow_dispatch", "", act, obj{"inputs": in, "ref": fullRef, "workflow": p}, ru.id)
	if e.opts.Runner != nil {
		ru.def, ru.payload = def, ev.Payload
		e.startRun(r, ru)
	}
	return ru, nil
}

// repositoryDispatch handles POST /repos/{o}/{r}/dispatches.
func (e *Emulator) repositoryDispatch(r *repo, act actor, eventType string, clientPayload map[string]any) *Error {
	if eventType == "" {
		return validationFailed(map[string]any{"resource": "RepositoryDispatch", "field": "event_type", "code": "missing_field"})
	}
	if len(clientPayload) > 10 {
		return validationFailed(map[string]any{"resource": "RepositoryDispatch", "field": "client_payload", "code": "custom", "message": "client_payload can't have more than 10 top-level properties"})
	}
	if clientPayload == nil {
		clientPayload = map[string]any{}
	}
	e.emit(r, "repository_dispatch", eventType, act, obj{"branch": r.defaultBranch, "client_payload": clientPayload})
	return nil
}

func (r *repo) run(id int64) *run {
	for _, x := range r.runs {
		if x.id == id {
			return x
		}
	}
	return nil
}

// ---- starting runs ----

// trigger starts the workflows on the default branch that ev starts. Events
// a GITHUB_TOKEN caused start nothing, except repository_dispatch;
// workflow_dispatch starts its run in dispatch. check_run and check_suite
// start nothing: they only reach Apps' webhooks. e.mu must be held.
func (e *Emulator) trigger(r *repo, ev Event) {
	if e.opts.Runner == nil || ev.Name == "workflow_dispatch" || ev.Name == "check_run" || ev.Name == "check_suite" ||
		(ev.ByGitHubToken && ev.Name != "repository_dispatch") {
		return
	}
	var p map[string]any
	if json.Unmarshal(ev.Payload, &p) != nil {
		return
	}
	sha := e.branchSHA(r.gitDir, r.defaultBranch)
	// Workflows come from the default branch, except for a push and a merge
	// group, which run the workflows of the commit they are about.
	wfSHA, branch, head := sha, r.defaultBranch, sha
	switch ev.Name {
	case "pull_request":
		branch, head = exprString(pick(p, "pull_request", "head", "ref")), exprString(pick(p, "pull_request", "head", "sha"))
	case "push":
		if p["deleted"] == true {
			return
		}
		head = exprString(p["after"])
		branch, wfSHA = strings.TrimPrefix(exprString(p["ref"]), "refs/heads/"), head
	case "merge_group":
		head = exprString(pick(p, "merge_group", "head_sha"))
		branch, wfSHA = strings.TrimPrefix(exprString(pick(p, "merge_group", "head_ref")), "refs/heads/"), head
	}
	f := e.opts.Faults
	for _, def := range e.workflowsAt(r, wfSHA) {
		if r.disabled[def.path] || !def.matches(ev, p) {
			continue
		}
		u := e.users[strings.ToLower(ev.Actor)]
		start := func() {
			if e.repos[strings.ToLower(r.fullName())] != r {
				return
			}
			ru := e.newRun(r, actor{user: u}, def.path, def.name, ev.Name, branch, head)
			ru.def, ru.payload = def, ev.Payload
			e.startRun(r, ru)
		}
		what := fmt.Sprintf("%s.%s (event %d) for %s", ev.Name, ev.Action, ev.Seq, def.path)
		if e.chance(f.LateEvent) {
			d := e.between(5*time.Second, orDefault(f.LateEventMax, 2*time.Minute))
			e.fault("late_event", r, 0, fmt.Sprintf("%s delivered %s late", what, d))
			e.after(d, start)
		} else {
			start()
		}
		if e.chance(f.DuplicateEvent) {
			d := e.between(time.Second, 30*time.Second)
			e.fault("duplicate_event", r, 0, fmt.Sprintf("%s delivered again %s later", what, d))
			e.after(d, start)
		}
	}
}

// exprCtx is what expressions in a run's workflow see. e.mu must be held.
func (e *Emulator) exprCtx(r *repo, ru *run, tok string, env map[string]string) map[string]any {
	var ev map[string]any
	_ = json.Unmarshal(ru.payload, &ev)
	if ev == nil {
		ev = map[string]any{}
	}
	inputs, _ := ev["inputs"].(map[string]any)
	if inputs == nil || ru.event != "workflow_dispatch" {
		inputs = map[string]any{}
	}
	secrets := map[string]any{"GITHUB_TOKEN": tok}
	for k, v := range r.secrets {
		secrets[k] = v
	}
	envc := map[string]any{}
	for k, v := range env {
		envc[k] = v
	}
	full := r.fullName()
	gh := map[string]any{
		"event_name": ru.event, "event": ev, "token": tok, "action": "", "job": "",
		"repository": full, "repository_owner": r.owner.login, "repository_id": strconv.FormatInt(r.id, 10),
		"run_id": strconv.FormatInt(ru.id, 10), "run_number": strconv.Itoa(ru.runNumber), "run_attempt": strconv.Itoa(ru.attempt),
		"ref": "refs/heads/" + ru.headBranch, "ref_name": ru.headBranch, "ref_type": "branch", "sha": ru.headSHA,
		"head_ref": "", "base_ref": "", "actor": ru.actor.login, "triggering_actor": ru.actor.login,
		"workflow": ru.name, "workflow_ref": full + "/" + ru.path + "@refs/heads/" + ru.headBranch,
		"server_url": e.url, "api_url": e.api(), "graphql_url": e.graphql(),
	}
	return map[string]any{
		"github": gh, "inputs": inputs, "secrets": secrets, "env": envc, "vars": map[string]any{},
		"runner": map[string]any{"os": "Linux", "arch": "X64", "name": "ghemu", "environment": "github-hosted"},
		"job":    map[string]any{"status": "success"}, "steps": map[string]any{}, "needs": map[string]any{},
		"matrix": map[string]any{}, "strategy": map[string]any{},
	}
}

// startRun puts a new run in its concurrency group and queues it, or leaves
// it pending. e.mu must be held.
func (e *Emulator) startRun(r *repo, ru *run) {
	ctx := e.exprCtx(r, ru, "", nil)
	if ru.def.runName != "" {
		if s, err := interpolate(ru.def.runName, ctx); err == nil && s != "" {
			ru.displayTitle = s
		}
	}
	if f := e.opts.Faults; e.chance(f.StatusLag) {
		ru.lag = e.between(time.Second, orDefault(f.StatusLagMax, time.Minute))
		e.fault("status_lag", r, ru.id, fmt.Sprintf("status reported %s late", ru.lag))
	}
	if ru.def.group != "" {
		if g, err := interpolate(ru.def.group, ctx); err == nil {
			ru.group = g
		}
		if v, err := evalExpr(ru.def.cancel, ctx); err == nil {
			ru.cancelInProgress = truthy(v) && exprString(v) != "false"
		}
	}
	if ru.group != "" {
		var active *run
		for _, x := range r.runs {
			if x == ru || x.group != ru.group || x.status == "completed" {
				continue
			}
			if x.status == "pending" {
				_ = e.cancelRun(r, x) // the newest pending one wins
			} else {
				active = x
			}
		}
		if active != nil && ru.cancelInProgress {
			_ = e.cancelRun(r, active)
			active = nil
		}
		if active != nil {
			e.setState(ru, "pending", "")
			return
		}
	}
	e.queue(r, ru, e.fast(e.between(3*time.Second, 3500*time.Millisecond)))
}

// queue makes the run queued; its jobs are created after d. e.mu must be held.
func (e *Emulator) queue(r *repo, ru *run, d time.Duration) {
	if ru.status != "queued" {
		e.setState(ru, "queued", "")
	}
	if f := e.opts.Faults; e.chance(f.DelayDispatch) {
		extra := e.between(10*time.Second, orDefault(f.DispatchDelayMax, 5*time.Minute))
		d += extra
		e.fault("delayed_dispatch", r, ru.id, fmt.Sprintf("queued %s longer", extra))
	}
	e.after(d, func() { e.createJobs(r, ru) })
}

func (e *Emulator) createJobs(r *repo, ru *run) {
	if ru.status != "queued" || ru.deleted || len(ru.jobs) > 0 {
		return
	}
	if e.chance(e.opts.Faults.CancelPending) {
		e.fault("cancelled_pending", r, ru.id, "cancelled before its jobs were created")
		e.finishRun(r, ru, "cancelled")
		return
	}
	if len(ru.def.jobs) == 0 {
		e.finishRun(r, ru, "startup_failure")
		return
	}
	now := e.clock.Now()
	ctx := e.exprCtx(r, ru, "", nil)
	for _, jd := range ru.def.jobs {
		j := &job{id: e.newID(), def: jd, name: jd.name, status: "queued", createdAt: now, startedAt: now}
		ru.jobs = append(ru.jobs, j)
		if jd.ifExpr != "" {
			if v, err := evalExpr(jd.ifExpr, ctx); err != nil || !truthy(v) {
				j.status, j.conclusion, j.completedAt = "completed", "skipped", now
				e.jobCheck(r, ru, j)
				continue
			}
		}
		e.jobCheck(r, ru, j)
		e.after(e.fast(e.between(2500*time.Millisecond, 3500*time.Millisecond)), func() { e.startJob(r, ru, j) })
	}
	e.maybeFinishRun(r, ru)
}

// jobCheck makes the check run of a new job, in its run's check suite, and
// emits check_run.created. e.mu must be held.
func (e *Emulator) jobCheck(r *repo, ru *run, j *job) {
	c := &checkRun{
		id: e.newID(), suiteID: ru.id + 1, sha: ru.headSHA, name: j.name, status: j.status, createdAt: j.createdAt,
		startedAt: j.startedAt, jobID: j.id, branch: ru.headBranch,
		detailsURL: fmt.Sprintf("%s/%s/actions/runs/%d/job/%d", e.html(), r.fullName(), ru.id, j.id),
	}
	if j.status == "completed" {
		c.conclusion, c.completedAt = j.conclusion, &j.completedAt
	}
	r.checkRuns = append(r.checkRuns, c)
	j.check = c
	e.checkCreated(r, c, actor{user: ru.actor})
	e.jobEvent(r, ru, j, "queued")
	if j.status == "completed" {
		e.jobEvent(r, ru, j, "completed")
	}
}

// jobEvent emits workflow_job with action queued, in_progress or completed.
// e.mu must be held.
func (e *Emulator) jobEvent(r *repo, ru *run, j *job, action string) {
	wj := e.jobJSON(r, ru, j)
	if action == "queued" {
		// A skipped job is queued first, as on GitHub.
		wj["status"], wj["conclusion"], wj["completed_at"] = "queued", nil, nil
	}
	e.emitRun(r, "workflow_job", action, actor{user: ru.actor}, obj{"workflow_job": wj, "deployment": nil}, ru.id)
}

// jobCheckDone completes a job's check run. e.mu must be held.
func (e *Emulator) jobCheckDone(r *repo, ru *run, j *job) {
	if c := j.check; c != nil && c.status != "completed" {
		c.status, c.conclusion, c.completedAt = "completed", j.conclusion, &j.completedAt
		e.checkCompleted(r, c, actor{user: ru.actor})
		e.jobEvent(r, ru, j, "completed")
	}
}

func (e *Emulator) startJob(r *repo, ru *run, j *job) {
	if j.status != "queued" || ru.status == "completed" || ru.deleted {
		return
	}
	now := e.clock.Now()
	j.status, j.startedAt = "in_progress", now
	j.check.status, j.check.startedAt = "in_progress", now
	if ru.status != "in_progress" {
		e.setState(ru, "in_progress", "")
	}
	e.jobEvent(r, ru, j, "in_progress")
	j.tok = e.mintWorkflowToken(r, ru.id, ru.def.perms)
	j.dir = filepath.Join(e.dataDir, "jobs", fmt.Sprintf("%d-%d", ru.id, j.id))
	ws, tmp := filepath.Join(j.dir, "workspace"), filepath.Join(j.dir, "temp")
	_ = os.MkdirAll(ws, 0o755)
	_ = os.MkdirAll(tmp, 0o755)
	eventPath := filepath.Join(j.dir, "event.json")
	_ = os.WriteFile(eventPath, ru.payload, 0o644)
	j.env = map[string]string{}
	for _, kv := range e.jobEnv(r, ru, eventPath, j.tok.value) {
		k, v, _ := strings.Cut(kv, "=")
		j.env[k] = v
	}
	for k, v := range map[string]string{
		"GITHUB_JOB": j.def.id, "GITHUB_WORKSPACE": ws, "RUNNER_TEMP": tmp, "RUNNER_OS": "Linux", "RUNNER_ARCH": "X64",
		"GITHUB_PATH": filepath.Join(tmp, "path"), "GITHUB_ENV": filepath.Join(tmp, "env"),
		"GITHUB_OUTPUT": filepath.Join(tmp, "output"), "GITHUB_STEP_SUMMARY": filepath.Join(tmp, "summary"),
	} {
		j.env[k] = v
	}
	e.addEnv(r, ru, j.tok.value, j.env, ru.def.env)
	e.addEnv(r, ru, j.tok.value, j.env, j.def.env)
	j.ctx, j.cancel = context.WithCancel(context.Background())
	j.steps = []*jobStep{{name: "Set up job", status: "completed", conclusion: "success", startedAt: now, completedAt: now}}
	timeout := 360 * time.Minute
	t, _ := interpolate(j.def.timeout, e.exprCtx(r, ru, j.tok.value, j.env))
	if v, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil && v > 0 {
		timeout = time.Duration(v * float64(time.Minute))
	}
	e.after(timeout, func() {
		if j.status == "in_progress" && !j.cancelled {
			j.cancelled = true
			j.cancel()
		}
	})
	e.runSteps(r, ru, j, 0)
}

// addEnv evaluates an env: block into dst. e.mu must be held.
func (e *Emulator) addEnv(r *repo, ru *run, tok string, dst, src map[string]string) {
	ctx := e.exprCtx(r, ru, tok, dst)
	for _, k := range slices.Sorted(maps.Keys(src)) {
		v, err := interpolate(src[k], ctx)
		if err != nil {
			v = ""
		}
		dst[k] = v
	}
}

func isSofaStep(run string) bool {
	s := strings.TrimSpace(run)
	return s == "sofa" || strings.HasPrefix(s, "sofa ")
}

func stepName(sd *stepDef) string {
	switch {
	case sd.name != "":
		return sd.name
	case sd.run != "":
		first, _, _ := strings.Cut(strings.TrimSpace(sd.run), "\n")
		return "Run " + first
	}
	return "Run " + sd.uses
}

// runSteps goes through the job's steps from step i: the ones that run
// `sofa` go to the Runner, one at a time; the rest (setup, installs) succeed
// without running. e.mu must be held.
func (e *Emulator) runSteps(r *repo, ru *run, j *job, from int) {
	for i := from; i < len(j.def.steps); i++ {
		sd := j.def.steps[i]
		now := e.clock.Now()
		st := &jobStep{name: stepName(sd), status: "completed", startedAt: now, completedAt: now}
		j.steps = append(j.steps, st)
		if j.failed {
			st.conclusion = "skipped"
			continue
		}
		env := maps.Clone(j.env)
		e.addEnv(r, ru, j.tok.value, env, sd.env)
		ctx := e.exprCtx(r, ru, j.tok.value, env)
		if sd.ifExpr != "" {
			if v, err := evalExpr(sd.ifExpr, ctx); err != nil || !truthy(v) {
				st.conclusion = "skipped"
				continue
			}
		}
		if !isSofaStep(sd.run) {
			st.conclusion = "success"
			continue
		}
		cmd, err := interpolate(sd.run, ctx)
		if err != nil {
			st.conclusion, j.failed = "failure", true
			continue
		}
		st.status, st.completedAt = "in_progress", time.Time{}
		var envList []string
		for _, k := range slices.Sorted(maps.Keys(env)) {
			envList = append(envList, k+"="+env[k])
		}
		jb := Job{
			Repo: r.fullName(), RunID: ru.id, JobID: j.id, Workflow: ru.path, Name: j.name, Step: st.name,
			Command: cmd, Env: envList, Dir: env["GITHUB_WORKSPACE"],
		}
		e.busy++
		go e.runStep(stepResult{r: r, ru: ru, j: j, st: st, i: i}, jb)
		return
	}
	e.finishJob(r, ru, j)
}

func (e *Emulator) runStep(d stepResult, jb Job) {
	var log bytes.Buffer
	jb.Log = &log
	d.code = e.opts.Runner(d.j.ctx, jb)
	d.log = log.Bytes()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.busy--
	e.idle.Broadcast()
	if _, ok := e.clock.(*ManualClock); ok {
		// Applied when the clock next moves (or by WaitJobs), so the order
		// things happen in doesn't depend on how fast processes are.
		e.done = append(e.done, d)
		return
	}
	if !e.closed {
		e.stepDone(d)
	}
}

func (e *Emulator) stepDone(d stepResult) {
	d.st.status, d.st.completedAt, d.st.log = "completed", e.clock.Now(), d.log
	switch {
	case d.j.cancelled:
		d.st.conclusion = "cancelled"
		e.finishJob(d.r, d.ru, d.j)
		return
	case d.code == 0:
		d.st.conclusion = "success"
	default:
		d.st.conclusion, d.j.failed = "failure", true
		d.st.log = fmt.Appendf(d.st.log, "##[error]Process completed with exit code %d.\n", d.code)
	}
	e.runSteps(d.r, d.ru, d.j, d.i+1)
}

// drain applies the step results that came in since the clock last moved,
// in run and job order.
func (e *Emulator) drain() {
	e.mu.Lock()
	defer e.mu.Unlock()
	done := e.done
	e.done = nil
	if e.closed {
		return
	}
	sort.SliceStable(done, func(a, b int) bool {
		if done[a].ru.id != done[b].ru.id {
			return done[a].ru.id < done[b].ru.id
		}
		return done[a].j.id < done[b].j.id
	})
	for _, d := range done {
		e.stepDone(d)
	}
}

func (e *Emulator) finishJob(r *repo, ru *run, j *job) {
	now := e.clock.Now()
	concl := "success"
	if j.cancelled {
		concl = "cancelled"
	} else if j.failed {
		concl = "failure"
	}
	j.steps = append(j.steps, &jobStep{name: "Complete job", status: "completed", conclusion: "success", startedAt: now, completedAt: now})
	j.status, j.conclusion, j.completedAt = "completed", concl, now
	e.jobCheckDone(r, ru, j)
	j.cancel()
	j.tok.expires = now // a GITHUB_TOKEN lasts as long as its job
	e.maybeFinishRun(r, ru)
}

func (e *Emulator) maybeFinishRun(r *repo, ru *run) {
	counts := map[string]int{}
	for _, j := range ru.jobs {
		if j.status != "completed" {
			return
		}
		counts[j.conclusion]++
	}
	switch {
	case counts["cancelled"] > 0:
		e.finishRun(r, ru, "cancelled")
	case counts["failure"] > 0:
		e.finishRun(r, ru, "failure")
	case counts["skipped"] == len(ru.jobs):
		e.finishRun(r, ru, "skipped")
	default:
		e.finishRun(r, ru, "success")
	}
}

// finishRun completes the run, emits workflow_run.completed, and starts the
// run waiting in its group. e.mu must be held.
func (e *Emulator) finishRun(r *repo, ru *run, concl string) {
	if ru.status == "completed" || ru.deleted {
		return
	}
	e.setState(ru, "completed", concl)
	e.emitRun(r, "workflow_run", "completed", actor{user: ru.actor}, obj{"workflow_run": e.runJSON(r, ru), "workflow": e.workflowJSON(r, ru)}, ru.id)
	e.promote(r, ru.group)
	e.kickQueue(r)
}

// promote queues the pending run of group once nothing else in it is active.
func (e *Emulator) promote(r *repo, group string) {
	if group == "" {
		return
	}
	var next *run
	for _, x := range r.runs {
		if x.group != group || x.status == "completed" {
			continue
		}
		if x.status != "pending" {
			return
		}
		next = x
	}
	if next != nil {
		e.queue(r, next, e.fast(e.between(time.Second, 1500*time.Millisecond)))
	}
}

// cancelRun cancels a run: jobs not started end cancelled at once, running
// ones when their step's process is gone. e.mu must be held.
func (e *Emulator) cancelRun(r *repo, ru *run) *Error {
	if ru.status == "completed" {
		return &Error{Status: http.StatusConflict, Message: "Cannot cancel a workflow run that is completed."}
	}
	now := e.clock.Now()
	running := false
	for _, j := range ru.jobs {
		switch j.status {
		case "queued":
			j.status, j.conclusion, j.startedAt, j.completedAt = "completed", "cancelled", now, now
			e.jobCheckDone(r, ru, j)
		case "in_progress":
			j.cancelled = true
			j.cancel()
			running = true
		}
	}
	if !running {
		e.finishRun(r, ru, "cancelled")
	}
	return nil
}

// rerunRun runs a completed run again as its next attempt: its jobs start
// over, and a stand-in CI run gets a fresh queued check run. e.mu must be
// held.
func (e *Emulator) rerunRun(r *repo, ru *run) *Error {
	if ru.status != "completed" {
		return &Error{Status: http.StatusForbidden, Message: "This workflow is already running"}
	}
	ru.attempt++
	ru.jobs = nil
	ru.startedAt = e.clock.Now()
	e.setState(ru, "queued", "")
	for _, cr := range r.checkRuns {
		if cr.runID == ru.id && cr.sha == ru.headSHA {
			e.addCheckRun(r, cr.sha, CheckRun{Name: cr.name, Status: "queued"}).runID = ru.id
			return nil
		}
	}
	if ru.def != nil && e.opts.Runner != nil {
		e.startRun(r, ru)
	}
	return nil
}

func (e *Emulator) deleteRun(r *repo, ru *run) {
	for _, j := range ru.jobs {
		if j.status == "in_progress" {
			j.cancelled = true
			j.cancel()
		}
	}
	ru.deleted = true
	r.runs = slices.DeleteFunc(r.runs, func(x *run) bool { return x == ru })
	e.promote(r, ru.group)
}

// ---- cron ----

// syncCron schedules the crons of the default branch's workflows that are
// not scheduled yet. e.mu must be held.
func (e *Emulator) syncCron(r *repo) {
	if e.opts.Runner == nil {
		return
	}
	for _, def := range e.workflowsAt(r, e.branchSHA(r.gitDir, r.defaultBranch)) {
		for _, c := range def.crons {
			key := r.fullName() + "|" + def.path + "|" + c
			spec, err := parseCron(c)
			if err != nil || e.crons[key] {
				continue
			}
			e.crons[key] = true
			e.scheduleCron(r, def.path, spec, key, e.clock.Now())
		}
	}
}

// scheduleCron fires the next slot after from, late, as GitHub does: between
// one and ten minutes after it. A seed can skip slots.
func (e *Emulator) scheduleCron(r *repo, p string, spec *cronSpec, key string, from time.Time) {
	slot := spec.next(from)
	if slot.IsZero() {
		return
	}
	late := e.fast(e.between(time.Minute, 10*time.Minute))
	e.after(slot.Add(late).Sub(e.clock.Now()), func() {
		sha := e.branchSHA(r.gitDir, r.defaultBranch)
		var def *workflowDef
		for _, d := range e.workflowsAt(r, sha) {
			if d.path == p && slices.Contains(d.crons, spec.src) {
				def = d
			}
		}
		if def == nil || e.repos[strings.ToLower(r.fullName())] != r {
			delete(e.crons, key)
			return
		}
		if r.disabled[p] {
			e.scheduleCron(r, p, spec, key, slot)
			return
		}
		if e.chance(e.opts.Faults.SkipCron) {
			e.fault("skipped_cron", r, 0, fmt.Sprintf("%s %q slot %s", p, spec.src, ts(slot)))
		} else {
			act := actor{user: r.owner}
			ru := e.newRun(r, act, p, def.name, "schedule", r.defaultBranch, sha)
			ru.def, ru.payload = def, e.payload(r, "", act, obj{"schedule": spec.src, "workflow": p})
			e.startRun(r, ru)
		}
		e.scheduleCron(r, p, spec, key, slot)
	})
}

// ---- Go API ----

// Dispatches returns the workflow_dispatch requests made on repo, oldest first.
func (e *Emulator) Dispatches(repo string) []Dispatch {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return nil
	}
	return append([]Dispatch(nil), r.dispatches...)
}

// Runs returns repo's workflow runs, oldest first, as they are (without any
// status lag).
func (e *Emulator) Runs(repo string) []Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return nil
	}
	var out []Run
	for _, x := range r.runs {
		out = append(out, Run{
			ID: x.id, Workflow: x.path, Name: x.name, DisplayTitle: x.displayTitle, Event: x.event, Status: x.status,
			Conclusion: x.conclusion, HeadBranch: x.headBranch, HeadSHA: x.headSHA, Actor: x.actor.login, Group: x.group,
		})
	}
	return out
}

// RunOptions describe a run made through the Go API.
type RunOptions struct {
	// Workflow is the workflow file's name, such as "sofa-record.yml".
	Workflow string
	// Event is what triggered the run, such as "issues".
	Event string
	// Ref is the branch the run is on; default the default branch.
	Ref string
	// Actor defaults to the repo's owner.
	Actor string
}

// CreateRun makes a queued run that nothing runs, as a stand-in for a
// workflow such as CI, and returns its id (GITHUB_RUN_ID). SetRunStatus
// moves it along; completing it emits workflow_run.completed.
func (e *Emulator) CreateRun(repo string, opts RunOptions) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return 0, fmt.Errorf("ghemu: no repo %q", repo)
	}
	if opts.Workflow == "" || opts.Event == "" {
		return 0, fmt.Errorf("ghemu: a run needs a workflow and an event")
	}
	if opts.Ref == "" {
		opts.Ref = r.defaultBranch
	}
	sha := e.branchSHA(r.gitDir, opts.Ref)
	if sha == "" {
		return 0, fmt.Errorf("ghemu: %s has no branch %s", repo, opts.Ref)
	}
	act := actor{user: r.owner}
	if opts.Actor != "" {
		act.user = e.ensureUser(opts.Actor, "User")
	}
	p := ".github/workflows/" + path.Base(opts.Workflow)
	name := ""
	if b, ok := e.showFile(r.gitDir, sha, p); ok {
		if def, err := parseWorkflow(b); err == nil {
			name = def.name
		}
	}
	return e.newRun(r, act, p, name, opts.Event, opts.Ref, sha).id, nil
}

// SetRunStatus moves a run along: status queued, in_progress or completed,
// and a conclusion once completed (a conclusion alone completes it).
// Completing a run emits workflow_run.completed and starts the run waiting
// in its concurrency group, as finishing on its own does.
func (e *Emulator) SetRunStatus(repo string, id int64, status, conclusion string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	ru := r.run(id)
	if ru == nil {
		return fmt.Errorf("ghemu: no run %d in %s", id, repo)
	}
	if status != "" && !runStatuses[status] {
		return fmt.Errorf("ghemu: unknown run status %q", status)
	}
	if conclusion != "" && !runConclusions[conclusion] {
		return fmt.Errorf("ghemu: unknown run conclusion %q", conclusion)
	}
	if status == "completed" && conclusion == "" {
		return fmt.Errorf("ghemu: a completed run needs a conclusion")
	}
	switch {
	case conclusion != "" && ru.status != "completed":
		e.finishRun(r, ru, conclusion)
	case conclusion != "":
		e.setState(ru, "completed", conclusion)
	default:
		e.setState(ru, status, "")
	}
	return nil
}

// CancelRun cancels a run, as POST /actions/runs/{id}/cancel does.
func (e *Emulator) CancelRun(repo string, id int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	ru := r.run(id)
	if ru == nil {
		return fmt.Errorf("ghemu: no run %d in %s", id, repo)
	}
	return asError(e.cancelRun(r, ru))
}

// DeleteRun forgets a run, so GET /actions/runs/{id} returns 404, as GitHub
// does for runs it no longer knows. A running job's process is killed.
func (e *Emulator) DeleteRun(repo string, id int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	ru := r.run(id)
	if ru == nil {
		return fmt.Errorf("ghemu: no run %d in %s", id, repo)
	}
	e.deleteRun(r, ru)
	return nil
}

// WaitJobs waits until no Runner call is in flight and, on a ManualClock,
// applies what they returned. On a ManualClock, a step's result is applied
// when the clock next moves or by WaitJobs, never in between, so a test that
// calls WaitJobs before each move replays the same runs from the same seed.
// It must not be called while a Runner call waits for the test.
func (e *Emulator) WaitJobs() {
	for {
		e.mu.Lock()
		for e.busy > 0 {
			e.idle.Wait()
		}
		n := len(e.done)
		e.mu.Unlock()
		if n == 0 {
			return
		}
		e.drain()
	}
}
