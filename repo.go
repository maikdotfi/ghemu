package ghemu

import (
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type repo struct {
	id             int64
	owner          *user
	name           string
	defaultBranch  string
	private        bool
	createdAt      time.Time
	pushedAt       time.Time
	gitDir         string
	gitMu          sync.Mutex // serialises ref updates: pushes, merges, API commits
	collaborators  map[string]string
	labels         map[string]*label // by lower-case name
	issues         []*issue          // issues[n-1] is number n
	checkRuns      []*checkRun
	statuses       []*commitStatus
	runs           []*run
	dispatches     []Dispatch
	requiredChecks []string
	secrets        map[string]string
	wfSHA          string          // the commit wfDefs were read from
	wfDefs         []*workflowDef  // its workflows
	disabled       map[string]bool // workflow paths disabled with gh workflow disable
	queue          []*issue        // the merge queue, oldest first
	advancing      bool            // the merge queue is being worked on
}

func (r *repo) fullName() string { return r.owner.login + "/" + r.name }

func (r *repo) issue(n int) *issue {
	if n < 1 || n > len(r.issues) {
		return nil
	}
	return r.issues[n-1]
}

// RepoOptions describe a new repo.
type RepoOptions struct {
	// DefaultBranch defaults to "main".
	DefaultBranch string
	// Public makes the repo public; repos are private by default.
	Public bool
	// Files are the initial commit's files, path → content. Empty means a
	// README.md. Ignored when Source is set.
	Files map[string]string
	// Source is a local git repo whose branches are copied in, instead of
	// an initial commit. It must have DefaultBranch.
	Source string
	// Collaborators maps login → permission (read, triage, write, maintain,
	// admin). The owner of a user-owned repo is always admin.
	Collaborators map[string]string
	// RequiredChecks stand in for CI: each PR head commit gets a queued check
	// run of each name, which tests complete. Merging waits for them.
	RequiredChecks []string
	// Secrets are the repo's Actions secrets, for ${{ secrets.NAME }}.
	Secrets map[string]string
}

// CreateRepo creates "owner/name". An owner that does not exist yet is
// created as an organization.
func (e *Emulator) CreateRepo(fullName string, opts RepoOptions) error {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("ghemu: repo name %q is not owner/name", fullName)
	}
	if opts.DefaultBranch == "" {
		opts.DefaultBranch = "main"
	}
	e.mu.Lock()
	if e.repos[strings.ToLower(fullName)] != nil {
		e.mu.Unlock()
		return fmt.Errorf("ghemu: repo %s exists", fullName)
	}
	ou := e.users[strings.ToLower(owner)]
	if ou == nil {
		ou = e.ensureUser(owner, "Organization")
	}
	now := e.clock.Now()
	r := &repo{
		id:             e.newID(),
		owner:          ou,
		name:           name,
		defaultBranch:  opts.DefaultBranch,
		private:        !opts.Public,
		createdAt:      now,
		pushedAt:       now,
		gitDir:         filepath.Join(e.dataDir, "repos", strings.ToLower(ou.login), strings.ToLower(name)+".git"),
		collaborators:  map[string]string{},
		labels:         map[string]*label{},
		requiredChecks: append([]string(nil), opts.RequiredChecks...),
		secrets:        maps.Clone(opts.Secrets),
	}
	if ou.typ == "User" {
		r.collaborators[strings.ToLower(ou.login)] = "admin"
	}
	for login, perm := range opts.Collaborators {
		if _, ok := collaboratorLevels[perm]; !ok {
			e.mu.Unlock()
			return fmt.Errorf("ghemu: unknown permission %q", perm)
		}
		e.ensureUser(login, "User")
		r.collaborators[strings.ToLower(login)] = perm
	}
	e.repos[strings.ToLower(fullName)] = r
	identity := e.userIdentity(ou)
	e.mu.Unlock()

	fail := func(err error) error {
		e.mu.Lock()
		delete(e.repos, strings.ToLower(fullName))
		e.mu.Unlock()
		return err
	}
	if err := e.initBare(r.gitDir, opts.DefaultBranch); err != nil {
		return fail(err)
	}
	if opts.Source != "" {
		if _, err := e.runGit(r.gitDir, nil, nil, "fetch", "--quiet", "--no-tags", opts.Source, "+refs/heads/*:refs/heads/*"); err != nil {
			return fail(err)
		}
		if e.branchSHA(r.gitDir, opts.DefaultBranch) == "" {
			return fail(fmt.Errorf("ghemu: %s has no branch %s", opts.Source, opts.DefaultBranch))
		}
		e.mu.Lock()
		e.syncCron(r)
		e.repoCreated(r)
		e.mu.Unlock()
		return nil
	}
	files := opts.Files
	if len(files) == 0 {
		files = map[string]string{"README.md": "# " + name + "\n"}
	}
	sha, err := e.commitFiles(r.gitDir, "", files, nil, "Initial commit", identity, identity)
	if err != nil {
		return fail(err)
	}
	if err := e.updateRef(r.gitDir, opts.DefaultBranch, sha, ""); err != nil {
		return fail(err)
	}
	e.mu.Lock()
	e.syncCron(r)
	e.repoCreated(r)
	e.mu.Unlock()
	return nil
}

