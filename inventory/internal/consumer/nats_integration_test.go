package consumer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

// Needs real NATS (JetStream) and Postgres. CI sets both URLs and fails the
// job if this test skips.
func TestEndToEndOverJetStream(t *testing.T) {
	natsURL, dbURL := os.Getenv("INVENTORY_TEST_NATS_URL"), os.Getenv("INVENTORY_TEST_DATABASE_URL")
	if natsURL == "" || dbURL == "" {
		t.Skip("INVENTORY_TEST_NATS_URL and INVENTORY_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS zones, seats, holds, event_inventory, inbox, schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}

	nc, err := nats.Connect(natsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{CatalogStream, DLQStream} {
		if err := js.DeleteStream(ctx, s); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Fatal(err)
		}
	}
	// What the catalog (producer) declares.
	stream, err := js.CreateStream(ctx, jetstream.StreamConfig{
		Name: CatalogStream, Subjects: []string{"catalog.>"}, Storage: jetstream.FileStorage, Duplicates: 2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	body := example(t)
	msgID := "0b8f5c1e-2f4a-4d7e-9c3b-6a1d2e3f4a5b"
	first, err := js.Publish(ctx, "catalog.event.published", body, jetstream.WithMsgID(msgID))
	if err != nil {
		t.Fatal(err)
	}
	second, err := js.Publish(ctx, "catalog.event.published", body, jetstream.WithMsgID(msgID))
	if err != nil {
		t.Fatal(err)
	}
	if first.Duplicate || !second.Duplicate {
		t.Fatalf("dedup: first.Duplicate=%v second.Duplicate=%v", first.Duplicate, second.Duplicate)
	}
	info, _ := stream.Info(ctx)
	if info.State.Msgs != 1 {
		t.Fatalf("stream holds %d messages after a duplicate publish, want 1", info.State.Msgs)
	}

	// A poison message must not block the good one, and must be parked.
	poison := strings.Replace(string(body), `"capacity": 30`, `"capacity": 99`, 1)
	poison = strings.Replace(poison, msgID, "11111111-2222-4333-8444-555555555555", 1)
	if _, err := js.Publish(ctx, "catalog.event.published", []byte(poison), jetstream.WithMsgID("poison-1")); err != nil {
		t.Fatal(err)
	}

	runner := &Runner{JS: js, Processor: Processor{Store: store.New(pool), Consumer: "inventory"}, Logger: slog.New(slog.DiscardHandler)}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runner.Run(runCtx) }()

	deadline := time.Now().Add(20 * time.Second)
	for {
		var seats int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM seats`).Scan(&seats)
		dlq, _ := js.Stream(ctx, DLQStream)
		var parked uint64
		if dlq != nil {
			if di, err := dlq.Info(ctx); err == nil {
				parked = di.State.Msgs
			}
		}
		if seats == 30 && parked == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("seats=%d dead-lettered=%d, want 30 and 1", seats, parked)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !runner.Running() {
		t.Error("runner not reporting Running while consuming")
	}

	dlq, err := js.Stream(ctx, DLQStream)
	if err != nil {
		t.Fatal(err)
	}
	dlqMsg, err := dlq.GetLastMsgForSubject(ctx, "dlq.inventory.catalog.event.published")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dlqMsg.Header.Get("Ticketmesh-Error"), "capacity 99") {
		t.Errorf("dead letter lacks the reason: %v", dlqMsg.Header)
	}

	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if runner.Running() {
		t.Error("still Running after shutdown")
	}
}
