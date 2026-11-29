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
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS seats, holds, event_inventory, inbox, schema_migrations`); err != nil {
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
