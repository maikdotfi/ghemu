// Package ghemu emulates the parts of GitHub that Sofa uses: REST at GitHub
// Enterprise Server paths (/api/v3) and on api.<host>, git over smart HTTP, App JWTs and
// installation tokens, and the event payloads GitHub writes to
// GITHUB_EVENT_PATH. It is not a general GitHub emulator.
//
// An Emulator is used in two ways: in-process, through the methods below (set
// up repos and Apps, act as a human, read state), and over HTTP, through
// Handler, which serves the REST API, git, and ghemu's own control API under
// /_ghemu/.
package ghemu

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Options configure an Emulator. The zero value works.
type Options struct {
	// URL is the emulator's external base URL, such as
	// "http://127.0.0.1:8080". Repos are cloned from
	// URL+"/{owner}/{repo}.git", and the REST API is where Layout puts it.
	// Listen sets it.
	URL string
	// Layout is where the REST API and GraphQL are, and so the URLs ghemu
	// puts in event payloads, webhooks and the Go API: LayoutEnterprise
	// (the default, URL+"/api/v3") or LayoutDotCom (api.<URL's host>).
	// Either way ghemu serves both: requests to api.<host> get REST at the
	// root and GraphQL at /graphql, requests to /api/v3 on any host get
	// GitHub Enterprise Server's paths, and URLs in REST and GraphQL
	// responses follow the layout the request came in on.
	Layout Layout
	// DataDir holds the bare git repos. Empty means a temporary directory,
	// removed by Close.
	DataDir string
	// Clock is the time source. Nil means the real clock.
	Clock Clock
	// Seed seeds the tokens the emulator mints. Zero picks a random seed.
	Seed uint64
	// MaxPerPage caps per_page on paged lists (GitHub's cap is 100). Tests
	// set it low so that a second page happens.
	MaxPerPage int
	// Git is the git binary. Empty means "git" from PATH.
	Git string
	// TokenTTL is how long an installation token lasts. Zero means one hour,
	// as on GitHub.
	TokenTTL time.Duration
	// OnEvent, if set, is called with every event as it is emitted, with
	// the emulator's lock held: it must not call back into the emulator.
	OnEvent func(Event)
	// Runner, if set, makes ghemu run workflows: events and dispatches
	// start the workflows on the default branch whose on: and job if:
	// match, and each step that runs `sofa ...` is handed to Runner. Nil
	// means workflows don't run: a dispatch makes a queued run, and tests
	// move it with SetRunStatus. See ExecRunner.
	Runner Runner
	// Faults are the faults to inject, drawn from Seed.
	Faults Faults
	// Speed divides ghemu's own waits: a run queued before its jobs exist,
	// a job waiting for a runner, a pending run in a concurrency group,
	// cron firing after its slot, and the Retry-After of the RateLimit
	// fault (whole seconds, at least 1). Fault delays with a ...Max field
	// keep that maximum. Zero means 1, GitHub's timing; 10 makes a run's
	// 6 s from dispatch to running about 0.6 s.
	Speed float64
}

// Emulator is one emulated GitHub. All its methods are safe for concurrent use.
type Emulator struct {
	opts    Options
	clock   Clock
	git     string
	dataDir string
	ownsDir bool

	mu        sync.Mutex
	url       string
	rnd       *mrand.Rand
	lastID    int64
	users     map[string]*user // by lower-case login
	repos     map[string]*repo // by lower-case "owner/name"
	apps      map[int64]*app
	installs  map[int64]*installation
	tokens    map[string]*token
	events    []Event
	workflows map[string]int64 // "owner/name:path" → workflow id
	signedIn  string           // who the web UI acts as when the request doesn't say

	sched  *mrand.Rand     // the seeded scheduler: delays and faults
	guids  *mrand.Rand     // X-GitHub-Delivery GUIDs
	faults []Fault         // the faults injected so far
	crons  map[string]bool // "owner/name|path|cron" → scheduled
	busy   int             // Runner calls in flight
	idle   *sync.Cond      // signalled when busy drops
	done   []stepResult    // Runner results not applied yet (ManualClock)
	closed bool

	hookQueue   []*hookDelivery // webhook deliveries waiting to be sent
	hookRunning bool            // the delivery worker is running
	hookCtx     context.Context // cancelled by Close, to stop a delivery
	hookCancel  context.CancelFunc

	srv *http.Server
}

// New creates an Emulator. It checks that git is usable.
func New(opts Options) (*Emulator, error) {
	e := &Emulator{
		opts:      opts,
		clock:     opts.Clock,
		git:       opts.Git,
		dataDir:   opts.DataDir,
		url:       strings.TrimSuffix(opts.URL, "/"),
		lastID:    1000,
		users:     map[string]*user{},
		repos:     map[string]*repo{},
		apps:      map[int64]*app{},
		installs:  map[int64]*installation{},
		tokens:    map[string]*token{},
		workflows: map[string]int64{},
		crons:     map[string]bool{},
	}
	e.idle = sync.NewCond(&e.mu)
	e.hookCtx, e.hookCancel = context.WithCancel(context.Background())
	if e.clock == nil {
		e.clock = realClock{}
	}
	if mc, ok := e.clock.(*ManualClock); ok {
		mc.onAdvance(e.drain)
	}
	if e.git == "" {
		e.git = "git"
	}
	if e.url == "" {
		e.url = "http://ghemu.invalid"
	}
	seed := opts.Seed
	if seed == 0 {
		var b [8]byte
		_, _ = rand.Read(b[:])
		seed = binary.LittleEndian.Uint64(b[:])
	}
	var s [32]byte
	binary.LittleEndian.PutUint64(s[:], seed)
	e.rnd = mrand.New(mrand.NewChaCha8(s))
	// The scheduler draws from its own stream, so minting a token doesn't
	// shift the delays and faults that follow.
	s[31] = 1
	e.sched = mrand.New(mrand.NewChaCha8(s))
	// And delivery GUIDs from a third, so a webhook URL shifts neither.
	s[31] = 2
	e.guids = mrand.New(mrand.NewChaCha8(s))
	if err := e.checkGit(); err != nil {
		return nil, err
	}
	if e.dataDir == "" {
		d, err := os.MkdirTemp("", "ghemu-")
		if err != nil {
			return nil, err
		}
		e.dataDir, e.ownsDir = d, true
	} else if err := os.MkdirAll(e.dataDir, 0o755); err != nil {
		return nil, err
	}
	// The bot that GITHUB_TOKEN acts as.
	e.ensureUser("github-actions[bot]", "Bot")
	return e, nil
}

