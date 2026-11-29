package ratelimit

import (
	"sync"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newClock() *clock { return &clock{t: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)} }

func TestBurstThenRefuseThenRefill(t *testing.T) {
	c := newClock()
	l := New(2, 3, 100, c.now) // 2 tokens/s, bucket of 3
	for i := range 3 {
		if d := l.Allow("a"); !d.Allowed || d.Remaining != 2-i {
			t.Fatalf("request %d: %+v", i, d)
		}
	}
	d := l.Allow("a")
	if d.Allowed || d.RetryAfter != 500*time.Millisecond {
		t.Fatalf("4th request: %+v, want refused with 500ms", d)
	}
	c.advance(499 * time.Millisecond)
	if l.Allow("a").Allowed {
		t.Fatal("refilled too early")
	}
	c.advance(2 * time.Millisecond)
	if !l.Allow("a").Allowed {
		t.Fatal("one token should be back after 500ms")
	}
	c.advance(time.Hour)
	if d := l.Allow("a"); d.Remaining != 2 {
		t.Fatalf("refill must cap at the burst: %+v", d)
	}
}

func TestKeysAreIndependent(t *testing.T) {
	l := New(1, 1, 100, newClock().now)
	if !l.Allow("a").Allowed || l.Allow("a").Allowed {
		t.Fatal("a: want one allowed, then refused")
	}
	if !l.Allow("b").Allowed {
		t.Fatal("b must not pay for a")
	}
}

func TestDisabled(t *testing.T) {
	l := New(0, 1, 100, nil)
	for range 100 {
		if !l.Allow("a").Allowed {
			t.Fatal("a zero rate disables the limiter")
		}
	}
}

func TestSweepAndCap(t *testing.T) {
	c := newClock()
	l := New(10, 10, 2, c.now)
	l.Allow("a")
	l.Allow("b")
	if d := l.Allow("c"); !d.Allowed || l.Len() != 2 {
		t.Fatalf("a full table fails open without tracking: %+v len=%d", d, l.Len())
	}
	c.advance(time.Second) // a and b have refilled completely
	l.Allow("c")
	if l.Len() != 1 {
		t.Fatalf("refilled buckets should be swept, len=%d", l.Len())
	}
}

func TestConcurrentCallersShareOneBucket(t *testing.T) {
	l := New(0.001, 50, 100, newClock().now)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Allow("ip").Allowed {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 50 {
		t.Fatalf("200 concurrent requests against a bucket of 50: %d allowed", allowed)
	}
}
