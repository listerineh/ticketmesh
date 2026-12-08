package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
	"github.com/listerineh/ticketmesh/inventory/internal/seats"
)

// withMixed materialises a layout v2 event: four seats in "platea" (3500
// each) and a standing zone "pista" (1500 a place) of the given capacity.
func withMixed(t *testing.T, s *Store, capacity int) (eventID string) {
	t.Helper()
	eventID = newUUID()
	m := events.SeatMap{Blocks: []events.Block{
		{Kind: "seated", ID: "platea", PriceCents: 3500, Rows: []events.Row{{Label: "A", Seats: 4}}},
		{Kind: "standing", ID: "pista", PriceCents: 1500, Capacity: capacity},
	}}
	ev := Event{ID: eventID, Capacity: 4 + capacity, Currency: "USD", StartsAt: t0, Seats: seats.Expand(m), Zones: seats.Zones(m)}
	if _, err := s.Materialize(context.Background(), "inventory", "msg-"+eventID, ev); err != nil {
		t.Fatal(err)
	}
	return eventID
}

func places(eventID, buyer, key string, quantity int, seatIDs ...string) HoldRequest {
	r := req(eventID, buyer, key, seatIDs...)
	r.Zones = []ZoneRequest{{ZoneID: "pista", Quantity: quantity}}
	return r
}

// placesLeft reads the counter, and checks it against the holds: capacity
// equals what is left plus every place in an active or confirmed hold.
func placesLeft(t *testing.T, pool *pgxpool.Pool, eventID string) int {
	t.Helper()
	ctx := context.Background()
	var left, capacity, inHolds int
	if err := pool.QueryRow(ctx,
		`SELECT available, capacity FROM zones WHERE event_id = $1 AND zone_id = 'pista'`, eventID).Scan(&left, &capacity); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT coalesce(sum(hz.quantity), 0) FROM hold_zones hz JOIN holds h ON h.id = hz.hold_id
		 WHERE hz.event_id = $1 AND hz.zone_id = 'pista' AND h.status IN ('held', 'confirmed')`, eventID).Scan(&inHolds); err != nil {
		t.Fatal(err)
	}
	if left+inHolds != capacity {
		t.Fatalf("pista: %d left + %d in holds != capacity %d", left, inHolds, capacity)
	}
	return left
}

// TestNoOversellOnAZone is B12's concurrency test: 200 buyers each ask for one
// place in a 50-place zone at once; exactly 50 get one.
func TestNoOversellOnAZone(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev := withMixed(t, s, 50)

	const buyers = 200
	var won, lost atomic.Int32
	var wg sync.WaitGroup
	for i := range buyers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := s.PlaceHold(ctx, places(ev, fmt.Sprintf("buyer-%d", i), "key-zone", 1), t0)
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, ErrZoneUnavailable):
				lost.Add(1)
			default:
				t.Errorf("buyer %d: unexpected %v", i, err)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 50 || lost.Load() != buyers-50 {
		t.Fatalf("won=%d lost=%d, want 50 and %d", won.Load(), lost.Load(), buyers-50)
	}
	if left := placesLeft(t, pool, ev); left != 0 {
		t.Fatalf("%d places left, want 0", left)
	}
}

func TestMixedHoldTakesSeatsAndPlacesAndReleasesBoth(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev := withMixed(t, s, 20)

	h, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-mixed", 3, "platea-A-1", "platea-A-2"), t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Seats) != 2 || len(h.Zones) != 1 || h.Zones[0].Quantity != 3 || h.Zones[0].PriceCents != 1500 {
		t.Fatalf("hold: %+v", h)
	}
	if h.TotalCents != 2*3500+3*1500 {
		t.Fatalf("total %d", h.TotalCents)
	}
	if left := placesLeft(t, pool, ev); left != 17 {
		t.Fatalf("%d places left, want 17", left)
	}

	// The same request again is a replay: no more places taken.
	again, replayed, err := s.PlaceHold(ctx, places(ev, "ana", "key-mixed", 3, "platea-A-2", "platea-A-1"), t0)
	if err != nil || !replayed || again.ID != h.ID || len(again.Zones) != 1 {
		t.Fatalf("replay: %+v %v %v", again, replayed, err)
	}
	// The same key for other places is a reuse.
	if _, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-mixed", 4, "platea-A-1", "platea-A-2"), t0); !errors.Is(err, ErrIdempotencyReuse) {
		t.Fatalf("reuse: %v", err)
	}

	got, err := s.GetHold(ctx, h.ID, "ana", t0)
	if err != nil || got.TotalCents != h.TotalCents || len(got.Zones) != 1 {
		t.Fatalf("get: %+v %v", got, err)
	}

	if err := s.ReleaseHold(ctx, h.ID, "ana", t0); err != nil {
		t.Fatal(err)
	}
	if left := placesLeft(t, pool, ev); left != 20 {
		t.Fatalf("%d places left after release, want 20", left)
	}
	// Released twice gives nothing back twice.
	if err := s.ReleaseHold(ctx, h.ID, "ana", t0); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("second release: %v", err)
	}
	if left := placesLeft(t, pool, ev); left != 20 {
		t.Fatalf("%d places left after a second release, want 20", left)
	}
	assertInvariants(t, pool, ev, t0)
}

func TestAZoneShortOfPlacesTakesNothing(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev := withMixed(t, s, 5)

	_, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-short", 6, "platea-A-1"), t0)
	var short *ZoneUnavailableError
	if !errors.As(err, &short) || len(short.Zones) != 1 || short.Zones[0] != (ZoneShort{ZoneID: "pista", Available: 5}) {
		t.Fatalf("got %v", err)
	}
	// All or nothing: the seat asked for with the places is still free.
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM seats WHERE event_id = $1 AND seat_id = 'platea-A-1'`, ev).Scan(&status); err != nil || status != "available" {
		t.Fatalf("seat %q %v", status, err)
	}
	if left := placesLeft(t, pool, ev); left != 5 {
		t.Fatalf("%d places left, want 5", left)
	}

	// A zone the event does not have has no places.
	r := req(ev, "ana", "key-unknown")
	r.Zones = []ZoneRequest{{ZoneID: "balcony", Quantity: 1}}
	if _, _, err := s.PlaceHold(ctx, r, t0); !errors.As(err, &short) || short.Zones[0] != (ZoneShort{ZoneID: "balcony", Available: 0}) {
		t.Fatalf("unknown zone: %v", err)
	}
}

