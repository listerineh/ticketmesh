package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
	"github.com/listerineh/ticketmesh/inventory/internal/seats"
)

var t0 = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

// withEvent materialises an event with n seats in one row ("main-A-1".."main-A-n").
func withEvent(t *testing.T, s *Store, n int) (eventID string, seatIDs []string) {
	t.Helper()
	eventID = newUUID()
	m := events.SeatMap{Sections: []events.Section{{ID: "main", PriceCents: 5000, Rows: []events.Row{{Label: "A", Seats: n}}}}}
	st := seats.Expand(m)
	if _, err := s.Materialize(context.Background(), "inventory", "msg-"+eventID, Event{ID: eventID, Capacity: n, Currency: "USD", StartsAt: t0, Seats: st}); err != nil {
		t.Fatal(err)
	}
	for _, x := range st {
		seatIDs = append(seatIDs, x.ID)
	}
	return eventID, seatIDs
}

func req(eventID, buyer, key string, seatIDs ...string) HoldRequest {
	return HoldRequest{EventID: eventID, BuyerID: buyer, SeatIDs: seatIDs, IdempotencyKey: key, TTL: 10 * time.Minute}
}

// assertInvariants checks the rules that must hold whatever happened:
// a held seat belongs to exactly one active hold that lists it, and no seat
// appears in two active holds.
func assertInvariants(t *testing.T, pool *pgxpool.Pool, eventID string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	var doubleBooked int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM (
		  SELECT seat FROM holds, unnest(seat_ids) AS seat
		  WHERE event_id = $1 AND status = 'held' AND expires_at > $2
		  GROUP BY seat HAVING count(*) > 1) d`, eventID, now).Scan(&doubleBooked); err != nil {
		t.Fatal(err)
	}
	if doubleBooked != 0 {
		t.Fatalf("%d seats are in more than one active hold", doubleBooked)
	}
	var orphan int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM seats s
		LEFT JOIN holds h ON h.id = s.hold_id
		WHERE s.event_id = $1 AND s.status = 'held'
		  AND (h.id IS NULL OR h.status <> 'held' OR NOT (s.seat_id = ANY(h.seat_ids)))`, eventID).Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	if orphan != 0 {
		t.Fatalf("%d held seats do not match an active hold", orphan)
	}
}

func TestHoldIsAllOrNothing(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 5)

	if _, _, err := s.PlaceHold(ctx, req(ev, "ana", "k1", ids[0], ids[1]), t0); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.PlaceHold(ctx, req(ev, "bo", "k1", ids[1], ids[2]), t0)
	var ue *UnavailableError
	if !errors.As(err, &ue) || len(ue.Seats) != 1 || ue.Seats[0] != ids[1] {
		t.Fatalf("overlapping hold: %v", err)
	}
	// ids[2] must not have been taken by the failed attempt.
	if _, _, err := s.PlaceHold(ctx, req(ev, "cy", "k1", ids[2]), t0); err != nil {
		t.Fatalf("seat touched by a failed hold is not free: %v", err)
	}
	assertInvariants(t, pool, ev, t0)
}

// TestNoOversellOnOneSeat is the headline guarantee: many buyers, one seat,
// exactly one hold.
func TestNoOversellOnOneSeat(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 1)

	const buyers = 200
	var won, lost atomic.Int32
	var wg sync.WaitGroup
	for i := range buyers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.PlaceHold(ctx, req(ev, fmt.Sprintf("buyer-%d", i), "k", ids[0]), t0)
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, ErrSeatsUnavailable):
				lost.Add(1)
			default:
				t.Errorf("buyer %d: unexpected %v", i, err)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 || lost.Load() != buyers-1 {
		t.Fatalf("won=%d lost=%d, want 1 and %d", won.Load(), lost.Load(), buyers-1)
	}
	assertInvariants(t, pool, ev, t0)
}

