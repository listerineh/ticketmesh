package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"
)

// heard collects the changes a store passes on, by event.
type heard struct {
	mu      sync.Mutex
	changes []Change
}

func listen(s *Store) *heard {
	h := &heard{}
	s.OnChange(func(_ context.Context, c Change) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.changes = append(h.changes, c)
	})
	return h
}

func (h *heard) of(eventID string) []Change {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Change
	for _, c := range h.changes {
		if c.EventID == eventID {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b Change) int { return int(a.Seq - b.Seq) })
	return out
}

func seqs(cs []Change) []int64 {
	out := make([]int64, len(cs))
	for i, c := range cs {
		out[i] = c.Seq
	}
	return out
}

func TestConcurrentHoldsGetConsecutiveNumbers(t *testing.T) {
	s, _ := testStore(t)
	h := listen(s)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 20)

	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			if _, _, err := s.PlaceHold(ctx, req(ev, fmt.Sprintf("b%d", i), "k", id), t0); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	got := h.of(ev)
	want := make([]int64, 20)
	for i := range want {
		want[i] = int64(i + 1)
	}
	if !slices.Equal(seqs(got), want) {
		t.Fatalf("seqs %v, want 1..20 once each", seqs(got))
	}
	held := map[string]bool{}
	for _, c := range got {
		if len(c.Seats) != 1 || len(c.Zones) != 0 {
			t.Fatalf("change %d carries %v %v, want one seat", c.Seq, c.Seats, c.Zones)
		}
		for id, state := range c.Seats {
			if state != "held" || held[id] {
				t.Fatalf("change %d: %s %s", c.Seq, id, state)
			}
			held[id] = true
		}
	}

	// A hold that takes nothing changes nothing: no number, nothing heard.
	var ue *UnavailableError
	if _, _, err := s.PlaceHold(ctx, req(ev, "late", "k", ids[0]), t0); !errors.As(err, &ue) {
		t.Fatalf("err = %v", err)
	}
	av, err := s.Availability(ctx, ev, t0)
	if err != nil {
		t.Fatal(err)
	}
	if av.Seq != 20 || len(h.of(ev)) != 20 {
		t.Fatalf("after a refused hold: seq %d, %d changes", av.Seq, len(h.of(ev)))
	}
}

func TestEachPathPassesOnWhatItChanged(t *testing.T) {
	s, _ := testStore(t)
	h := listen(s)
	ctx := context.Background()
	ev := withMixed(t, s, 10)
	a1, a2, a3 := "platea-A-1", "platea-A-2", "platea-A-3"

	// Hold, then release: the seat and the zone, and back.
	first, _, err := s.PlaceHold(ctx, places(ev, "ana", "k1", 2, a1), t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseHold(ctx, first.ID, "ana", t0); err != nil {
		t.Fatal(err)
	}
	// Hold and pay: the payment sells the seat only (the places were taken).
	paid, _, err := s.PlaceHold(ctx, places(ev, "bo", "k1", 1, a2), t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmHold(ctx, paid.ID, t0); err != nil {
		t.Fatal(err)
	}
	// A hold that runs out, swept: the seat and its places come back.
	short := places(ev, "cy", "k1", 3, a3)
	short.TTL = time.Minute
	if _, _, err := s.PlaceHold(ctx, short, t0); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SweepExpired(ctx, t0.Add(2*time.Minute), 100); err != nil || n != 1 {
		t.Fatalf("swept %d, %v", n, err)
	}

	type step struct {
		seats map[string]string
		zones map[string]int
	}
	want := []step{
		{map[string]string{a1: "held"}, map[string]int{"pista": 8}},
		{map[string]string{a1: "available"}, map[string]int{"pista": 10}},
		{map[string]string{a2: "held"}, map[string]int{"pista": 9}},
		{map[string]string{a2: "sold"}, nil},
		{map[string]string{a3: "held"}, map[string]int{"pista": 6}},
		{map[string]string{a3: "available"}, map[string]int{"pista": 9}},
	}
	got := h.of(ev)
	if len(got) != len(want) {
		t.Fatalf("%d changes, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		c := got[i]
		if c.Seq != int64(i+1) || !maps.Equal(c.Seats, w.seats) || !maps.Equal(c.Zones, w.zones) {
			t.Errorf("change %d = seq %d %v %v, want %v %v", i+1, c.Seq, c.Seats, c.Zones, w.seats, w.zones)
		}
	}
}

func TestAvailabilityIsTheChangesUpToItsSeq(t *testing.T) {
	s, _ := testStore(t)
	h := listen(s)
	ctx := context.Background()
	ev := withMixed(t, s, 10)

	before, err := s.Availability(ctx, ev, t0)
	if err != nil {
		t.Fatal(err)
	}
	if before.Seq != 0 {
		t.Fatalf("a new event starts at seq %d", before.Seq)
	}
	hold, _, err := s.PlaceHold(ctx, places(ev, "ana", "k1", 4, "platea-A-1", "platea-A-4"), t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PlaceHold(ctx, places(ev, "bo", "k1", 1), t0); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmHold(ctx, hold.ID, t0); err != nil {
		t.Fatal(err)
	}

	// The state at seq 0 with every change applied in order is C2's state.
	seats := maps.Clone(before.Seats)
	zones := map[string]int{}
	for id, z := range before.Zones {
		zones[id] = z.Available
	}
	for _, c := range h.of(ev) {
		maps.Copy(seats, c.Seats)
		maps.Copy(zones, c.Zones)
	}
	after, err := s.Availability(ctx, ev, t0)
	if err != nil {
		t.Fatal(err)
	}
	if after.Seq != 3 {
		t.Fatalf("seq %d, want 3", after.Seq)
	}
	if !maps.Equal(seats, after.Seats) {
		t.Errorf("seats from changes %v, C2 %v", seats, after.Seats)
	}
	for id, z := range after.Zones {
		if zones[id] != z.Available {
			t.Errorf("zone %s: from changes %d, C2 %d", id, zones[id], z.Available)
		}
	}
}
