package store

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
	"github.com/listerineh/ticketmesh/inventory/internal/seats"
)

// Runs against a real Postgres. CI sets INVENTORY_TEST_DATABASE_URL and
// fails the job if these tests skip.
func testStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("INVENTORY_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("INVENTORY_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS hold_zones, zones, seats, holds, event_inventory, inbox, schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return New(pool), pool
}

func event(id string) Event {
	m := events.SeatMap{Sections: []events.Section{
		{ID: "floor", PriceCents: 12000, Rows: []events.Row{{Label: "A", Seats: 10}, {Label: "B", Seats: 12}}},
		{ID: "balcony", PriceCents: 6000, Rows: []events.Row{{Label: "A", Seats: 8}}},
	}}
	return Event{ID: id, Capacity: 30, Currency: "USD", StartsAt: time.Unix(1_800_000_000, 0), Seats: seats.Expand(m)}
}

const evID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

func TestRedeliveryHasOneEffect(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()

	dup, err := s.Materialize(ctx, "inventory", "msg-1", event(evID))
	if err != nil || dup {
		t.Fatalf("first delivery: dup=%v err=%v", dup, err)
	}
	dup, err = s.Materialize(ctx, "inventory", "msg-1", event(evID))
	if err != nil || !dup {
		t.Fatalf("redelivery: dup=%v err=%v, want duplicate", dup, err)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM seats WHERE event_id = $1`, evID).Scan(&n)
	if n != 30 {
		t.Fatalf("%d seats after two deliveries, want 30", n)
	}
}

func TestConcurrentDuplicateDeliveries(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	var mu sync.Mutex
	applied, duplicates := 0, 0
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dup, err := s.Materialize(ctx, "inventory", "msg-race", event(evID))
			if err != nil {
				t.Errorf("materialize: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if dup {
				duplicates++
			} else {
				applied++
			}
		}()
	}
	wg.Wait()
	if applied != 1 || duplicates != 9 {
		t.Fatalf("applied=%d duplicates=%d, want 1 and 9", applied, duplicates)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM seats WHERE event_id = $1`, evID).Scan(&n)
	if n != 30 {
		t.Fatalf("%d seats, want 30", n)
	}
}

func TestSameEventUnderAnotherMessageIDStaysIdempotent(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	for _, id := range []string{"msg-a", "msg-b"} {
		if _, err := s.Materialize(ctx, "inventory", id, event(evID)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM seats WHERE event_id = $1`, evID).Scan(&n)
	if n != 30 {
		t.Fatalf("%d seats, want 30", n)
	}
}

func TestSummary(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	if _, err := s.Summary(ctx, evID, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before materialisation: %v", err)
	}
	if _, err := s.Materialize(ctx, "inventory", "msg-1", event(evID)); err != nil {
		t.Fatal(err)
	}
	sum, err := s.Summary(ctx, evID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if sum.Capacity != 30 || sum.Total != 30 || sum.Available != 30 || len(sum.Sections) != 2 {
		t.Fatalf("summary %+v", sum)
	}
	if sum.Sections[0].Section != "balcony" || sum.Sections[0].Total != 8 || sum.Sections[1].Total != 22 {
		t.Fatalf("sections %+v", sum.Sections)
	}
}

// Phase 12: a v2 layout materialises seats (removed ones skipped) and
// standing zones, and Availability reports both with a version that moves.
func TestAvailabilityWithLayoutV2(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	const id = "9b2f6c1e-7a3d-4e5f-8c9b-0a1d2e3f4b5c"
	m := events.SeatMap{Blocks: []events.Block{
		{Kind: "seated", ID: "platea", PriceCents: 3500, Rows: []events.Row{{Label: "A", Seats: 4, Removed: []int{1}}}},
		{Kind: "standing", ID: "pista", PriceCents: 1500, Capacity: 120},
	}}
	ev := Event{ID: id, Capacity: 3 + 120, Currency: "USD", StartsAt: time.Unix(1_800_000_000, 0), Seats: seats.Expand(m), Zones: seats.Zones(m)}
	if _, err := s.Materialize(ctx, "inventory", "msg-v2", ev); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	before, err := s.Availability(ctx, id, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Seats) != 3 || before.Seats["platea-A-1"] != "" || before.Zones["pista"].Available != 120 {
		t.Fatalf("availability = %+v", before)
	}

	if _, _, err := s.PlaceHold(ctx, HoldRequest{
		EventID: id, BuyerID: "buyer-1", SeatIDs: []string{"platea-A-2"}, IdempotencyKey: "avail-v2-1", TTL: time.Minute,
	}, now); err != nil {
		t.Fatal(err)
	}
	held, _ := s.Availability(ctx, id, now)
	if held.Seats["platea-A-2"] != "held" || held.Version == before.Version {
		t.Fatalf("after a hold: %+v (version before %d)", held, before.Version)
	}
	// The hold lapses: the seat is available again before the sweeper runs,
	// and the version is back to what it was.
	lapsed, _ := s.Availability(ctx, id, now.Add(2*time.Minute))
	if lapsed.Seats["platea-A-2"] != "available" || lapsed.Version != before.Version {
		t.Fatalf("after expiry: %+v", lapsed)
	}

	if _, err := s.Availability(ctx, "00000000-0000-4000-8000-000000000000", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown event: %v", err)
	}
}
