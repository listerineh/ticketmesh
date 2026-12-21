package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
	"github.com/listerineh/ticketmesh/inventory/internal/seats"
)

// C22 (F6 slice b): an unpublish closes the event, releases its open holds
// and keeps its sold seats; a later publish reopens the same seats.
func TestUnpublishClosesReleasesAndRepublishReopens(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	var mu sync.Mutex
	var freed []string
	s.OnChange(func(_ context.Context, c Change) {
		mu.Lock()
		defer mu.Unlock()
		for id, state := range c.Seats {
			if state == "available" {
				freed = append(freed, id)
			}
		}
	})
	eventID, ids := withEvent(t, s, 4)
	held, _, err := s.PlaceHold(ctx, req(eventID, "buyer-a", "k1", ids[0]), t0)
	if err != nil {
		t.Fatal(err)
	}
	sold, _, err := s.PlaceHold(ctx, req(eventID, "buyer-b", "k2", ids[1]), t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmHold(ctx, sold.ID, t0); err != nil {
		t.Fatal(err)
	}

	unpublishedAt := t0.Add(time.Minute)
	if err := s.CloseEvent(ctx, eventID, unpublishedAt); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PlaceHold(ctx, req(eventID, "buyer-c", "k3", ids[2]), t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a hold on a closed event: %v, want ErrNotFound", err)
	}
	dup, released, err := s.ReleaseEventHolds(ctx, "inventory", "unpub-1", eventID, t0.Add(time.Minute))
	if err != nil || dup || released != 1 {
		t.Fatalf("release: dup %v, released %d, %v", dup, released, err)
	}
	if dup, _, _ := s.ReleaseEventHolds(ctx, "inventory", "unpub-1", eventID, t0); !dup {
		t.Fatal("a redelivered unpublish must be a no-op")
	}
	if h, err := s.GetHold(ctx, held.ID, "buyer-a", t0.Add(time.Minute)); err != nil || h.Status != "released" {
		t.Fatalf("the open hold: %+v, %v", h, err)
	}
	mu.Lock()
	if len(freed) != 1 || freed[0] != ids[0] {
		t.Fatalf("the live channel heard %v freed, want [%s]", freed, ids[0])
	}
	mu.Unlock()
	assertSeats(t, s, eventID, map[string]string{ids[0]: "available", ids[1]: "sold", ids[2]: "available"})

	// A stale unpublish (older catalog time) changes nothing.
	if err := s.CloseEvent(ctx, eventID, t0); err != nil {
		t.Fatal(err)
	}

	// Republish, under a new message id: the sold seat stays sold, the event is on sale again.
	m := events.SeatMap{Sections: []events.Section{{ID: "main", PriceCents: 5000, Rows: []events.Row{{Label: "A", Seats: 4}}}}}
	if _, err := s.Materialize(ctx, "inventory", "repub-1", Event{ID: eventID, Capacity: 4, Currency: "USD", StartsAt: t0, Seats: seats.Expand(m), At: t0.Add(2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	assertSeats(t, s, eventID, map[string]string{ids[0]: "available", ids[1]: "sold"})
	if _, _, err := s.PlaceHold(ctx, req(eventID, "buyer-c", "k4", ids[2]), t0.Add(2*time.Minute)); err != nil {
		t.Fatalf("a hold after the republish: %v", err)
	}
	// The old unpublish, redelivered late under another id, neither closes it nor releases the new hold.
	if err := s.CloseEvent(ctx, eventID, unpublishedAt); err != nil {
		t.Fatal(err)
	}
	if _, released, err := s.ReleaseEventHolds(ctx, "inventory", "unpub-late", eventID, t0.Add(2*time.Minute)); err != nil || released != 0 {
		t.Fatalf("late unpublish released %d, %v", released, err)
	}
	assertInvariants(t, pool, eventID, t0.Add(2*time.Minute))

	if err := s.CloseEvent(ctx, newUUID(), t0); !errors.Is(err, ErrUnknownEvent) {
		t.Fatalf("unknown event: %v, want ErrUnknownEvent", err)
	}
}

func assertSeats(t *testing.T, s *Store, eventID string, want map[string]string) {
	t.Helper()
	a, err := s.Availability(context.Background(), eventID, t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for id, state := range want {
		if a.Seats[id] != state {
			t.Fatalf("seat %s is %q, want %q", id, a.Seats[id], state)
		}
	}
}
