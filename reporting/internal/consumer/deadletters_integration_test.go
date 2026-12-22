package consumer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/listerineh/ticketmesh/reporting/internal/store"
	"github.com/listerineh/ticketmesh/reporting/internal/storetest"
)

// Needs real NATS (JetStream) and Postgres, like TestEveryStreamReachesTheLog.
func TestADeadLetterIsSentAgainOnce(t *testing.T) {
	natsURL := os.Getenv("REPORTING_TEST_NATS_URL")
	if natsURL == "" {
		t.Skip("REPORTING_TEST_NATS_URL not set")
	}
	pool := storetest.Pool(t, "reporting_letters")
	st := store.New(pool)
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
	for _, name := range []string{OrdersStream, DLQStream} {
		if err := js.DeleteStream(ctx, name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Fatal(err)
		}
	}
	orders, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: OrdersStream, Subjects: []string{"orders.>"}})
	if err != nil {
		t.Fatal(err)
	}
	d := &DeadLetters{JS: js, Store: st, Logger: slog.New(slog.DiscardHandler)}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- d.Run(runCtx) }()

	const subject = "orders.refund.requested"
	body := example(t, "orders.refund.requested.v1.json")
	// park is what a consumer does with a message it gives up on: it copies the headers.
	park := func(h nats.Header) {
		t.Helper()
		out := nats.Header{errorHeader: {"provider unavailable"}, originalHeader: {subject}}
		for k, v := range h {
			if k != nats.MsgIdHdr {
				out[k] = v
			}
		}
		if _, err := js.PublishMsg(ctx, &nats.Msg{Subject: "dlq.payments-refunds." + subject, Data: body, Header: out}); err != nil {
			t.Fatal(err)
		}
	}
	listed := func(retries int) store.Problem {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			p, err := st.Problems(ctx, time.Now(), 10, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Items) == 1 && p.Items[0].Retries == retries {
				return p.Items[0]
			}
			if time.Now().After(deadline) {
				t.Fatalf("want one letter with %d retries, got %+v", retries, p.Items)
			}
		}
	}
	for deadline := time.Now().Add(20 * time.Second); !d.Running(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the consumer did not start")
		}
	}

	park(nats.Header{"traceparent": {"00-a-b-01"}})
	first := listed(0)
	admin := store.Actor{ID: "admin-1", Email: "admin@sample.test"}
	if _, err := st.Retry(ctx, time.Now(), first.ID, admin, "The provider is back", d.Resend); err != nil {
		t.Fatal(err)
	}
	sent, err := orders.GetLastMsgForSubject(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if string(sent.Data) != string(body) || sent.Header.Get("traceparent") != "00-a-b-01" || sent.Header.Get(retriesHeader) != "1" || sent.Header.Get(errorHeader) != "" {
		t.Errorf("sent %v %s", sent.Header, sent.Data)
	}
	if _, err := st.Retry(ctx, time.Now(), first.ID, admin, "Again", d.Resend); !errors.Is(err, store.ErrAlreadyRetried) {
		t.Errorf("a second retry: %v", err)
	}
	if info, err := orders.Info(ctx); err != nil || info.State.Msgs != 1 {
		t.Errorf("the subject has %+v, want the one message: %v", info, err)
	}

	// It fails again: a new letter, one retry later.
	park(sent.Header)
	second := listed(1)
	if second.ID == first.ID {
		t.Error("the same letter came back")
	}
	// The stream lost it, so there is nothing to send: nothing changes.
	dlq, err := js.Stream(ctx, DLQStream)
	if err != nil {
		t.Fatal(err)
	}
	if err := dlq.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Retry(ctx, time.Now(), second.ID, admin, "Too late", d.Resend); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a letter the stream lost: %v", err)
	}
	if rows, _, err := st.Retries(ctx, 10, nil); err != nil || len(rows) != 1 || rows[0].LetterID != first.ID {
		t.Errorf("audit: %+v %v", rows, err)
	}
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
