package ghemu

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// Event is one webhook event, with its payload in the shape GitHub writes to
// GITHUB_EVENT_PATH.
type Event struct {
	// Seq numbers events from 1, in the order they happened.
	Seq int64
	// Repo is "owner/name".
	Repo string
	// Name is GITHUB_EVENT_NAME: issues, pull_request, issue_comment,
	// workflow_dispatch, repository_dispatch, workflow_run, check_run,
	// check_suite, status.
	Name string
	// Action is the payload's action, such as "labeled". workflow_dispatch
	// has none.
	Action string
	// Actor is the sender's login.
	Actor string
	// ByGitHubToken is true when a workflow's GITHUB_TOKEN caused the event.
	// GitHub starts no workflows for those, except workflow_dispatch and
	// repository_dispatch.
	ByGitHubToken bool
	// RunID is the run a workflow_dispatch made, or the run a workflow_run
	// is about; zero otherwise.
	RunID   int64
	At      time.Time
	Payload json.RawMessage
}

// WritePayload writes the payload to path, as GitHub writes it to
// GITHUB_EVENT_PATH.
func (ev Event) WritePayload(path string) error {
	return os.WriteFile(path, ev.Payload, 0o644)
}

func (e *Emulator) emit(r *repo, name, action string, act actor, p obj) {
	e.emitRun(r, name, action, act, p, 0)
}

// payload completes an event payload with its action, repository, sender
// and organization, as GitHub writes it to GITHUB_EVENT_PATH.
func (e *Emulator) payload(r *repo, action string, act actor, p obj) []byte {
	if action != "" {
		p["action"] = action
	}
	p["repository"] = e.repoJSON(r)
	p["sender"] = e.userJSON(act.user)
	if r.owner.typ == "Organization" {
		p["organization"] = e.orgJSON(r.owner)
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		panic(fmt.Sprintf("ghemu: marshal payload: %v", err))
	}
	return b
}

// emitRun records an event and starts the workflows it triggers.
func (e *Emulator) emitRun(r *repo, name, action string, act actor, p obj, runID int64) Event {
	ev := Event{
		Seq: int64(len(e.events) + 1), Repo: r.fullName(), Name: name, Action: action, Actor: act.user.login,
		ByGitHubToken: act.tok != nil && act.tok.kind == workflowToken, RunID: runID, At: e.clock.Now(),
		Payload: e.payload(r, action, act, p),
	}
	e.events = append(e.events, ev)
	if e.opts.OnEvent != nil {
		e.opts.OnEvent(ev)
	}
	e.deliverEvent(r, ev)
	e.trigger(r, ev)
	return ev
}

// Events returns the events with Seq greater than since, oldest first.
// Events(0) returns them all.
func (e *Emulator) Events(since int64) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	if since < 0 {
		since = 0
	}
	if since >= int64(len(e.events)) {
		return nil
	}
	return append([]Event(nil), e.events[since:]...)
}

// LastEvent returns the newest event, if any.
func (e *Emulator) LastEvent() (Event, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.events) == 0 {
		return Event{}, false
	}
	return e.events[len(e.events)-1], true
}

// JobEnv returns the environment a job of run runID would see: the GITHUB_*
// variables Sofa reads, with GITHUB_EVENT_PATH set to eventPath and a fresh
// GITHUB_TOKEN for the run.
func (e *Emulator) JobEnv(repo string, runID int64, eventPath string) ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return nil, fmt.Errorf("ghemu: no repo %q", repo)
	}
	ru := r.run(runID)
	if ru == nil {
		return nil, fmt.Errorf("ghemu: no run %d in %s", runID, repo)
	}
	perms := Permissions(nil)
	if ru.def != nil {
		perms = ru.def.perms
	}
	return e.jobEnv(r, ru, eventPath, e.mintWorkflowToken(r, ru.id, perms).value), nil
}

// jobEnv is the GITHUB_* environment of a job of ru. e.mu must be held.
func (e *Emulator) jobEnv(r *repo, ru *run, eventPath, tok string) []string {
	full, url := r.fullName(), e.url
	return []string{
		"CI=true",
		"GITHUB_ACTIONS=true",
		"GITHUB_EVENT_NAME=" + ru.event,
		"GITHUB_EVENT_PATH=" + eventPath,
		fmt.Sprintf("GITHUB_RUN_ID=%d", ru.id),
		fmt.Sprintf("GITHUB_RUN_NUMBER=%d", ru.runNumber),
		fmt.Sprintf("GITHUB_RUN_ATTEMPT=%d", ru.attempt),
		"GITHUB_REPOSITORY=" + full,
		"GITHUB_REPOSITORY_OWNER=" + r.owner.login,
		"GITHUB_SERVER_URL=" + url,
		"GITHUB_API_URL=" + e.api(),
		"GITHUB_GRAPHQL_URL=" + url + "/api/graphql",
		"GITHUB_REF=refs/heads/" + ru.headBranch,
		"GITHUB_REF_NAME=" + ru.headBranch,
		"GITHUB_REF_TYPE=branch",
		"GITHUB_SHA=" + ru.headSHA,
		"GITHUB_WORKFLOW=" + ru.name,
		"GITHUB_WORKFLOW_REF=" + full + "/" + ru.path + "@refs/heads/" + ru.headBranch,
		"GITHUB_ACTOR=" + ru.actor.login,
		"GITHUB_TRIGGERING_ACTOR=" + ru.actor.login,
		"GITHUB_TOKEN=" + tok,
	}
}
