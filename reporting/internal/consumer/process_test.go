package consumer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
)

type fakeStore struct {
	seen map[string]bool
	err  error
}

func (f *fakeStore) Record(_ context.Context, m events.Message) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	duplicate := f.seen[m.ID]
	f.seen[m.ID] = true
	return duplicate, nil
}

func example(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "events", "examples", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAMessageIsKeptOnceAndABadOneIsPoison(t *testing.T) {
	ctx, body := context.Background(), example(t, "orders.order.paid.v1.json")
	p := Processor{Store: &fakeStore{seen: map[string]bool{}}}
	if res := p.Process(ctx, body); res.Outcome != Ack || res.Duplicate || res.MessageID == "" {
		t.Fatalf("first: %+v", res)
	}
	if res := p.Process(ctx, body); res.Outcome != Ack || !res.Duplicate {
		t.Fatalf("second: %+v", res)
	}
	bad := strings.Replace(string(body), `"/orders"`, `"/elsewhere"`, 1)
	if res := p.Process(ctx, []byte(bad)); res.Outcome != Poison || res.MessageID == "" {
		t.Fatalf("bad: %+v", res)
	}
	if res := (Processor{Store: &fakeStore{err: errors.New("down")}}).Process(ctx, body); res.Outcome != Retry {
		t.Fatalf("store down: %+v", res)
	}
}

// Every subject reporting asks NATS for is one it can decode, and the reverse.
func TestTheSourcesAreTheTypesItReads(t *testing.T) {
	var subjects []string
	for _, s := range Sources {
		subjects = append(subjects, s.Subjects...)
	}
	for _, typ := range []string{events.PublishedV1, events.PublishedV2, events.Paid, events.Refunded, events.RefundRequested, events.PaymentFailed, events.PaymentRefunded, events.RefundFailed, events.AttemptRefused} {
		subject := strings.TrimPrefix(typ[:strings.LastIndex(typ, ".")], "ticketmesh.")
		if !slices.Contains(subjects, subject) {
			t.Errorf("%s is read by no source", typ)
		}
	}
	if len(subjects) != 8 {
		t.Errorf("subjects = %v", subjects)
	}
}
