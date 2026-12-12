package ghemu

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Actions, part 1: workflow_dispatch is checked against the workflow file
// and recorded, and makes a queued run; nothing runs it. Tests move runs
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
	ID         int64
	Workflow   string // the workflow file's path, .github/workflows/x.yml
	Event      string
	Status     string
	Conclusion string
	HeadBranch string
	HeadSHA    string
}

var (
	runStatuses    = map[string]bool{"queued": true, "in_progress": true, "completed": true, "waiting": true, "requested": true, "pending": true}
	runConclusions = map[string]bool{"action_required": true, "cancelled": true, "failure": true, "neutral": true, "success": true, "skipped": true, "stale": true, "timed_out": true, "startup_failure": true}
)

type workflowInput struct {
	required bool
	def      any
	hasDef   bool
}

// workflowDef is what ghemu reads of a workflow file so far.
type workflowDef struct {
	name     string
	events   map[string]bool
	dispatch map[string]workflowInput // workflow_dispatch inputs; nil when it takes none
}

func parseWorkflow(b []byte) (*workflowDef, error) {
	var doc struct {
		Name string    `yaml:"name"`
		On   yaml.Node `yaml:"on"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	w := &workflowDef{name: doc.Name, events: map[string]bool{}}
	on := doc.On
	switch on.Kind {
	case yaml.ScalarNode:
		w.events[on.Value] = true
	case yaml.SequenceNode:
		for _, n := range on.Content {
			w.events[n.Value] = true
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(on.Content); i += 2 {
			ev, cfg := on.Content[i].Value, on.Content[i+1]
			w.events[ev] = true
			if ev != "workflow_dispatch" || cfg.Kind != yaml.MappingNode {
				continue
			}
			var wd struct {
				Inputs map[string]struct {
					Required bool      `yaml:"required"`
					Default  yaml.Node `yaml:"default"`
				} `yaml:"inputs"`
			}
			if err := cfg.Decode(&wd); err != nil {
				return nil, err
			}
			if len(wd.Inputs) > 0 {
				w.dispatch = map[string]workflowInput{}
			}
			for name, in := range wd.Inputs {
				wi := workflowInput{required: in.Required}
				if in.Default.Kind != 0 {
					wi.hasDef = true
					var v any
					_ = in.Default.Decode(&v)
					wi.def = v
				}
				w.dispatch[name] = wi
			}
		}
	}
	return w, nil
}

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
		createdAt: now, updatedAt: now, startedAt: now,
	}
	r.runs = append(r.runs, ru)
	return ru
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
	if !def.events["workflow_dispatch"] {
		return nil, &Error{Status: http.StatusUnprocessableEntity, Message: "Workflow does not have 'workflow_dispatch' trigger"}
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
		names := make([]string, 0, len(def.dispatch))
		for k := range def.dispatch {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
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
	e.emitRun(r, "workflow_dispatch", "", act, obj{"inputs": in, "ref": fullRef, "workflow": p}, ru.id)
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

// Runs returns repo's workflow runs, oldest first.
func (e *Emulator) Runs(repo string) []Run {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return nil
	}
	var out []Run
	for _, x := range r.runs {
		out = append(out, Run{ID: x.id, Workflow: x.path, Event: x.event, Status: x.status, Conclusion: x.conclusion, HeadBranch: x.headBranch, HeadSHA: x.headSHA})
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

// CreateRun makes a queued run, as GitHub does when an event triggers a
// workflow, and returns its id (GITHUB_RUN_ID).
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
	if status != "" {
		ru.status = status
	}
	if conclusion != "" {
		ru.status, ru.conclusion = "completed", conclusion
	}
	if ru.status == "completed" && ru.conclusion == "" {
		return fmt.Errorf("ghemu: a completed run needs a conclusion")
	}
	ru.updatedAt = e.clock.Now()
	return nil
}

// DeleteRun forgets a run, so GET /actions/runs/{id} returns 404, as GitHub
// does for runs it no longer knows.
func (e *Emulator) DeleteRun(repo string, id int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	for i, x := range r.runs {
		if x.id == id {
			r.runs = append(r.runs[:i:i], r.runs[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("ghemu: no run %d in %s", id, repo)
}
