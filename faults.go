package ghemu

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Faults are the failures ghemu injects, each a probability from 0 to 1
// drawn from the seeded scheduler (Options.Seed), so the same seed and the
// same calls inject the same faults. The zero value injects none. Every
// fault injected is logged; see FaultLog.
type Faults struct {
	// DuplicateEvent delivers an event to a workflow twice: a second run
	// starts 1 to 30 s after the first, with its own run id.
	DuplicateEvent float64
	// LateEvent starts the run an event triggers 5 s to LateEventMax
	// (default 2 min) late. A LateEventMax under 5 s is the exact delay.
	LateEvent    float64
	LateEventMax time.Duration
	// DelayDispatch keeps a queued run waiting for a runner 10 s to
	// DispatchDelayMax (default 5 min) longer. A DispatchDelayMax under
	// 10 s is the exact delay.
	DelayDispatch    float64
	DispatchDelayMax time.Duration
	// CancelPending cancels a queued run before its jobs are created, as
	// GitHub does when it drops a run.
	CancelPending float64
	// StatusLag makes GET /actions/runs/{id} report the run as it was 1 s
	// to StatusLagMax (default 1 min) ago. A StatusLagMax under 1 s is the
	// exact lag.
	StatusLag    float64
	StatusLagMax time.Duration
	// ServerError answers a REST call with 500, 502 or 503 without doing it.
	ServerError float64
	// RateLimit answers a REST call with 429 and Retry-After without doing
	// it. Retry-After is 60 s divided by Options.Speed.
	RateLimit float64
	// ExpireToken makes a new installation token or GITHUB_TOKEN stop
	// working 30 s to 10 min after it is minted, while its expires_at still
	// says an hour: it expires mid-step.
	ExpireToken float64
	// PushRace pushes a commit to a PR's head branch just before a merge
	// through the API, so the merge is refused with 409 when it names the
	// head sha it saw, and the PR's checks start again.
	PushRace float64
	// SkipCron drops a cron slot.
	SkipCron float64
	// DropDelivery drops a webhook delivery to an App: it is sent nowhere
	// and listed as failed, as when the receiver times out.
	DropDelivery float64
	// DuplicateDelivery sends a webhook delivery again 1 to 30 s later,
	// with the same X-GitHub-Delivery GUID.
	DuplicateDelivery float64
	// LateDelivery sends a webhook delivery 5 s to LateDeliveryMax
	// (default 2 min) late. A LateDeliveryMax under 5 s is the exact delay.
	LateDelivery    float64
	LateDeliveryMax time.Duration
}

var faultKinds = map[string]func(*Faults) *float64{
	"duplicate_event":    func(f *Faults) *float64 { return &f.DuplicateEvent },
	"late_event":         func(f *Faults) *float64 { return &f.LateEvent },
	"delayed_dispatch":   func(f *Faults) *float64 { return &f.DelayDispatch },
	"cancelled_pending":  func(f *Faults) *float64 { return &f.CancelPending },
	"status_lag":         func(f *Faults) *float64 { return &f.StatusLag },
	"server_error":       func(f *Faults) *float64 { return &f.ServerError },
	"rate_limit":         func(f *Faults) *float64 { return &f.RateLimit },
	"expired_token":      func(f *Faults) *float64 { return &f.ExpireToken },
	"push_race":          func(f *Faults) *float64 { return &f.PushRace },
	"skipped_cron":       func(f *Faults) *float64 { return &f.SkipCron },
	"dropped_delivery":   func(f *Faults) *float64 { return &f.DropDelivery },
	"duplicate_delivery": func(f *Faults) *float64 { return &f.DuplicateDelivery },
	"late_delivery":      func(f *Faults) *float64 { return &f.LateDelivery },
}