// TestNoOversellOverlappingSets: 50 buyers race for random overlapping sets
// of 3 seats out of 20. Lock ordering must prevent deadlocks, and no seat
// may end up in two holds.
func TestNoOversellOverlappingSets(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 20)

	var wg sync.WaitGroup
	var held atomic.Int32
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			perm := rand.Perm(len(ids))[:3]
			pick := []string{ids[perm[0]], ids[perm[1]], ids[perm[2]]}
			_, _, err := s.PlaceHold(ctx, req(ev, fmt.Sprintf("b-%d", i), "k", pick...), t0)
			if err == nil {
				held.Add(1)
			} else if !errors.Is(err, ErrSeatsUnavailable) {
				t.Errorf("buyer %d: %v (a deadlock would show here as 40P01)", i, err)
			}
		}()
	}
	wg.Wait()
	if held.Load() == 0 || held.Load() > 6 { // 20 seats / 3 per hold
		t.Fatalf("%d holds succeeded; must be between 1 and 6", held.Load())
	}
	sum, err := s.Summary(ctx, ev, t0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Held != int(held.Load())*3 || sum.Held+sum.Available != 20 {
		t.Fatalf("summary %+v with %d holds", sum, held.Load())
	}
	assertInvariants(t, pool, ev, t0)
}

func TestIdempotentRetry(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 3)

	first, replayed, err := s.PlaceHold(ctx, req(ev, "ana", "same-key", ids[0]), t0)
	if err != nil || replayed {
		t.Fatalf("first: %v replayed=%v", err, replayed)
	}
	if first.Currency != "USD" || first.TotalCents != 5000 || len(first.Seats) != 1 || first.Seats[0].PriceCents != 5000 {
		t.Fatalf("pricing: %+v", first)
	}
	again, replayed, err := s.PlaceHold(ctx, req(ev, "ana", "same-key", ids[0]), t0.Add(time.Second))
	if err != nil || !replayed || again.ID != first.ID || again.TotalCents != first.TotalCents {
		t.Fatalf("retry: %v replayed=%v %+v want %+v", err, replayed, again, first)
	}
	if _, _, err := s.PlaceHold(ctx, req(ev, "ana", "same-key", ids[1]), t0); !errors.Is(err, ErrIdempotencyReuse) {
		t.Fatalf("same key, different seats: %v", err)
	}
	// Another buyer may use the same key string: keys are per buyer.
	if _, replayed, err := s.PlaceHold(ctx, req(ev, "bo", "same-key", ids[2]), t0); err != nil || replayed {
		t.Fatalf("other buyer, same key: %v replayed=%v", err, replayed)
	}
}

