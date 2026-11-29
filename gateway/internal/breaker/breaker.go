// Package breaker is a circuit breaker per upstream, tripped by error rate.
//
//	closed ──(≥ MinRequests in Window and failures/total ≥ FailureRatio)──▶ open
//	open ──(OpenFor elapsed)──▶ half-open: exactly one probe request passes
//	half-open ──probe succeeds──▶ closed (window reset)
//	half-open ──probe fails──▶ open again
//
// While open, the gateway answers 503 at once instead of queueing requests
// on a service that is failing: callers fail fast, and the upstream gets
// room to recover. Only failures that say something about the upstream
// count: 5xx, timeouts and connection errors. A 4xx is the client's fault.
package breaker

import (
	"errors"
	"sync"
	"time"
)

// ErrOpen is returned by Allow while the circuit is open.
var ErrOpen = errors.New("circuit open")

// State of a breaker.
type State int

const (
	Closed State = iota
	Open
	HalfOpen
)

func (s State) String() string {
	return [...]string{"closed", "open", "half-open"}[s]
}

// Result of one call, reported through the done func Allow returns.
type Result int

const (
	Success Result = iota
	Failure
	// Ignored: the call says nothing about the upstream (the client went away).
	Ignored
)

// Config of a breaker. Zero MinRequests disables it.
type Config struct {
	Window       time.Duration // sliding window for the error rate
	MinRequests  int           // below this many calls in the window it never trips
	FailureRatio float64       // trips at or above this share of failures
	OpenFor      time.Duration // how long it stays open before a probe
}

const buckets = 10

type counts struct {
	start           time.Time
	total, failures int
}

// Breaker is safe for concurrent use.
type Breaker struct {
	cfg      Config
	now      func() time.Time
	onChange func(from, to State)

	mu       sync.Mutex
	state    State
	window   [buckets]counts
	openedAt time.Time
	probing  bool
}

// New returns a closed breaker. onChange (optional) is called on every state
// change, outside the lock.
func New(cfg Config, now func() time.Time, onChange func(from, to State)) *Breaker {
	if now == nil {
		now = time.Now
	}
	return &Breaker{cfg: cfg, now: now, onChange: onChange}
}

// State returns the current state (open turns into half-open lazily).
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Open && b.now().Sub(b.openedAt) >= b.cfg.OpenFor {
		return HalfOpen
	}
	return b.state
}

// RetryAfter is how long until the next probe is allowed (0 if not open).
func (b *Breaker) RetryAfter() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != Open {
		return 0
	}
	return max(0, b.cfg.OpenFor-b.now().Sub(b.openedAt))
}

// Allow asks to make a call. On success it returns a done func that MUST be
// called once with the call's result.
func (b *Breaker) Allow() (done func(Result), err error) {
	if b.cfg.MinRequests <= 0 {
		return func(Result) {}, nil
	}
	b.mu.Lock()
	now := b.now()
	var change *[2]State
	switch b.state {
	case Open:
		if now.Sub(b.openedAt) < b.cfg.OpenFor {
			b.mu.Unlock()
			return nil, ErrOpen
		}
		change = &[2]State{Open, HalfOpen}
		b.state, b.probing = HalfOpen, true
		b.mu.Unlock()
		b.notify(change)
		return b.doneProbe(), nil
	case HalfOpen:
		if b.probing {
			b.mu.Unlock()
			return nil, ErrOpen // one probe at a time
		}
		b.probing = true
		b.mu.Unlock()
		return b.doneProbe(), nil
	}
	b.mu.Unlock()
	return b.doneClosed(), nil
}

func (b *Breaker) doneClosed() func(Result) {
	var once sync.Once
	return func(r Result) {
		once.Do(func() {
			if r == Ignored {
				return
			}
			b.mu.Lock()
			now := b.now()
			c := b.bucket(now)
			c.total++
			if r == Failure {
				c.failures++
			}
			var change *[2]State
			if b.state == Closed {
				total, failures := b.sum(now)
				if total >= b.cfg.MinRequests && float64(failures)/float64(total) >= b.cfg.FailureRatio {
					change = &[2]State{Closed, Open}
					b.state, b.openedAt = Open, now
				}
			}
			b.mu.Unlock()
			b.notify(change)
		})
	}
}

func (b *Breaker) doneProbe() func(Result) {
	var once sync.Once
	return func(r Result) {
		once.Do(func() {
			b.mu.Lock()
			b.probing = false
			var change *[2]State
			switch r {
			case Success:
				change = &[2]State{HalfOpen, Closed}
				b.state, b.window = Closed, [buckets]counts{}
			case Failure:
				change = &[2]State{HalfOpen, Open}
				b.state, b.openedAt = Open, b.now()
			}
			b.mu.Unlock()
			b.notify(change)
		})
	}
}

func (b *Breaker) notify(change *[2]State) {
	if change != nil && b.onChange != nil {
		b.onChange(change[0], change[1])
	}
}

// bucket returns the counts for now's slot, resetting it if it is stale.
func (b *Breaker) bucket(now time.Time) *counts {
	width := b.cfg.Window / buckets
	slot := now.Truncate(width)
	c := &b.window[(slot.UnixNano()/int64(width))%buckets]
	if !c.start.Equal(slot) {
		*c = counts{start: slot}
	}
	return c
}

// sum adds the buckets that are still inside the window.
func (b *Breaker) sum(now time.Time) (total, failures int) {
	for _, c := range b.window {
		if !c.start.IsZero() && now.Sub(c.start) < b.cfg.Window {
			total += c.total
			failures += c.failures
		}
	}
	return total, failures
}
