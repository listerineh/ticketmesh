package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
	"github.com/listerineh/ticketmesh/inventory/internal/seats"
)

// withLimit materialises withMixed's layout (four Platea seats, a Pista of
// 50 places) with a purchase limit.
func withLimit(t *testing.T, s *Store, l *Limits) (eventID string) {
	t.Helper()
	eventID = newUUID()
	m := events.SeatMap{Blocks: []events.Block{
		{Kind: "seated", ID: "platea", PriceCents: 3500, Rows: []events.Row{{Label: "A", Seats: 4}}},
		{Kind: "standing", ID: "pista", PriceCents: 1500, Capacity: 50},
	}}
	ev := Event{ID: eventID, Capacity: 54, Currency: "USD", StartsAt: t0, Seats: seats.Expand(m), Zones: seats.Zones(m), Limits: l}
	if _, err := s.Materialize(context.Background(), "inventory", "msg-"+eventID, ev); err != nil {
		t.Fatal(err)
	}
	return eventID
}

func onePerAccount() *Limits {
	yes := true
	return &Limits{OnePerAccount: &yes}
}

// TestOnePerAccountUnderConcurrency is d3's concurrency test: one account
// sends 20 holds at once, each with its own key, on a one-per-account event;
// exactly one wins.
func TestOnePerAccountUnderConcurrency(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev := withLimit(t, s, onePerAccount())

	const tries = 20
	var won, refused atomic.Int32
	var wg sync.WaitGroup
	for i := range tries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.PlaceHold(ctx, places(ev, "ana", fmt.Sprintf("key-%d", i), 1), t0)
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, ErrOnePerAccount):
				refused.Add(1)
			default:
				t.Errorf("try %d: unexpected %v", i, err)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 || refused.Load() != tries-1 {
		t.Fatalf("won=%d refused=%d, want 1 and %d", won.Load(), refused.Load(), tries-1)
	}
	if left := placesLeft(t, pool, ev); left != 49 {
		t.Fatalf("%d places left, want 49", left)
	}
	// Another account is not limited by Ana's.
	if _, _, err := s.PlaceHold(ctx, places(ev, "beto", "key-0", 1), t0); err != nil {
		t.Fatal(err)
	}
}

func TestOnePerAccountAfterReleaseConfirmAndLapse(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev := withLimit(t, s, onePerAccount())

	// More than one ticket is over the limit, and takes nothing.
	var over *LimitExceededError
	if _, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-two", 2), t0); !errors.As(err, &over) || over.Limit.OnePerAccount == nil {
		t.Fatalf("two places: %v", err)
	}
	if _, _, err := s.PlaceHold(ctx, req(ev, "ana", "key-seats", "platea-A-1", "platea-A-2"), t0); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("two seats: %v", err)
	}

	h, _, err := s.PlaceHold(ctx, req(ev, "ana", "key-1", "platea-A-1"), t0)
	if err != nil {
		t.Fatal(err)
	}
	// A replay is not a second hold.
	if again, replayed, err := s.PlaceHold(ctx, req(ev, "ana", "key-1", "platea-A-1"), t0); err != nil || !replayed || again.ID != h.ID {
		t.Fatalf("replay: %v %v", replayed, err)
	}
	// After a release the account may hold again.
	if err := s.ReleaseHold(ctx, h.ID, "ana", t0); err != nil {
		t.Fatal(err)
	}
	h, _, err = s.PlaceHold(ctx, places(ev, "ana", "key-2", 1), t0)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}

	// A hold that lapsed and was not swept yet does not stand in the way;
	// its place comes back once.
	later := t0.Add(11 * time.Minute)
	if _, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-3", 1), later); err != nil {
		t.Fatalf("after lapse: %v", err)
	}
	if left := placesLeft(t, pool, ev); left != 49 {
		t.Fatalf("%d places left, want 49", left)
	}
	if n, err := s.SweepExpired(ctx, later, 100); err != nil || n != 0 {
		t.Fatalf("the lapsed hold was swept again: %d %v", n, err)
	}
	if left := placesLeft(t, pool, ev); left != 49 {
		t.Fatalf("%d places left after the sweep, want 49", left)
	}
	if got, err := s.GetHold(ctx, h.ID, "ana", later); err != nil || got.Status != "expired" {
		t.Fatalf("lapsed hold: %+v %v", got, err)
	}

	// After paying, the account has its one ticket.
	cur, err := s.ActiveHolds(ctx, "ana", later)
	if err != nil || len(cur) != 1 {
		t.Fatalf("active: %+v %v", cur, err)
	}
	if err := s.ConfirmHold(ctx, cur[0].ID, later); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-4", 1), later); !errors.Is(err, ErrOnePerAccount) {
		t.Fatalf("after paying: %v", err)
	}
}

func TestMaxPerOrder(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	four := 4
	ev := withLimit(t, s, &Limits{MaxPerOrder: &four})

	// Seats and places count together: 2 + 3 is over 4, and takes nothing.
	var over *LimitExceededError
	if _, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-5", 3, "platea-A-1", "platea-A-2"), t0); !errors.As(err, &over) || over.Limit.MaxPerOrder == nil || *over.Limit.MaxPerOrder != 4 {
		t.Fatalf("five tickets: %v", err)
	}
	if left := placesLeft(t, pool, ev); left != 50 {
		t.Fatalf("%d places left, want 50", left)
	}
	if _, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-4", 2, "platea-A-1", "platea-A-2"), t0); err != nil {
		t.Fatalf("four tickets: %v", err)
	}
	// Per order, not per account: a second hold is fine.
	if _, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-again", 4), t0); err != nil {
		t.Fatalf("a second order: %v", err)
	}

	// No limit: the hold's own cap of 10 (checked by the API) is all.
	free := withLimit(t, s, nil)
	if _, _, err := s.PlaceHold(ctx, places(free, "ana", "key-10", 10), t0); err != nil {
		t.Fatalf("ten places, no limit: %v", err)
	}
}