func TestConcurrentRetriesWithOneKeyCreateOneHold(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 2)

	var wg sync.WaitGroup
	holdIDs := make(chan string, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, _, err := s.PlaceHold(ctx, req(ev, "ana", "double-click", ids[0], ids[1]), t0)
			if err != nil {
				t.Errorf("retry: %v", err)
				return
			}
			holdIDs <- h.ID
		}()
	}
	wg.Wait()
	close(holdIDs)
	seen := map[string]bool{}
	for id := range holdIDs {
		seen[id] = true
	}
	if len(seen) != 1 {
		t.Fatalf("10 concurrent retries produced %d holds, want 1", len(seen))
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM holds WHERE event_id = $1`, ev).Scan(&n)
	if n != 1 {
		t.Fatalf("%d hold rows, want 1", n)
	}
}

func TestExpiryReleaseConfirm(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 3)

	h1, _, _ := s.PlaceHold(ctx, req(ev, "ana", "k", ids[0]), t0)
	after := t0.Add(11 * time.Minute)

	// A lapsed hold's seat is available at once, before any sweep.
	h2, _, err := s.PlaceHold(ctx, req(ev, "bo", "k", ids[0]), after)
	if err != nil {
		t.Fatalf("lapsed seat not reclaimable: %v", err)
	}
	// The original holder must not be able to buy it anymore.
	if err := s.ConfirmHold(ctx, h1.ID, after); !errors.Is(err, ErrHoldExpired) {
		t.Fatalf("confirm of a lapsed hold that lost its seat: %v", err)
	}
	if got, _ := s.GetHold(ctx, h1.ID, "ana", after); got.Status != "expired" {
		t.Fatalf("h1 status %q", got.Status)
	}
	if err := s.ConfirmHold(ctx, h2.ID, after); err != nil {
		t.Fatalf("confirm active hold: %v", err)
	}
	if err := s.ConfirmHold(ctx, h2.ID, after); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("confirm twice: %v", err)
	}

	h3, _, _ := s.PlaceHold(ctx, req(ev, "cy", "k", ids[1]), after)
	if err := s.ReleaseHold(ctx, h3.ID, "someone-else", after); !errors.Is(err, ErrHoldNotFound) {
		t.Fatalf("release by non-owner: %v", err)
	}
	if err := s.ReleaseHold(ctx, h3.ID, "cy", after); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := s.ReleaseHold(ctx, h3.ID, "cy", after); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("release twice: %v", err)
	}

	sum, _ := s.Summary(ctx, ev, after)
	if sum.Sold != 1 || sum.Held != 0 || sum.Available != 2 {
		t.Fatalf("summary %+v", sum)
	}
	assertInvariants(t, pool, ev, after)
}

func TestSweepFreesExpiredHoldsOnly(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 3)

	old, _, _ := s.PlaceHold(ctx, req(ev, "ana", "k", ids[0]), t0)
	fresh, _, _ := s.PlaceHold(ctx, req(ev, "bo", "k", ids[1]), t0.Add(9*time.Minute))

	n, err := s.SweepExpired(ctx, t0.Add(10*time.Minute), 100)
	if err != nil || n != 1 {
		t.Fatalf("sweep: n=%d err=%v, want 1", n, err)
	}
	var status string
	_ = pool.QueryRow(ctx, `SELECT status FROM seats WHERE event_id = $1 AND seat_id = $2`, ev, ids[0]).Scan(&status)
	if status != "available" {
		t.Fatalf("expired hold's seat is %q", status)
	}
	if got, _ := s.GetHold(ctx, fresh.ID, "bo", t0.Add(10*time.Minute)); got.Status != "held" {
		t.Fatalf("fresh hold swept: %q", got.Status)
	}
	if got, _ := s.GetHold(ctx, old.ID, "ana", t0.Add(10*time.Minute)); got.Status != "expired" {
		t.Fatalf("old hold status %q", got.Status)
	}
	if n, _ := s.SweepExpired(ctx, t0.Add(10*time.Minute), 100); n != 0 {
		t.Fatalf("second sweep found %d", n)
	}
	assertInvariants(t, pool, ev, t0.Add(10*time.Minute))
}

// Phase 12 (TicketStudio's C6): a buyer's active holds, newest first; never
// someone else's, never an expired or released one.
func TestActiveHolds(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	ev, ids := withEvent(t, s, 5)
	place := func(buyer, key, seat string, ttl time.Duration, at time.Time) Hold {
		t.Helper()
		r := req(ev, buyer, key, seat)
		r.TTL = ttl
		h, _, err := s.PlaceHold(ctx, r, at)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	older := place("buyer-1", "key-active-01", ids[0], 10*time.Minute, t0)
	newer := place("buyer-1", "key-active-02", ids[1], 10*time.Minute, t0.Add(time.Second))
	released := place("buyer-1", "key-active-03", ids[2], 10*time.Minute, t0)
	if err := s.ReleaseHold(ctx, released.ID, "buyer-1", t0); err != nil {
		t.Fatal(err)
	}
	place("buyer-1", "key-active-04", ids[3], time.Second, t0) // lapses before the read
	place("buyer-2", "key-active-05", ids[4], 10*time.Minute, t0)

	got, err := s.ActiveHolds(ctx, "buyer-1", t0.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != newer.ID || got[1].ID != older.ID {
		t.Fatalf("active holds = %+v, want [newer, older]", got)
	}
	if got[0].Currency != "USD" || got[0].TotalCents != 5000 {
		t.Fatalf("pricing not filled: %+v", got[0])
	}
	none, err := s.ActiveHolds(ctx, "buyer-3", t0)
	if err != nil || len(none) != 0 {
		t.Fatalf("a buyer without holds got %+v, %v", none, err)
	}
}
