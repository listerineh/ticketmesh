package consumer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/listerineh/ticketmesh/reporting/internal/store"
	"github.com/listerineh/ticketmesh/reporting/internal/storetest"
)

// Needs real NATS (JetStream) and Postgres. CI sets both URLs and fails the job if this skips.
func TestEveryStreamReachesTheLog(t *testing.T) {
	natsURL := os.Getenv("REPORTING_TEST_NATS_URL")
	if natsURL == "" {
		t.Skip("REPORTING_TEST_NATS_URL not set")
	}
	pool := storetest.Pool(t, "reporting_consumer")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	nc, err := nats.Connect(natsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	// What the producers declare.
	for name, subjects := range map[string]string{CatalogStream: "catalog.>", OrdersStream: "orders.>", PaymentsStream: "payments.>", DLQStream: "dlq.>"} {
		if err := js.DeleteStream(ctx, name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Fatal(err)
		}
		if name == DLQStream {
			continue // the consumers' own
		}
		if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: name, Subjects: []string{subjects}}); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(subject string, body []byte) {
		t.Helper()
		if _, err := js.Publish(ctx, subject, body); err != nil {
			t.Fatal(err)
		}
	}
	// Sent before reporting first starts: it reads the streams from their start. The paid order
	// comes twice, one message is not reporting's, and one is broken.
	paid := example(t, "orders.order.paid.v1.json")
	publish("catalog.event.published", example(t, "catalog.event.published.v2.json"))
	publish("orders.order.paid", paid)
	publish("orders.order.paid", paid)
	publish("orders.order.placed", example(t, "orders.order.placed.v1.json"))
	publish("orders.order.paid", []byte(strings.Replace(string(paid), `"/orders"`, `"/elsewhere"`, 1)))
	publish("orders.refund.requested", example(t, "orders.refund.requested.v1.json"))
	publish("orders.order.refunded", example(t, "orders.order.refunded.v1.json"))
	for _, s := range []string{"failed", "attempt_refused", "refund_failed", "refunded"} {
		publish("payments.payment."+s, example(t, "payments.payment."+s+".v1.json"))
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, len(Sources))
	var runners []*Runner
	for _, src := range Sources {
		r := &Runner{JS: js, Source: src, Processor: Processor{Store: store.New(pool)}, Logger: slog.New(slog.DiscardHandler)}
		runners = append(runners, r)
		go func() { done <- r.Run(runCtx) }()
	}

	const parkedSubject = "dlq.reporting-orders.orders.order.paid"
	deadline := time.Now().Add(20 * time.Second)
	for {
		var logged int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM messages`).Scan(&logged); err != nil {
			t.Fatal(err)
		}
		var parked *jetstream.RawStreamMsg
		if dlq, err := js.Stream(ctx, DLQStream); err == nil {
			parked, _ = dlq.GetLastMsgForSubject(ctx, parkedSubject)
		}
		if logged == 8 && parked != nil {
			if !strings.Contains(parked.Header.Get("Ticketmesh-Error"), "/elsewhere") {
				t.Errorf("the dead letter lacks its reason: %v", parked.Header)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("logged %d messages, want 8; dead letter: %v", logged, parked != nil)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var paidAt, refundedAt, askedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT paid_at, refunded_at, refund_asked_at FROM orders`).Scan(&paidAt, &refundedAt, &askedAt); err != nil {
		t.Fatal(err)
	}
	if paidAt == nil || refundedAt == nil || askedAt == nil {
		t.Errorf("the order has paid %v, refunded %v, asked %v", paidAt, refundedAt, askedAt)
	}
	stop()
	for range runners {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for _, r := range runners {
		if r.Running() {
			t.Errorf("%s still running", r.Source.Durable)
		}
	}
}
