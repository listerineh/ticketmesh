// Package ratelimit is an in-memory token bucket per key.
//
// Each key (a client IP) has a bucket that holds up to Burst tokens and
// refills at Rate tokens per second. A request spends one token; with none
// left it is refused, and the caller is told how long until the next token.
//
// The state lives in this process (ADR 0005 / phase 8 decision: no Redis
// until measurements ask for it). With N gateway replicas behind a load
// balancer the effective limit is up to N times the configured one.
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter is safe for concurrent use.
type Limiter struct {
	rate    float64 // tokens per second
	burst   float64
	maxKeys int
	now     func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	calls   int
}

type bucket struct {
	tokens float64
	last   time.Time
}

// Decision is the outcome of one Allow call.
type Decision struct {
	Allowed bool
	// Remaining whole tokens after this request.
	Remaining int
	// RetryAfter is how long until one token is available (0 when allowed).
	RetryAfter time.Duration
}

// New returns a limiter; rate <= 0 disables it (everything is allowed).
// maxKeys bounds memory: past it, idle buckets are swept first, and if the
// map is still full new keys are allowed without being tracked (fail open:
// a full table must not lock out legitimate clients).
func New(rate float64, burst int, maxKeys int, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{rate: rate, burst: float64(max(burst, 1)), maxKeys: maxKeys, now: now, buckets: map[string]*bucket{}}
}

// Limit is the bucket size, for the RateLimit-Limit header.
func (l *Limiter) Limit() int { return int(l.burst) }

// Enabled reports whether the limiter refuses anything at all.
func (l *Limiter) Enabled() bool { return l.rate > 0 }

// Allow spends one token from key's bucket if it has one.
func (l *Limiter) Allow(key string) Decision {
	if !l.Enabled() {
		return Decision{Allowed: true, Remaining: int(l.burst)}
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	l.calls++
	if l.calls%1024 == 0 {
		l.sweepLocked(now)
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys {
			l.sweepLocked(now)
		}
		if len(l.buckets) >= l.maxKeys {
			return Decision{Allowed: true, Remaining: int(l.burst) - 1}
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	// Refill for the time elapsed, capped at the bucket size.
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return Decision{Allowed: true, Remaining: int(b.tokens)}
	}
	wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	return Decision{Allowed: false, RetryAfter: wait}
}

// sweepLocked forgets buckets that have refilled completely: they behave
// exactly like a new bucket, so dropping them changes nothing but memory.
func (l *Limiter) sweepLocked(now time.Time) {
	full := time.Duration(l.burst / l.rate * float64(time.Second))
	for k, b := range l.buckets {
		if now.Sub(b.last) >= full {
			delete(l.buckets, k)
		}
	}
}

// Len is the number of tracked keys (tests and metrics).
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}