func TestPlacesSoldOnConfirmAndBackOnExpiry(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	ev := withMixed(t, s, 10)

	sold, _, err := s.PlaceHold(ctx, places(ev, "ana", "key-sold", 3), t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmHold(ctx, sold.ID, t0); err != nil {
		t.Fatal(err)
	}
	if left := placesLeft(t, pool, ev); left != 7 {
		t.Fatalf("%d places left after a sale, want 7", left)
	}

	// A hold of places only that lapsed is never sold: confirming it
	// expires it and gives its places back.
	late, _, err := s.PlaceHold(ctx, places(ev, "bo", "key-late", 2), t0)
	if err != nil {
		t.Fatal(err)
	}
	after := t0.Add(11 * time.Minute)
	if err := s.ConfirmHold(ctx, late.ID, after); !errors.Is(err, ErrHoldExpired) {
		t.Fatalf("confirm after expiry: %v", err)
	}
	if left := placesLeft(t, pool, ev); left != 7 {
		t.Fatalf("%d places left after a lapsed confirm, want 7", left)
	}

	// The sweeper gives a lapsed hold's places back once.
	swept, _, err := s.PlaceHold(ctx, places(ev, "cy", "key-swept", 4), t0)
	if err != nil {
		t.Fatal(err)
	}
	if left := placesLeft(t, pool, ev); left != 3 {
		t.Fatalf("%d places left, want 3", left)
	}
	for range 2 {
		if _, err := s.SweepExpired(ctx, after, 100); err != nil {
			t.Fatal(err)
		}
	}
	if left := placesLeft(t, pool, ev); left != 7 {
		t.Fatalf("%d places left after sweeping, want 7", left)
	}
	if h, err := s.GetHold(ctx, swept.ID, "cy", after); err != nil || h.Status != "expired" {
		t.Fatalf("swept hold: %+v %v", h, err)
	}
}
