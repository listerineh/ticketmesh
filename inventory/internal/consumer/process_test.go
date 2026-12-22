package consumer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

type fakeStore struct {
	seen map[string]bool
	err  error
	last store.Event
	// unpublish
	closeErr   error
	closed     []string
	releasedAt time.Time
}

func (f *fakeStore) CloseEvent(_ context.Context, eventID string, _ time.Time) error {
	if f.closeErr != nil {
		return f.closeErr
	}
	f.closed = append(f.closed, eventID)
	return nil
}

func (f *fakeStore) ReleaseEventHolds(_ context.Context, _, id, _ string, now time.Time) (bool, int, error) {
	if f.err != nil {
		return false, 0, f.err
	}
	f.releasedAt = now
	if f.seen[id] {
		return true, 0, nil
	}
	f.seen[id] = true
	return false, 1, nil
}

func (f *fakeStore) Materialize(_ context.Context, _ string, id string, ev store.Event) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	f.last = ev
	if f.seen[id] {
		return true, nil
	}
	f.seen[id] = true
	return false, nil
}

func example(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "events", "examples", "catalog.event.published.v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestProcess(t *testing.T) {
	fs := &fakeStore{seen: map[string]bool{}}
	p := Processor{Store: fs, Consumer: "inventory"}
	ctx := context.Background()

	first := p.Process(ctx, example(t))
	if first.Outcome != Ack || first.Duplicate || first.MessageID == "" {
		t.Fatalf("first: %+v", first)
	}
	if len(fs.last.Seats) != 30 || fs.last.Capacity != 30 {
		t.Fatalf("materialised %d seats, capacity %d", len(fs.last.Seats), fs.last.Capacity)
	}
	if again := p.Process(ctx, example(t)); again.Outcome != Ack || !again.Duplicate {
		t.Fatalf("redelivery must ack as duplicate: %+v", again)
	}
}

func TestProcessPoisonAndRetry(t *testing.T) {
	ctx := context.Background()
	p := Processor{Store: &fakeStore{seen: map[string]bool{}}, Consumer: "inventory"}
	for name, body := range map[string][]byte{
		"not json":         []byte("{nope"),
		"capacity drift":   []byte(strings.Replace(string(example(t)), `"capacity": 30`, `"capacity": 99`, 1)),
		"unknown envelope": []byte(strings.Replace(string(example(t)), `"source": "/catalog"`, `"source": "/evil"`, 1)),
	} {
		if r := p.Process(ctx, body); r.Outcome != Poison {
			t.Errorf("%s: %+v, want poison", name, r)
		}
	}

	down := Processor{Store: &fakeStore{err: errors.New("connection refused")}, Consumer: "inventory"}
	if r := down.Process(ctx, example(t)); r.Outcome != Retry || r.Err == nil {
		t.Fatalf("database down must retry, not poison: %+v", r)
	}
}

// A v2 event's purchase limit reaches the store; a v1 event has none.
func TestProcessCarriesLimits(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "events", "examples", "catalog.event.published.v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeStore{seen: map[string]bool{}}
	p := Processor{Store: fs, Consumer: "inventory"}
	if r := p.Process(context.Background(), b); r.Outcome != Ack {
		t.Fatalf("v2: %+v", r)
	}
	if l := fs.last.Limits; l == nil || l.MaxPerOrder == nil || *l.MaxPerOrder != 6 || l.OnePerAccount != nil {
		t.Fatalf("limits: %+v", fs.last.Limits)
	}
	one := strings.Replace(string(b), `"limits": { "maxPerOrder": 6 }`, `"limits": { "onePerAccount": true }`, 1)
	fs.seen = map[string]bool{}
	if r := p.Process(context.Background(), []byte(one)); r.Outcome != Ack {
		t.Fatalf("one per account: %+v", r)
	}
	if l := fs.last.Limits; l == nil || l.OnePerAccount == nil || !*l.OnePerAccount || l.MaxPerOrder != nil {
		t.Fatalf("limits: %+v", fs.last.Limits)
	}
	if p.Process(context.Background(), example(t)); fs.last.Limits != nil {
		t.Fatalf("v1 has no limits: %+v", fs.last.Limits)
	}
}

func closingExample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "events", "examples", name+".v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An unpublish and a cancel close the event the same way (C22, C23).
func TestProcessClosesAnEvent(t *testing.T) {
	for _, name := range []string{"catalog.event.unpublished", "catalog.event.cancelled"} {
		t.Run(name, func(t *testing.T) { processCloses(t, closingExample(t, name)) })
	}
}

func processCloses(t *testing.T, example []byte) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 15, 0, 1, 0, time.UTC)
	fs := &fakeStore{seen: map[string]bool{}}
	p := Processor{Store: fs, Consumer: "inventory", Now: func() time.Time { return now }}

	first := p.Process(ctx, example)
	if first.Outcome != Ack || first.Duplicate {
		t.Fatalf("first: %+v", first)
	}
	if len(fs.closed) != 1 || fs.closed[0] != "e0000000-0000-4000-8000-000000000001" || !fs.releasedAt.Equal(now) {
		t.Fatalf("closed %v, released at %v", fs.closed, fs.releasedAt)
	}
	// A redelivery closes again (a no-op in the store) and acks as a duplicate.
	if again := p.Process(ctx, example); again.Outcome != Ack || !again.Duplicate {
		t.Fatalf("redelivery: %+v", again)
	}

	// The publish has not arrived yet: retry, never dead-letter at once.
	early := Processor{Store: &fakeStore{seen: map[string]bool{}, closeErr: store.ErrUnknownEvent}, Consumer: "inventory"}
	if res := early.Process(ctx, example); res.Outcome != Retry || !errors.Is(res.Err, store.ErrUnknownEvent) {
		t.Fatalf("unknown event: %+v", res)
	}
	bad := strings.Replace(string(example), `"version": 3`, `"version": 1`, 1)
	if res := p.Process(ctx, []byte(bad)); res.Outcome != Poison {
		t.Fatalf("an invalid message must be poison: %+v", res)
	}
	if res := p.Process(ctx, []byte("not json")); res.Outcome != Poison {
		t.Fatalf("not JSON must be poison: %+v", res)
	}
}