// repoFor finds owner/name. e.mu must be held.
func (e *Emulator) repoFor(owner, name string) *repo {
	return e.repos[strings.ToLower(owner+"/"+name)]
}

func (e *Emulator) repoByName(full string) *repo {
	return e.repos[strings.ToLower(full)]
}

func (e *Emulator) lookupRepo(full string) (*repo, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(full)
	if r == nil {
		return nil, fmt.Errorf("ghemu: no repo %q", full)
	}
	return r, nil
}

// SetCollaborator gives login a permission on repo (read, triage, write,
// maintain, admin), or removes them with "none".
func (e *Emulator) SetCollaborator(repo, login, permission string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.repoByName(repo)
	if r == nil {
		return fmt.Errorf("ghemu: no repo %q", repo)
	}
	if _, ok := collaboratorLevels[permission]; !ok {
		return fmt.Errorf("ghemu: unknown permission %q", permission)
	}
	e.ensureUser(login, "User")
	if permission == "none" {
		delete(r.collaborators, strings.ToLower(login))
	} else {
		r.collaborators[strings.ToLower(login)] = permission
	}
	return nil
}

// CloneURL returns the repo's git URL.
func (e *Emulator) CloneURL(repo string) string { return e.URL() + "/" + repo + ".git" }

// AuthCloneURL returns the repo's git URL with a token in it, as
// https://x-access-token:<token>@host/owner/repo.git.
func (e *Emulator) AuthCloneURL(repo, tok string) string {
	u, err := url.Parse(e.CloneURL(repo))
	if err != nil {
		return ""
	}
	u.User = url.UserPassword("x-access-token", tok)
	return u.String()
}

// Branches returns each branch of repo and its head commit.
func (e *Emulator) Branches(repo string) (map[string]string, error) {
	r, err := e.lookupRepo(repo)
	if err != nil {
		return nil, err
	}
	return e.refs(r.gitDir), nil
}

// ReadFile returns a file's contents at a branch or commit.
func (e *Emulator) ReadFile(repo, rev, path string) ([]byte, error) {
	r, err := e.lookupRepo(repo)
	if err != nil {
		return nil, err
	}
	b, ok := e.showFile(r.gitDir, rev, path)
	if !ok {
		return nil, fmt.Errorf("ghemu: %s has no %s at %s", repo, path, rev)
	}
	return b, nil
}

// CommitOptions describe a commit made through the Go API.
type CommitOptions struct {
	// Branch is the branch to commit to. When it does not exist it is
	// created from From (default: the default branch).
	Branch  string
	From    string
	Files   map[string]string
	Delete  []string
	Message string
}

