package ghemu

import (
	"container/heap"
	"sync"
	"time"
)

// Clock is where the emulator reads the time: token and JWT expiry, every
// timestamp it writes, the dates of the commits it makes, and when the work
// it schedules (runs, jobs, cron, faults) happens.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// ManualClock is a virtual clock: it moves only when told to, and the work
// ghemu schedules on it happens as it moves, in time order. Work due at the
// same instant happens in the order it was scheduled, so with the same seed
// and the same calls, the same things happen.
type ManualClock struct {
	mu     sync.Mutex
	t      time.Time
	timers timerHeap
	seq    uint64
	hooks  []func() // run before the clock moves: emulators apply job results
}

// NewManualClock returns a clock stopped at t.
func NewManualClock(t time.Time) *ManualClock { return &ManualClock{t: t.UTC()} }

func (c *ManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward by d. Everything scheduled up to the new
// time runs first, each at its own time, in the calling goroutine.
func (c *ManualClock) Advance(d time.Duration) { c.advanceTo(c.Now().Add(d)) }

// Set moves the clock to t. Moving it forward runs what is due, as Advance
// does; moving it back runs nothing.
func (c *ManualClock) Set(t time.Time) { c.advanceTo(t.UTC()) }

// Next returns when the next scheduled work is due, if any.
func (c *ManualClock) Next() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		return time.Time{}, false
	}
	return c.timers[0].at, true
}

func (c *ManualClock) advanceTo(target time.Time) {
	c.mu.Lock()
	hooks := append([]func(){}, c.hooks...)
	c.mu.Unlock()
	for _, h := range hooks {
		h()
	}
	for {
		c.mu.Lock()
		if len(c.timers) == 0 || c.timers[0].at.After(target) {
			c.t = target
			c.mu.Unlock()
			return
		}
		tm := heap.Pop(&c.timers).(*timer)
		if tm.at.After(c.t) {
			c.t = tm.at
		}
		c.mu.Unlock()
		tm.f()
	}
}

func (c *ManualClock) onAdvance(f func()) {
	c.mu.Lock()
	c.hooks = append(c.hooks, f)
	c.mu.Unlock()
}

func (c *ManualClock) at(t time.Time, f func()) {
	c.mu.Lock()
	c.seq++
	heap.Push(&c.timers, &timer{at: t, seq: c.seq, f: f})
	c.mu.Unlock()
}

type timer struct {
	at  time.Time
	seq uint64
	f   func()
}

type timerHeap []*timer

func (h timerHeap) Len() int { return len(h) }
func (h timerHeap) Less(i, j int) bool {
	if !h[i].at.Equal(h[j].at) {
		return h[i].at.Before(h[j].at)
	}
	return h[i].seq < h[j].seq
}
func (h timerHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *timerHeap) Push(x any)   { *h = append(*h, x.(*timer)) }
func (h *timerHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// after schedules f to run d from now, with e.mu held. On a ManualClock it
// runs when the clock passes that time; on any other clock, after a timer.
// Nothing runs once the emulator is closed.
func (e *Emulator) after(d time.Duration, f func()) {
	run := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if !e.closed {
			f()
		}
	}
	if mc, ok := e.clock.(*ManualClock); ok {
		mc.at(e.clock.Now().Add(d), run)
		return
	}
	time.AfterFunc(d, run)
}

// fast divides one of ghemu's own waits by Options.Speed.
func (e *Emulator) fast(d time.Duration) time.Duration {
	if e.opts.Speed <= 0 {
		return d
	}
	return time.Duration(float64(d) / e.opts.Speed)
}

// between returns a duration from lo to hi drawn from the seeded scheduler.
// hi wins over lo: a configured maximum below a fault's floor caps the
// fault at that maximum. e.mu must be held.
func (e *Emulator) between(lo, hi time.Duration) time.Duration {
	if hi <= lo {
		return hi
	}
	return lo + time.Duration(e.sched.Int64N(int64(hi-lo)+1))
}

// chance reports whether a fault with probability p hits, drawn from the
// seeded scheduler. e.mu must be held.
func (e *Emulator) chance(p float64) bool {
	if p <= 0 {
		return false
	}
	return e.sched.Float64() < p
}
