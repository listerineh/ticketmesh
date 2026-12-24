package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
	"github.com/listerineh/ticketmesh/reporting/internal/storetest"
)

const (
	business = "c0000000-0000-4000-8000-000000000001"
	event    = "e0000000-0000-4000-8000-000000000001"
	paidOnly = "a0000000-0000-4000-8000-000000000001"
	refunded = "a0000000-0000-4000-8000-000000000002"
	// neverPaid was charged as its event was cancelled: paid back without ever being paid.
	neverPaid = "a0000000-0000-4000-8000-000000000003"
	// unfinished asked for a refund that has not come.
	unfinished = "a0000000-0000-4000-8000-000000000004"
	// tookBack was refunded, and then its refund failed.
	tookBack = "a0000000-0000-4000-8000-000000000005"
	// madeAgain is the same, and a person made another refund.
	madeAgain = "a0000000-0000-4000-8000-000000000006"
)

var t0 = time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)

// message builds and decodes one, n minutes after t0. Its id is its number.
func message(t *testing.T, n int, typ, source, subject string, data map[string]any) events.Message {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"specversion": "1.0", "id": fmt.Sprintf("d0000000-0000-4000-8000-%012d", n), "type": typ, "source": source,
		"subject": subject, "time": t0.Add(time.Duration(n) * time.Minute), "data": data,
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := events.Decode(body)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func published(t *testing.T, n, seats, price int) events.Message {
	return message(t, n, events.PublishedV2, "/catalog", event, map[string]any{
		"eventId": event, "businessId": business, "currency": "USD",
		"seatMap": map[string]any{"blocks": []any{
			map[string]any{"kind": "seated", "id": "platea", "priceCents": price, "rows": []any{map[string]any{"label": "A", "seats": seats}}},
			map[string]any{"kind": "standing", "id": "pista", "priceCents": 1500, "capacity": 100},
		}},
	})
}

func order(t *testing.T, n int, typ, id string, cents int, seats ...string) events.Message {
	return message(t, n, typ, "/orders", id, map[string]any{
		"orderId": id, "buyerId": "somebody", "eventId": event, "seatIds": seats, "totalCents": cents, "currency": "USD",
		"zones": []any{map[string]any{"zoneId": "pista", "quantity": 2, "priceCents": 1500}},
	})
}

func refundAsked(t *testing.T, n int, id string, cents int) events.Message {
	return message(t, n, events.RefundRequested, "/orders", id, map[string]any{
		"orderId": id, "paymentId": id, "amountCents": cents, "currency": "USD", "reason": "event_cancelled",
	})
}

// payment is what payments says of an order's payment.
func payment(t *testing.T, n int, typ, id string) events.Message {
	return message(t, n, typ, "/payments", id, map[string]any{
		"orderId": id, "paymentId": id, "amountCents": 6500, "currency": "USD", "reason": "declined",
	})
}

// history is a published and republished event, six orders, a declined token and two cards refused
// on the provider's page.
func history(t *testing.T) []events.Message {
	return []events.Message{
		published(t, 1, 10, 3500),
		order(t, 2, events.Paid, paidOnly, 6500, "platea-A-1"),
		order(t, 3, events.Paid, refunded, 10000, "platea-A-2", "platea-A-3"),
		order(t, 4, events.Paid, unfinished, 6500, "platea-A-4"),
		published(t, 5, 12, 9900),
		refundAsked(t, 6, refunded, 10000),
		refundAsked(t, 7, unfinished, 6500),
		refundAsked(t, 8, neverPaid, 6500),
		order(t, 9, events.Refunded, refunded, 10000, "platea-A-2", "platea-A-3"),
		order(t, 10, events.Refunded, neverPaid, 6500, "platea-A-5"),
		message(t, 11, events.PaymentFailed, "/payments", paidOnly, map[string]any{
			"orderId": paidOnly, "paymentId": "f0000000-0000-4000-8000-000000000001", "amountCents": 6500, "currency": "USD", "reason": "declined",
		}),
		refundAsked(t, 12, tookBack, 6500),
		payment(t, 13, events.PaymentRefunded, tookBack),
		order(t, 13+20, events.Refunded, tookBack, 6500, "platea-A-6"),
		payment(t, 14, events.RefundFailed, tookBack),
		refundAsked(t, 15, madeAgain, 6500),
		payment(t, 16, events.PaymentRefunded, madeAgain),
		order(t, 17, events.Refunded, madeAgain, 6500, "platea-A-7"),
		payment(t, 18, events.RefundFailed, madeAgain),
		payment(t, 19, events.PaymentRefunded, madeAgain),
		payment(t, 20, events.AttemptRefused, paidOnly),
		payment(t, 21, events.AttemptRefused, paidOnly), // the same page, another card
	}
}

func record(t *testing.T, s *store.Store, messages []events.Message) (duplicates int) {
	t.Helper()
	for _, m := range messages {
		duplicate, err := s.Record(context.Background(), m)
		if err != nil {
			t.Fatalf("%s %s: %v", m.Type, m.ID, err)
		}
		if duplicate {
			duplicates++
		}
	}
	return duplicates
}

// numbers is every row of the numbers, as text, to compare two ways of counting.
func numbers(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var all []string
	for table, key := range map[string]string{"events": "event_id", "event_blocks": "event_id, block_id", "orders": "order_id", "failed_payments": "payment_id", "refused_attempts": "message_id"} {
		var rows string
		if err := pool.QueryRow(context.Background(), "SELECT coalesce(string_agg(to_jsonb(x)::text, E'\\n' ORDER BY "+key+"), '') FROM "+table+" x").Scan(&rows); err != nil {
			t.Fatal(err)
		}
		all = append(all, table+"\n"+rows)
	}
	slices.Sort(all)
	return strings.Join(all, "\n")
}

func TestMigrateTwiceAppliesNothingTheSecondTime(t *testing.T) {
	pool := storetest.Pool(t, "reporting_store")
	if n, err := store.Migrate(context.Background(), pool); err != nil || n != 0 {
		t.Fatalf("second migrate: %d, %v", n, err)
	}
}

func TestTheNumbersAreTheMessages(t *testing.T) {
	pool := storetest.Pool(t, "reporting_store")
	all := history(t)
	record(t, store.New(pool), all)

	// The same sums, counted here from the messages alone.
	paid, back := map[string]int64{}, map[string]int64{}
	for _, m := range all {
		p, _ := m.Payload()
		switch m.Type {
		case events.Paid:
			paid[m.Subject] = p.(events.Order).TotalCents
		case events.Refunded:
			back[m.Subject] = p.(events.Order).TotalCents
		}
	}
	var wantPaid, wantBack int64
	for id := range maps.Keys(paid) {
		wantPaid += paid[id]
		wantBack += back[id] // a refund whose sale never was counts for nothing
	}
	var gotPaid, gotBack int64
	if err := pool.QueryRow(context.Background(), `
		SELECT sum(total_cents) FILTER (WHERE paid_at IS NOT NULL),
		       sum(total_cents) FILTER (WHERE paid_at IS NOT NULL AND refunded_at IS NOT NULL) FROM orders`).Scan(&gotPaid, &gotBack); err != nil {
		t.Fatal(err)
	}
	if gotPaid != wantPaid || gotBack != wantBack || wantPaid != 23000 || wantBack != 10000 {
		t.Fatalf("paid %d back %d, want %d and %d", gotPaid, gotBack, wantPaid, wantBack)
	}

	// The republish added two seats and kept the first price.
	var price, capacity int
	if err := pool.QueryRow(context.Background(), `SELECT price_cents, capacity FROM event_blocks WHERE block_id = 'platea'`).Scan(&price, &capacity); err != nil {
		t.Fatal(err)
	}
	if price != 3500 || capacity != 12 {
		t.Fatalf("platea at %d with %d seats", price, capacity)
	}
	var waiting string
	if err := pool.QueryRow(context.Background(), `SELECT order_id::text FROM orders WHERE refund_asked_at IS NOT NULL AND refunded_at IS NULL`).Scan(&waiting); err != nil || waiting != unfinished {
		t.Fatalf("unfinished refund: %s, %v", waiting, err)
	}
	var buyers int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM messages WHERE data::text LIKE '%somebody%'`).Scan(&buyers); err != nil || buyers != 0 {
		t.Fatalf("%d messages name their buyer, %v", buyers, err)
	}
}

func TestEachMessageTwiceCountsOnce(t *testing.T) {
	pool := storetest.Pool(t, "reporting_store")
	s, all := store.New(pool), history(t)
	record(t, s, all)
	once := numbers(t, pool)
	if n := record(t, s, all); n != len(all) {
		t.Fatalf("%d of %d seen as duplicates", n, len(all))
	}
	if twice := numbers(t, pool); twice != once {
		t.Fatalf("once\n%s\ntwice\n%s", once, twice)
	}
}

func TestAnyOrderLeavesTheSameNumbers(t *testing.T) {
	pool := storetest.Pool(t, "reporting_store")
	all := history(t)
	record(t, store.New(pool), all)
	want := numbers(t, pool)

	orders := map[string][]events.Message{"backwards": slices.Clone(all)} // each refund before its sale
	slices.Reverse(orders["backwards"])
	for seed := range uint64(8) {
		shuffled := slices.Clone(all)
		rand.New(rand.NewPCG(seed, 0)).Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		orders[fmt.Sprintf("seed %d", seed)] = shuffled
	}
	for name, messages := range orders {
		pool := storetest.Pool(t, "reporting_store")
		record(t, store.New(pool), messages)
		if got := numbers(t, pool); got != want {
			t.Fatalf("%s\n%s\nwant\n%s", name, got, want)
		}
	}
}

func TestARebuildEqualsTheCount(t *testing.T) {
	pool := storetest.Pool(t, "reporting_store")
	ctx, s, all := context.Background(), store.New(pool), history(t)
	// More than two of Rebuild's pages.
	for n := range 1100 {
		all = append(all, order(t, 100+n, events.Paid, fmt.Sprintf("b0000000-0000-4000-8000-%012d", n), 3000+n))
	}
	record(t, s, all)
	want := numbers(t, pool)

	// Damage of each kind: a wrong amount, a lost row, a row from nowhere.
	for _, q := range []string{
		`UPDATE orders SET total_cents = 1`, `DELETE FROM event_blocks`, `DELETE FROM failed_payments`, `UPDATE orders SET refund_failed_at = NULL`, `INSERT INTO refused_attempts VALUES (gen_random_uuid(), now(), 'declined')`,
		`INSERT INTO events VALUES ('e0000000-0000-4000-8000-000000000009', NULL, 'USD', now())`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if numbers(t, pool) == want {
		t.Fatal("the damage did not show")
	}
	if n, err := s.Rebuild(ctx); err != nil || n != len(all) {
		t.Fatalf("rebuilt %d of %d, %v", n, len(all), err)
	}
	if got := numbers(t, pool); got != want {
		t.Fatal("the rebuild differs from the count")
	}
}

func TestMessagesAtTheSameTimeAndARebuildAmongThem(t *testing.T) {
	pool := storetest.Pool(t, "reporting_store")
	all := history(t)
	record(t, store.New(pool), all)
	want := numbers(t, pool)

	pool = storetest.Pool(t, "reporting_store")
	s := store.New(pool)
	var wg sync.WaitGroup
	for _, m := range slices.Concat(all, all) {
		wg.Go(func() {
			if _, err := s.Record(context.Background(), m); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Go(func() {
		if _, err := s.Rebuild(context.Background()); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	if got := numbers(t, pool); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
