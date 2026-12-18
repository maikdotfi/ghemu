package ghemu

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// CheckState is a commit's combined checks, as Sofa's merge step reads them.
type CheckState string

const (
	ChecksPending CheckState = "pending"
	ChecksSuccess CheckState = "success"
	ChecksFailure CheckState = "failure"
)

type checkRun struct {
	id          int64
	suiteID     int64
	sha         string
	name        string
	status      string
	conclusion  string
	createdAt   time.Time
	startedAt   time.Time
	completedAt *time.Time
	title       string
	summary     string
	detailsURL  string
	runID       int64  // the stand-in CI run of a required check
	jobID       int64  // the workflow job this check run is, if any
	branch      string // the branch CI ran for, if known
}

type commitStatus struct {
	id          int64
	sha         string
	context     string
	state       string
	description string
	targetURL   string
	createdAt   time.Time
	updatedAt   time.Time
	creator     *user
}

var (
	checkStatuses    = map[string]bool{"queued": true, "in_progress": true, "completed": true, "waiting": true, "requested": true, "pending": true}
	checkConclusions = map[string]bool{"action_required": true, "cancelled": true, "failure": true, "neutral": true, "success": true, "skipped": true, "stale": true, "timed_out": true}
	statusStates     = map[string]bool{"pending": true, "success": true, "failure": true, "error": true}
	failedConclusion = map[string]bool{"failure": true, "timed_out": true, "cancelled": true, "action_required": true}
	hexSHA           = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// latestCheckRuns returns the newest check run of each name on sha, in the
// order the names first appeared. e.mu must be held.
func latestCheckRuns(r *repo, sha string) []*checkRun {
	idx := map[string]int{}
	var out []*checkRun
	for _, c := range r.checkRuns {
		if c.sha != sha {
			continue
		}
		if i, ok := idx[c.name]; ok {
			out[i] = c
			continue
		}
		idx[c.name] = len(out)
		out = append(out, c)
	}
	return out
}

// latestStatuses returns the newest status of each context on sha.
func latestStatuses(r *repo, sha string) []*commitStatus {
	idx := map[string]int{}
	var out []*commitStatus
	for _, s := range r.statuses {
		if s.sha != sha {
			continue
		}
		if i, ok := idx[s.context]; ok {
			out[i] = s
			continue
		}
		idx[s.context] = len(out)
		out = append(out, s)
	}
	return out
}

// combinedStatus is GitHub's combined commit status: failure if any context
// is failure or error, pending if there are none or any is pending, else
// success.
func combinedStatus(sts []*commitStatus) string {
	if len(sts) == 0 {
		return "pending"
	}
	state := "success"
	for _, s := range sts {
		switch s.state {
		case "failure", "error":
			return "failure"
		case "pending":
			state = "pending"
		}
	}
	return state
}

// mergeChecks combines check runs and statuses on sha as docs/github.md's
// Checks section does, and names the first check that is not passing.
func (e *Emulator) mergeChecks(r *repo, sha string) (CheckState, string) {
	runs, sts := latestCheckRuns(r, sha), latestStatuses(r, sha)
	for _, c := range runs {
		if c.status != "completed" {
			return ChecksPending, c.name
		}
	}
	for _, s := range sts {
		if s.state == "pending" {
			return ChecksPending, s.context
		}
	}
	for _, c := range runs {
		if failedConclusion[c.conclusion] {
			return ChecksFailure, c.name
		}
	}
	for _, s := range sts {
		if s.state == "failure" || s.state == "error" {
			return ChecksFailure, s.context
		}
	}
	return ChecksSuccess, ""
}

// queueRequiredChecks stands in for CI starting on a new head commit of
// branch: each required check gets a queued check run and a queued workflow
// run named after it, for event, which completes with the check run and so
// emits workflow_run.completed.
func (e *Emulator) queueRequiredChecks(r *repo, sha, branch, event string) {
	have := map[string]bool{}
	for _, c := range latestCheckRuns(r, sha) {
		have[c.name] = true
	}
	for _, name := range r.requiredChecks {
		if !have[name] {
			cr := e.addCheckRun(r, sha, CheckRun{Name: name, Status: "queued"})
			cr.runID = e.newRun(r, actor{user: r.owner}, ".github/workflows/"+strings.ToLower(name)+".yml", name, event, branch, sha).id
			cr.branch = branch
			e.checkCreated(r, cr, actor{user: r.owner})
		}
	}
}

func (e *Emulator) addCheckRun(r *repo, sha string, c CheckRun) *checkRun {
	now := e.clock.Now()
	cr := &checkRun{id: e.newID(), sha: sha, name: c.Name, status: c.Status, conclusion: c.Conclusion, createdAt: now, startedAt: now, title: c.Title, summary: c.Summary, detailsURL: c.DetailsURL}
	for _, x := range r.checkRuns {
		if x.sha == sha && x.jobID == 0 {
			cr.suiteID = x.suiteID
			break
		}
	}
	if cr.suiteID == 0 {
		cr.suiteID = e.newID()
	}
	if cr.conclusion != "" {
		cr.status = "completed"
	}
	if cr.status == "" {
		cr.status = "queued"
	}
	if cr.status == "completed" {
		cr.completedAt = &now
	}
	r.checkRuns = append(r.checkRuns, cr)
	return cr
}

// resolveCommit turns a sha or branch name into a commit sha that exists.
func (e *Emulator) resolveCommit(r *repo, ref string) string {
	if hexSHA.MatchString(ref) {
		return e.resolve(r.gitDir, ref)
	}
	if sha := e.branchSHA(r.gitDir, ref); sha != "" {
		return sha
	}
	return e.resolve(r.gitDir, ref)
}

// CheckRun is a check run to create.
type CheckRun struct {
	Name string
	// Status is queued, in_progress or completed; default queued, or
	// completed when Conclusion is set.
	Status string
	// Conclusion: success, failure, neutral, cancelled, skipped, timed_out,
	// action_required.
	Conclusion string
	Title      string
	Summary    string
	DetailsURL string
}

// AddCheckRun creates a check run on a commit (a sha or a branch name) and
// returns its id.
func (e *Emulator) AddCheckRun(repo, ref string, c CheckRun) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return 0, fmt.Errorf("ghemu: no repo %q", repo)
	}
	if c.Name == "" {
		return 0, fmt.Errorf("ghemu: a check run needs a name")
	}
	if err := validCheck(c.Status, c.Conclusion); err != nil {
		return 0, err
	}
	sha := e.resolveCommit(r, ref)
	if sha == "" {
		return 0, fmt.Errorf("ghemu: no commit %q in %s", ref, repo)
	}
	cr := e.addCheckRun(r, sha, c)
	e.checkCreated(r, cr, actor{user: r.owner})
	return cr.id, nil
}

