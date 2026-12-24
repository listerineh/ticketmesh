package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
	"github.com/listerineh/ticketmesh/reporting/internal/storetest"
)

var admin = store.Actor{ID: "admin-1", Email: "admin@sample.test"}

// letter is the n-th message of the DLQ stream, n minutes after t0.
func letter(n int, message, consumer string) store.DeadLetter {
	return store.DeadLetter{
		ID: fmt.Sprintf("f0000000-0000-4000-8000-%012d", n), Sequence: uint64(n), At: t0.Add(time.Duration(n) * time.Minute),
		MessageID: message, Subject: "orders.refund.requested", Consumer: consumer, Error: "down",
	}
}

func save(t *testing.T, s *store.Store, letters ...store.DeadLetter) {
	t.Helper()
	for _, l := range letters {
		if err := s.SaveDeadLetter(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
}

// listed is every problem's id at now, read limit at a time.
func listed(t *testing.T, s *store.Store, now time.Time, limit int) (ids []string) {
	t.Helper()
	var after *store.Cursor
	for {
		p, err := s.Problems(context.Background(), now, limit, after)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range p.Items {
			ids = append(ids, i.ID)
			after = &store.Cursor{At: i.At, ID: i.ID}
		}
		if !p.More {
			return ids
		}
		if len(ids) > 100 {
			t.Fatal("paging does not end")
		}
	}
}

func TestProblemsNewestFirstWithBothKinds(t *testing.T) {
	ctx := context.Background()
	s := store.New(storetest.Pool(t, "reporting_problems"))
	record(t, s, history(t)[:11]) // the unfinished refund was asked for at minute 7
	named := letter(9, "", "notifier")
	named.OrderID = unfinished
	save(t, s, letter(8, "", "notifier"), named, named, letter(7, "", "notifier")) // one read twice, one the same minute as the refund
	want := []string{named.ID, letter(8, "", "").ID, letter(7, "", "").ID, unfinished}
	late := t0.Add(17 * time.Minute)
	for limit := 1; limit <= 5; limit++ {
		if got := listed(t, s, late, limit); !slices.Equal(got, want) {
			t.Errorf("limit %d: %v, want %v", limit, got, want)
		}
	}
	if got := listed(t, s, late.Add(-time.Second), 10); slices.Contains(got, unfinished) {
		t.Error("a refund of less than 10 minutes is no problem yet")
	}
	p, err := s.Problems(ctx, late, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if i := p.Items[3]; i.Kind != store.RefundUnfinished || *i.OrderID != unfinished || *i.EventID != event || i.AmountCents != 6500 || i.Currency != "USD" || i.Cause != "event_cancelled" || !i.At.Equal(t0.Add(7*time.Minute)) {
		t.Errorf("the refund: %+v", i)
	}
	if i := p.Items[0]; i.Kind != store.DeadLetterKind || *i.OrderID != unfinished || i.EventID == nil || *i.EventID != event || i.Consumer != "notifier" || i.Error != "down" {
		t.Errorf("a letter takes its event from its order: %+v", i)
	}
	if p.Items[1].OrderID != nil || p.Items[1].EventID != nil {
		t.Errorf("a letter that names nothing: %+v", p.Items[1])
	}
	// A rebuild counts the log again and leaves the letters.
	if _, err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, s, late, 10); !slices.Equal(got, want) {
		t.Errorf("after a rebuild: %v, want %v", got, want)
	}
	if got := listed(t, s, t0.Add(store.LetterAge+8*time.Minute), 10); !slices.Equal(got, []string{named.ID, unfinished}) {
		t.Errorf("14 days later the stream has dropped two: %v", got)
	}
}

func TestFailedPaymentsOfTheLastSevenDaysInEcuador(t *testing.T) {
	s := store.New(storetest.Pool(t, "reporting_problems"))
	failed := func(n int, at time.Time, reason string) events.Message {
		m := message(t, n, events.PaymentFailed, "/payments", paidOnly, map[string]any{
			"orderId": paidOnly, "paymentId": fmt.Sprintf("f0000000-0000-4000-8000-%012d", n), "amountCents": 1, "currency": "USD", "reason": reason,
		})
		m.At = at
		return m
	}
	// Midnight in Ecuador is 05:00 UTC.
	midnight := func(d int) time.Time { return time.Date(2026, 12, d, 5, 0, 0, 0, time.UTC) }
	record(t, s, []events.Message{
		failed(1, midnight(16).Add(-time.Second), "declined"), // the 15th: too old
		failed(2, midnight(16), "declined"),
		failed(3, midnight(22), "invalid_token"),
		failed(4, midnight(22), "declined"),
		failed(5, midnight(23).Add(-time.Second), "declined"),
	})
	p, err := s.Problems(context.Background(), midnight(23).Add(-time.Second), 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.FailedPayments{{Day: "2026-12-22", Reason: "declined", Count: 2}, {Day: "2026-12-22", Reason: "invalid_token", Count: 1}, {Day: "2026-12-16", Reason: "declined", Count: 1}}
	if p.From != "2026-12-16" || p.To != "2026-12-22" || !slices.Equal(p.Failed, want) {
		t.Errorf("%s to %s: %+v", p.From, p.To, p.Failed)
	}
}

// A refund that failed is a problem at once, even after it was made, until another one is made.
func TestAFailedRefundIsAProblemUntilAnotherIsMade(t *testing.T) {
	const id = tookBack
	asked, made := refundAsked(t, 1, id, 6500), payment(t, 2, events.PaymentRefunded, id)
	told := order(t, 3, events.Refunded, id, 6500, "platea-A-6")
	failed, again := payment(t, 4, events.RefundFailed, id), payment(t, 5, events.PaymentRefunded, id)
	early, late := t0.Add(6*time.Minute), t0.Add(time.Hour)
	for name, c := range map[string]struct {
		messages    []events.Message
		early, late bool
	}{
		"made":                              {[]events.Message{asked, made, told}, false, false},
		"failed before it was made":         {[]events.Message{asked, failed}, true, true},
		"made, then failed":                 {[]events.Message{asked, made, told, failed}, true, true},
		"failed, then made again":           {[]events.Message{asked, failed, again, told}, false, false},
		"made, failed, then made again":     {[]events.Message{asked, made, told, failed, again}, false, false},
		"made again, but orders is silent":  {[]events.Message{asked, failed, again}, false, true},
		"failed, and its request is unread": {[]events.Message{failed}, false, false},
	} {
		backwards := slices.Clone(c.messages)
		slices.Reverse(backwards)
		for _, messages := range [][]events.Message{c.messages, backwards, slices.Concat(backwards, c.messages)} {
			s := store.New(storetest.Pool(t, "reporting_problems"))
			record(t, s, messages)
			for range 2 { // as counted, and as rebuilt
				if got := len(listed(t, s, early, 10)) == 1; got != c.early {
					t.Errorf("%s: a problem at minute 6: %v", name, got)
				}
				if got := len(listed(t, s, late, 10)) == 1; got != c.late {
					t.Errorf("%s: a problem an hour later: %v", name, got)
				}
				if _, err := s.Rebuild(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestEachRefusedCardCountsWithTheRefusedTokens(t *testing.T) {
	s := store.New(storetest.Pool(t, "reporting_problems"))
	all := history(t)
	record(t, s, slices.Concat(all, all))
	for range 2 {
		p, err := s.Problems(context.Background(), t0.Add(time.Hour), 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		// One token and two cards on one page, each message twice.
		if want := []store.FailedPayments{{Day: "2026-12-22", Reason: "declined", Count: 3}}; !slices.Equal(p.Failed, want) {
			t.Errorf("%+v, want %+v", p.Failed, want)
		}
		if _, err := s.Rebuild(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestARetryIsSentOnceWithItsAuditRow(t *testing.T) {
	ctx := context.Background()
	s := store.New(storetest.Pool(t, "reporting_problems"))
	record(t, s, history(t)[:11])
	const lost = "d1000000-0000-4000-8000-000000000001"
	l := letter(1, lost, "payments-refunds")
	l.OrderID = unfinished
	other := letter(2, lost, "reporting-orders")
	save(t, s, l, other)
	now := t0.Add(5 * time.Minute)

	// The bus is down: nothing is written, and the letter stays.
	down := errors.New("down")
	if _, err := s.Retry(ctx, now, l.ID, admin, "x", func(context.Context, store.DeadLetter) error { return down }); !errors.Is(err, down) {
		t.Fatalf("a failed send: %v", err)
	}
	if got := listed(t, s, now, 10); !slices.Contains(got, l.ID) {
		t.Fatalf("after a failed send: %v", got)
	}

	// Ten admins at once: one send, one row.
	var sent, refused atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			_, err := s.Retry(ctx, now, l.ID, admin, "The provider is back", func(_ context.Context, got store.DeadLetter) error {
				if got.Sequence != l.Sequence || !got.At.Equal(l.At) || got.Subject != l.Subject {
					t.Errorf("sent %+v", got)
				}
				sent.Add(1)
				return nil
			})
			if errors.Is(err, store.ErrAlreadyRetried) {
				refused.Add(1)
			} else if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if sent.Load() != 1 || refused.Load() != 9 {
		t.Errorf("sent %d, refused %d", sent.Load(), refused.Load())
	}
	rows, more, err := s.Retries(ctx, 10, nil)
	if err != nil || more || len(rows) != 1 {
		t.Fatalf("audit: %+v %v %v", rows, more, err)
	}
	if r := rows[0]; r.ID == "" || r.At.IsZero() || r.Actor != admin || r.LetterID != l.ID || r.Subject != l.Subject || r.Consumer != l.Consumer ||
		*r.OrderID != unfinished || *r.EventID != event || r.Reason != "The provider is back" {
		t.Errorf("audit row: %+v", r)
	}
	if got := listed(t, s, now, 10); !slices.Equal(got, []string{other.ID}) {
		t.Errorf("after the retry: %v", got)
	}

	// Both consumers got it and both failed again: only the new letters are listed.
	l2, other2 := letter(3, lost, "payments-refunds"), letter(4, lost, "reporting-orders")
	l2.Retries, other2.Retries = 1, 1
	save(t, s, l2, other2)
	if got := listed(t, s, now, 10); !slices.Equal(got, []string{other2.ID, l2.ID}) {
		t.Errorf("after both failed again: %v", got)
	}
	send := func(context.Context, store.DeadLetter) error { t.Error("sent"); return nil }
	for id, want := range map[string]error{
		other.ID: store.ErrAlreadyRetried, unfinished: store.ErrNotRetryable, paidOnly: store.ErrNotFound, letter(9, "", "").ID: store.ErrNotFound,
	} {
		if _, err := s.Retry(ctx, now, id, admin, "x", send); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", id, err, want)
		}
	}
	if _, err := s.Retry(ctx, t0.Add(store.LetterAge+3*time.Minute), l2.ID, admin, "x", send); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a letter the stream dropped: %v", err)
	}
}

func TestRetriesPageNewestFirst(t *testing.T) {
	ctx := context.Background()
	pool := storetest.Pool(t, "reporting_problems")
	s := store.New(pool)
	for n := 1; n <= 5; n++ {
		l := letter(n, "", "notifier")
		save(t, s, l)
		if _, err := s.Retry(ctx, t0.Add(10*time.Minute), l.ID, admin, fmt.Sprint(n), func(context.Context, store.DeadLetter) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	// Two of the same instant: the id breaks the tie.
	if _, err := pool.Exec(ctx, `UPDATE retries SET at = '2026-12-01T12:00:00Z' WHERE reason IN ('1', '2')`); err != nil {
		t.Fatal(err)
	}
	var reasons []string
	var after *store.Cursor
	for more := true; more; {
		var rows []store.Retry
		var err error
		if rows, more, err = s.Retries(ctx, 2, after); err != nil || len(rows) == 0 {
			t.Fatalf("page after %v: %v %v", after, rows, err)
		}
		for _, r := range rows {
			reasons = append(reasons, r.Reason)
			after = &store.Cursor{At: r.At, ID: r.ID}
		}
	}
	if len(reasons) != 5 || !slices.Equal(reasons[:3], []string{"5", "4", "3"}) || reasons[3] == reasons[4] {
		t.Errorf("pages: %v", reasons)
	}
}