// Commit makes a commit as login and pushes it to a branch, as if login had
// pushed it with git: an open PR from that branch gets the commit as its
// head. It returns the commit's sha.
func (e *Emulator) Commit(repo, login string, opts CommitOptions) (string, error) {
	if opts.Branch == "" {
		return "", fmt.Errorf("ghemu: a commit needs a branch")
	}
	r, err := e.lookupRepo(repo)
	if err != nil {
		return "", err
	}
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	e.mu.Lock()
	u := e.ensureUser(login, "User")
	id := e.userIdentity(u)
	e.mu.Unlock()
	before := e.refs(r.gitDir)
	parent := before[opts.Branch]
	if parent == "" {
		from := opts.From
		if from == "" {
			from = r.defaultBranch
		}
		if parent = e.resolve(r.gitDir, from); parent == "" {
			return "", fmt.Errorf("ghemu: %s has no %s", repo, from)
		}
	}
	if opts.Message == "" {
		opts.Message = "Update files"
	}
	sha, err := e.commitFiles(r.gitDir, parent, opts.Files, opts.Delete, opts.Message, id, id)
	if err != nil {
		return "", err
	}
	if err := e.updateRef(r.gitDir, opts.Branch, sha, before[opts.Branch]); err != nil {
		return "", err
	}
	after := e.refs(r.gitDir)
	e.mu.Lock()
	e.refsChanged(r, actor{user: u}, before, after)
	e.mu.Unlock()
	return sha, nil
}

// refsChanged updates state after branches moved: each branch gets push,
// create and delete events, open PRs follow their head branch, get
// synchronize events and fresh required checks, and are closed when their
// head or base branch is deleted, as on GitHub. e.mu must be held.
func (e *Emulator) refsChanged(r *repo, act actor, before, after map[string]string) {
	var changed []string
	for b, sha := range after {
		if before[b] != sha {
			changed = append(changed, b)
		}
	}
	var deleted, others []string
	for b, sha := range before {
		others = append(others, sha)
		if _, ok := after[b]; !ok {
			deleted = append(deleted, b)
		}
	}
	if len(changed)+len(deleted) == 0 {
		return
	}
	sort.Strings(changed)
	sort.Strings(deleted)
	r.pushedAt = e.clock.Now()
	defer e.kickQueue(r)
	for _, b := range deleted {
		e.branchEvents(r, act, b, before[b], "", nil)
		closed := "closed"
		for _, iss := range r.issues {
			if p := iss.pr; p != nil && iss.state == "open" && (p.headRef == b || p.baseRef == b) {
				_ = e.editIssue(r, iss, act, issueEdit{state: &closed})
			}
		}
	}
	if len(changed) == 0 {
		return
	}
	if after[r.defaultBranch] != before[r.defaultBranch] {
		e.syncCron(r)
	}
	for _, b := range changed {
		e.branchEvents(r, act, b, before[b], after[b], others)
	}
	for _, b := range changed {
		for _, iss := range r.issues {
			p := iss.pr
			if p == nil || iss.state != "open" || p.headRef != b || p.headSHA == after[b] {
				continue
			}
			old := p.headSHA
			p.headSHA = after[b]
			iss.updatedAt = e.clock.Now()
			e.emit(r, "pull_request", "synchronize", act, obj{
				"number":       iss.number,
				"before":       old,
				"after":        p.headSHA,
				"pull_request": e.pullJSON(r, iss, true),
			})
			e.queueRequiredChecks(r, p.headSHA, b, "pull_request")
		}
	}
}

// actor is who does something: a user acting directly (through the Go API),
// or the holder of a token.
type actor struct {
	user *user
	tok  *token
}

// As returns a handle for acting as login, a human, through the Go API. The
// user is created if needed.
func (e *Emulator) As(login string) *Human {
	e.mu.Lock()
	defer e.mu.Unlock()
	return &Human{e: e, u: e.ensureUser(login, "User")}
}

// Human acts on the emulator as a person would through GitHub's web UI.
type Human struct {
	e *Emulator
	u *user
}

// GitDir returns the path of repo's bare git repo, for tests that inspect it.
func (e *Emulator) GitDir(repo string) string {
	r, err := e.lookupRepo(repo)
	if err != nil {
		return ""
	}
	return r.gitDir
}