func validCheck(status, conclusion string) error {
	if status != "" && !checkStatuses[status] {
		return fmt.Errorf("ghemu: unknown check run status %q", status)
	}
	if conclusion != "" && !checkConclusions[conclusion] {
		return fmt.Errorf("ghemu: unknown check run conclusion %q", conclusion)
	}
	if status == "completed" && conclusion == "" {
		return fmt.Errorf("ghemu: a completed check run needs a conclusion")
	}
	return nil
}

// UpdateCheckRun sets a check run's status and conclusion. A conclusion
// completes it.
func (e *Emulator) UpdateCheckRun(repo string, id int64, status, conclusion string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	if err := validCheck(status, conclusion); err != nil {
		return err
	}
	for _, c := range r.checkRuns {
		if c.id == id {
			e.updateCheckRun(r, c, status, conclusion)
			return nil
		}
	}
	return fmt.Errorf("ghemu: no check run %d in %s", id, repo)
}

func (e *Emulator) updateCheckRun(r *repo, c *checkRun, status, conclusion string) {
	was := c.status
	if status != "" {
		c.status = status
	}
	if conclusion != "" {
		c.conclusion, c.status = conclusion, "completed"
	}
	if c.status == "completed" && c.completedAt == nil {
		now := e.clock.Now()
		c.completedAt = &now
	}
	if was != "completed" && c.status == "completed" {
		e.checkCompleted(r, c, actor{user: r.owner})
	}
	if ru := r.run(c.runID); ru != nil {
		switch {
		case c.status == "completed":
			e.finishRun(r, ru, c.conclusion)
		case c.status == "in_progress" && ru.status == "queued":
			e.setState(ru, "in_progress", "")
		}
	}
}

// CompleteChecks completes every unfinished check run on a commit (a sha or
// a branch name) with conclusion.
func (e *Emulator) CompleteChecks(repo, ref, conclusion string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	if !checkConclusions[conclusion] {
		return fmt.Errorf("ghemu: unknown check run conclusion %q", conclusion)
	}
	sha := e.resolveCommit(r, ref)
	if sha == "" {
		return fmt.Errorf("ghemu: no commit %q in %s", ref, repo)
	}
	for _, c := range r.checkRuns {
		if c.sha == sha && c.status != "completed" {
			e.updateCheckRun(r, c, "", conclusion)
		}
	}
	return nil
}

