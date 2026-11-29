package consumer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

type fakeStore struct {
	seen map[string]bool
	err  error
	last store.Event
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