// URL returns the emulator's external base URL.
func (e *Emulator) URL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.url
}

// APIURL returns the REST base URL: URL()+"/api/v3", or https://api.<host>
// in LayoutDotCom.
func (e *Emulator) APIURL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.api()
}

// GraphQLURL returns the GraphQL URL: URL()+"/api/graphql", or
// https://api.<host>/graphql in LayoutDotCom.
func (e *Emulator) GraphQLURL() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.graphql()
}

// SetURL sets the external base URL, for when the emulator is served by
// something other than Listen.
func (e *Emulator) SetURL(u string) {
	e.mu.Lock()
	e.url = strings.TrimSuffix(u, "/")
	e.mu.Unlock()
}

// Listen serves the emulator on addr (such as "127.0.0.1:0") in the
// background and sets URL to match. Close stops it.
func (e *Emulator) Listen(addr string) (string, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	e.SetURL("http://" + l.Addr().String())
	srv := &http.Server{Handler: e.Handler(), ReadHeaderTimeout: 30 * time.Second}
	e.mu.Lock()
	e.srv = srv
	e.mu.Unlock()
	go func() { _ = srv.Serve(l) }()
	return e.URL(), nil
}

// Close stops serving, kills the jobs' processes, and removes the data
// directory if the emulator made it. Nothing scheduled runs after it.
func (e *Emulator) Close() error {
	e.mu.Lock()
	srv := e.srv
	e.srv = nil
	e.closed = true
	for _, r := range e.repos {
		for _, ru := range r.runs {
			for _, j := range ru.jobs {
				if j.cancel != nil {
					j.cancel()
				}
			}
		}
	}
	e.hookCancel()
	for e.busy > 0 || e.hookRunning {
		e.idle.Wait()
	}
	e.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	if e.ownsDir {
		return os.RemoveAll(e.dataDir)
	}
	return nil
}

// Now returns the emulator's current time.
func (e *Emulator) Now() time.Time { return e.clock.Now() }

func (e *Emulator) newID() int64 {
	e.lastID++
	return e.lastID
}

// randString returns n characters of [A-Za-z0-9] from the seeded source.
func (e *Emulator) randString(n int) string {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = chars[e.rnd.IntN(len(chars))]
	}
	return string(b)
}

// ---- users ----

type user struct {
	id    int64
	login string
	typ   string // User, Organization or Bot
}

func (e *Emulator) ensureUser(login, typ string) *user {
	if u, ok := e.users[strings.ToLower(login)]; ok {
		return u
	}
	u := &user{id: e.newID(), login: login, typ: typ}
	e.users[strings.ToLower(login)] = u
	return u
}

// CreateUser creates a user account. Creating one that exists does nothing.
func (e *Emulator) CreateUser(login string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureUser(login, "User")
}

// CreateOrg creates an organization. Creating one that exists does nothing.
func (e *Emulator) CreateOrg(login string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ensureUser(login, "Organization")
}

// ---- permissions ----

// Permissions maps a permission (contents, issues, pull_requests, metadata,
// actions, workflows, checks, statuses) to "read" or "write".
type Permissions map[string]string

func (p Permissions) allows(name, level string) bool {
	if name == "metadata" && level == "read" {
		return true
	}
	switch p[name] {
	case "write", "admin":
		return true
	case "read":
		return level == "read"
	}
	return false
}

func (p Permissions) clone() Permissions {
	c := Permissions{}
	for k, v := range p {
		c[k] = v
	}
	return c
}

// DefaultAppPermissions are the permissions Sofa's App has: Contents, Pull
// requests and Issues read/write, Metadata read, and no Workflows.
func DefaultAppPermissions() Permissions {
	return Permissions{"contents": "write", "pull_requests": "write", "issues": "write", "metadata": "read"}
}

// DefaultWorkflowPermissions are a GITHUB_TOKEN's permissions: the permissive
// default, which includes actions: write and never workflows.
func DefaultWorkflowPermissions() Permissions {
	return Permissions{
		"actions": "write", "contents": "write", "issues": "write", "pull_requests": "write",
		"checks": "write", "statuses": "write", "metadata": "read",
	}
}

func allPermissions() Permissions {
	p := DefaultWorkflowPermissions()
	p["workflows"] = "write"
	return p
}

var collaboratorLevels = map[string]int{"none": 0, "read": 1, "triage": 2, "write": 3, "maintain": 4, "admin": 5}

func errorf(status int, format string, args ...any) *Error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// Error is an API error: an HTTP status and GitHub's message for it.
type Error struct {
	Status  int
	Message string
	Errors  []map[string]any
	doc     string // documentation_url, if not the generic one
}

func (e *Error) Error() string { return fmt.Sprintf("%d %s", e.Status, e.Message) }

var errNotFound = &Error{Status: http.StatusNotFound, Message: "Not Found"}