// Status is a commit status to set.
type Status struct {
	Context     string // default "default"
	State       string // pending, success, failure, error
	Description string
	TargetURL   string
}

// SetStatus sets a commit status on a commit (a sha or a branch name).
func (e *Emulator) SetStatus(repo, ref string, s Status) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	sha := e.resolveCommit(r, ref)
	if sha == "" {
		return fmt.Errorf("ghemu: no commit %q in %s", ref, repo)
	}
	return asError(e.setStatus(r, sha, s, e.users[r.owner.login]))
}

func (e *Emulator) setStatus(r *repo, sha string, s Status, creator *user) *Error {
	if !statusStates[s.State] {
		return validationFailed(map[string]any{"resource": "Status", "field": "state", "code": "custom", "message": "state is not included in the list"})
	}
	if s.Context == "" {
		s.Context = "default"
	}
	if creator == nil {
		creator = r.owner
	}
	now := e.clock.Now()
	st := &commitStatus{id: e.newID(), sha: sha, context: s.Context, state: s.State, description: s.Description, targetURL: s.TargetURL, createdAt: now, updatedAt: now, creator: creator}
	r.statuses = append(r.statuses, st)
	e.emit(r, "status", "", actor{user: creator}, e.statusEventJSON(r, st))
	e.kickQueue(r)
	return nil
}

// ---- check events ----

// checkCreated emits check_run.created, and completed when the check run
// starts out completed. e.mu must be held.
func (e *Emulator) checkCreated(r *repo, c *checkRun, act actor) {
	e.emit(r, "check_run", "created", act, obj{"check_run": e.checkRunEventJSON(r, c)})
	if c.status == "completed" {
		e.checkCompleted(r, c, act)
	}
}

// checkCompleted emits check_run.completed, and check_suite.completed when
// that was the suite's last check run to complete. e.mu must be held.
func (e *Emulator) checkCompleted(r *repo, c *checkRun, act actor) {
	e.emit(r, "check_run", "completed", act, obj{"check_run": e.checkRunEventJSON(r, c)})
	for _, x := range suiteRuns(r, c.suiteID) {
		if x.status != "completed" {
			e.kickQueue(r)
			return
		}
	}
	e.emit(r, "check_suite", "completed", act, obj{"check_suite": e.checkSuiteJSON(r, c)})
	e.kickQueue(r)
}

// suiteRuns returns the newest check run of each name in a suite.
func suiteRuns(r *repo, suiteID int64) []*checkRun {
	var out []*checkRun
	idx := map[string]int{}
	for _, x := range r.checkRuns {
		if x.suiteID != suiteID {
			continue
		}
		if i, ok := idx[x.name]; ok {
			out[i] = x
			continue
		}
		idx[x.name] = len(out)
		out = append(out, x)
	}
	return out
}

// suiteConclusion is the conclusion of a suite whose check runs all
// completed: the worst of theirs, with success over neutral and skipped.
func suiteConclusion(runs []*checkRun) string {
	order := []string{"action_required", "timed_out", "cancelled", "failure", "stale", "success", "neutral", "skipped"}
	best := len(order)
	for _, c := range runs {
		if i := slices.Index(order, c.conclusion); i >= 0 && i < best {
			best = i
		}
	}
	if best == len(order) {
		return "success"
	}
	return order[best]
}

// headBranch is the branch a check suite on sha ran for: what CI recorded,
// else an open PR's head, else a branch at sha. e.mu must be held.
func (e *Emulator) headBranch(r *repo, c *checkRun) any {
	if c.branch != "" {
		return c.branch
	}
	for _, iss := range r.issues {
		if iss.pr != nil && iss.state == "open" && iss.pr.headSHA == c.sha {
			return iss.pr.headRef
		}
	}
	refs := e.refs(r.gitDir)
	if refs[r.defaultBranch] == c.sha {
		return r.defaultBranch
	}
	for _, b := range slices.Sorted(maps.Keys(refs)) {
		if refs[b] == c.sha {
			return b
		}
	}
	return nil
}

// Checks returns the combined checks of a commit (a sha or a branch name),
// as docs/github.md's Checks section combines them.
func (e *Emulator) Checks(repo, ref string) (CheckState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return "", fmt.Errorf("ghemu: no repo %q", repo)
	}
	sha := e.resolveCommit(r, ref)
	if sha == "" {
		return "", fmt.Errorf("ghemu: no commit %q in %s", ref, repo)
	}
	st, _ := e.mergeChecks(r, sha)
	return st, nil
}
