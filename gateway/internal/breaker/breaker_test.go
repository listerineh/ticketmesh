package breaker

import (
	"errors"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

var cfg = Config{Window: 10 * time.Second, MinRequests: 20, FailureRatio: 0.5, OpenFor: 5 * time.Second}

func setup() (*Breaker, *clock, *[]string) {
	c := &clock{t: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	var changes []string
	b := New(cfg, c.now, func(from, to State) { changes = append(changes, from.String()+"→"+to.String()) })
	return b, c, &changes
}

func call(t *testing.T, b *Breaker, r Result) error {
	t.Helper()
	done, err := b.Allow()
	if err != nil {
		return err
	}
	done(r)
	return nil
}

func TestTripsOnlyWithEnoughCallsAndFailures(t *testing.T) {
	b, _, _ := setup()
	for range 19 {
		_ = call(t, b, Failure) // 19 failures: below MinRequests
	}
	if b.State() != Closed {
		t.Fatal("must not trip below MinRequests")
	}
	_ = call(t, b, Failure)
	if b.State() != Open {
		t.Fatal("20 calls, all failed: must trip")
	}
}

func TestAHealthyMajorityKeepsItClosed(t *testing.T) {
	b, _, _ := setup()
	for i := range 100 {
		r := Success
		if i%3 == 0 {
			r = Failure // 34% failures
		}
		_ = call(t, b, r)
	}
	if b.State() != Closed {
		t.Fatal("34% failures is under the 50% ratio")
	}
}

func TestOldFailuresSlideOutOfTheWindow(t *testing.T) {
	b, c, _ := setup()
	for range 15 {
		_ = call(t, b, Failure)
	}
	c.advance(11 * time.Second) // those 15 are now outside the 10 s window
	for range 10 {
		_ = call(t, b, Failure)
	}
	if b.State() != Closed {
		t.Fatal("only 10 calls are in the window: under MinRequests")
	}
}

func TestOpenFailsFastThenOneProbeDecides(t *testing.T) {
	b, c, changes := setup()
	for range 20 {
		_ = call(t, b, Failure)
	}
	if err := call(t, b, Success); !errors.Is(err, ErrOpen) {
		t.Fatalf("open: want ErrOpen, got %v", err)
	}
	if b.RetryAfter() != 5*time.Second {
		t.Fatalf("retry after %s", b.RetryAfter())
	}

	c.advance(5 * time.Second)
	probe, err := b.Allow()
	if err != nil {
		t.Fatalf("after OpenFor one probe must pass: %v", err)
	}
	if _, err := b.Allow(); !errors.Is(err, ErrOpen) {
		t.Fatal("a second request while probing must be refused")
	}
	probe(Failure)
	if b.State() != Open {
		t.Fatal("a failed probe reopens")
	}

	c.advance(5 * time.Second)
	probe, _ = b.Allow()
	probe(Success)
	if b.State() != Closed {
		t.Fatal("a good probe closes")
	}
	for range 19 {
		_ = call(t, b, Failure)
	}
	if b.State() != Closed {
		t.Fatal("closing resets the window: 19 new failures are under MinRequests")
	}
	want := []string{"closed→open", "open→half-open", "half-open→open", "open→half-open", "half-open→closed"}
	if len(*changes) != len(want) {
		t.Fatalf("changes %v, want %v", *changes, want)
	}
	for i := range want {
		if (*changes)[i] != want[i] {
			t.Fatalf("changes %v, want %v", *changes, want)
		}
	}
}

func TestIgnoredResultsDoNotCount(t *testing.T) {
	b, _, _ := setup()
	for range 50 {
		_ = call(t, b, Ignored)
	}
	for range 19 {
		_ = call(t, b, Failure)
	}
	if b.State() != Closed {
		t.Fatal("client cancellations must not count as calls")
	}
}

func TestDisabled(t *testing.T) {
	b := New(Config{}, nil, nil)
	for range 100 {
		if err := call(t, b, Failure); err != nil {
			t.Fatal("MinRequests 0 disables the breaker")
		}
	}
}