// ParseFaults reads faults written as "kind=probability,...", with the
// kinds Fault.Kind names, such as "duplicate_event=0.1,server_error=0.05".
func ParseFaults(s string) (Faults, error) {
	var f Faults
	for _, part := range strings.Split(s, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		field := faultKinds[k]
		if field == nil {
			return Faults{}, fmt.Errorf("unknown fault %q", k)
		}
		p, err := strconv.ParseFloat(v, 64)
		if err != nil || p < 0 || p > 1 {
			return Faults{}, fmt.Errorf("fault %s: probability %q is not from 0 to 1", k, v)
		}
		*field(&f) = p
	}
	return f, nil
}

// Fault is one fault ghemu injected.
type Fault struct {
	// Kind is duplicate_event, late_event, delayed_dispatch,
	// cancelled_pending, status_lag, server_error, rate_limit,
	// expired_token, push_race, skipped_cron, dropped_delivery,
	// duplicate_delivery or late_delivery.
	Kind   string
	Repo   string // "owner/name", if the fault is about one
	RunID  int64  // the run, if the fault is about one
	Detail string
	At     time.Time
}

func (e *Emulator) fault(kind string, r *repo, runID int64, detail string) {
	f := Fault{Kind: kind, RunID: runID, Detail: detail, At: e.clock.Now()}
	if r != nil {
		f.Repo = r.fullName()
	}
	e.faults = append(e.faults, f)
}

// SetFaults replaces the faults to inject from now on, such as after a
// test's setup.
func (e *Emulator) SetFaults(f Faults) {
	e.mu.Lock()
	e.opts.Faults = f
	e.mu.Unlock()
}

// FaultLog returns the faults injected so far, oldest first.
func (e *Emulator) FaultLog() []Fault {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Fault(nil), e.faults...)
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// maybeExpireEarly is the ExpireToken fault. e.mu must be held.
func (e *Emulator) maybeExpireEarly(t *token) {
	if !e.chance(e.opts.Faults.ExpireToken) {
		return
	}
	d := e.between(30*time.Second, 10*time.Minute)
	t.revokeAt = e.clock.Now().Add(d)
	e.fault("expired_token", nil, t.runID, fmt.Sprintf("%s... stops working after %s", t.value[:8], d))
}

// apiFault is the ServerError and RateLimit faults, for a REST call that
// is about to be served. e.mu must be held.
func (e *Emulator) apiFault(c *call) *Error {
	f := e.opts.Faults
	what := c.r.Method + " " + strings.TrimPrefix(c.r.URL.Path, "/api/v3")
	if e.chance(f.ServerError) {
		status := []int{500, 502, 503}[e.sched.IntN(3)]
		e.fault("server_error", nil, 0, fmt.Sprintf("%s answered %d", what, status))
		return &Error{Status: status, Message: "Server Error"}
	}
	if e.chance(f.RateLimit) {
		e.fault("rate_limit", nil, 0, what+" answered 429")
		wait := max(1, int64(math.Ceil(e.fast(time.Minute).Seconds())))
		c.w.Header().Set("Retry-After", strconv.FormatInt(wait, 10))
		return &Error{Status: http.StatusTooManyRequests, Message: "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}
	}
	return nil
}

// pushRace is the PushRace fault: a commit lands on the PR's head branch
// just before the merge. e.mu and the repo's git lock must be held.
func (e *Emulator) pushRace(r *repo, iss *issue) {
	p := iss.pr
	if p.merged || iss.state != "open" || !e.chance(e.opts.Faults.PushRace) {
		return
	}
	who := e.userIdentity(iss.user)
	sha, err := e.commitFiles(r.gitDir, p.headSHA, nil, nil, "Race the merge", who, who)
	if err != nil {
		return
	}
	before := e.refs(r.gitDir)
	if e.updateRef(r.gitDir, p.headRef, sha, p.headSHA) != nil {
		return
	}
	e.fault("push_race", r, 0, fmt.Sprintf("pushed %s to %s before merging #%d", sha[:7], p.headRef, iss.number))
	e.refsChanged(r, actor{user: iss.user}, before, e.refs(r.gitDir))
}
