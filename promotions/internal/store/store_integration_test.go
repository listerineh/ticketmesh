package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Runs against a real Postgres. CI sets PROMOTIONS_TEST_DATABASE_URL and
// fails the job if these tests skip.
func testStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("PROMOTIONS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROMOTIONS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS referral_orders, referral_redemptions, referral_visits, referrals, published_events, schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return New(pool), pool
}

const (
	ev1  = "e0000000-0000-4000-8000-000000000001"
	ev2  = "e0000000-0000-4000-8000-000000000002"
	biz1 = "c0000000-0000-4000-8000-000000000001"
	biz2 = "c0000000-0000-4000-8000-000000000002"
	// slug1 and slug2 are ev1's and ev2's addresses.
	slug1 = "sample-night"
	slug2 = "sample-show"
)

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func referral(code, event string) Referral {
	limit := 50
	return Referral{Code: code, EventID: event, Label: "Radio Cuenca", Discount: &Discount{Kind: "percent", Percent: 20}, MaxTickets: &limit}
}

func TestMigrateTwiceAppliesNothingTheSecondTime(t *testing.T) {
	_, pool := testStore(t)
	n, err := Migrate(context.Background(), pool)
	if err != nil || n != 0 {
		t.Fatalf("second migrate: %d, %v", n, err)
	}
}

func TestCodesLiveOnlyOnTheirBusinesssPublishedEvents(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	if err := s.RecordPublished(ctx, ev1, biz1, slug1, "USD"); err != nil {
		t.Fatal(err)
	}
	// A redelivery, even one claiming another owner, changes nothing.
	if err := s.RecordPublished(ctx, ev1, biz2, slug1, "USD"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordPublished(ctx, ev2, biz2, slug2, "USD"); err != nil {
		t.Fatal(err)
	}

	created, err := s.Create(ctx, biz1, referral("RADIO-K7Q", ev1), t0)
	if err != nil {
		t.Fatal(err)
	}
	if !created.Active || created.Used || !created.CreatedAt.Equal(t0) || created.Discount.Percent != 20 || *created.MaxTickets != 50 {
		t.Fatalf("created %+v", created)
	}

	// Another business's event, an unknown one, and a taken code on an event
	// that is not the caller's: all not found, so nothing leaks.
	for name, c := range map[string]struct {
		business string
		r        Referral
	}{
		"another business's event":     {biz1, referral("OTHER", ev2)},
		"an unknown event":             {biz1, referral("OTHER", "e0000000-0000-4000-8000-000000000009")},
		"a taken code, not your event": {biz2, referral("RADIO-K7Q", ev1)},
	} {
		if _, err := s.Create(ctx, c.business, c.r, t0); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// A code is unique across the platform.
	if _, err := s.Create(ctx, biz2, referral("RADIO-K7Q", ev2), t0); !errors.Is(err, ErrCodeTaken) {
		t.Fatalf("taken code: err = %v", err)
	}
	if _, _, err := s.List(ctx, biz2, ev1, 10, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("list another business's event: %v", err)
	}
	if _, err := s.Update(ctx, biz2, ev1, "RADIO-K7Q", Patch{Active: Opt[bool]{Set: true}}, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("patch another business's code: %v", err)
	}
}

func TestPatchFreezesOnlyAUsedCodesDiscount(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	if _, err := s.Create(ctx, biz1, referral("RADIO-K7Q", ev1), t0); err != nil {
		t.Fatal(err)
	}
	later := t0.Add(time.Hour)
	fixed := &Discount{Kind: "fixed", AmountCents: 500}
	r, err := s.Update(ctx, biz1, ev1, "RADIO-K7Q", Patch{Discount: Opt[*Discount]{Set: true, Value: fixed}, MaxTickets: Opt[*int]{Set: true}}, later)
	if err != nil {
		t.Fatal(err)
	}
	if *r.Discount != *fixed || r.MaxTickets != nil || r.Label != "Radio Cuenca" || !r.UpdatedAt.Equal(later) || !r.CreatedAt.Equal(t0) {
		t.Fatalf("patched %+v", r)
	}

	// Slice c's orders will set this; the test sets it directly.
	if _, err := pool.Exec(ctx, `UPDATE referrals SET used = true WHERE code = 'RADIO-K7Q'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, biz1, ev1, "RADIO-K7Q", Patch{Discount: Opt[*Discount]{Set: true}}, later); !errors.Is(err, ErrUsed) {
		t.Fatalf("new discount on a used code: %v", err)
	}
	// The same discount again, the label, the cap and on or off still change.
	ten := 10
	r, err = s.Update(ctx, biz1, ev1, "RADIO-K7Q", Patch{
		Discount:   Opt[*Discount]{Set: true, Value: &Discount{Kind: "fixed", AmountCents: 500}},
		Label:      Opt[string]{Set: true, Value: "Radio"},
		MaxTickets: Opt[*int]{Set: true, Value: &ten},
		Active:     Opt[bool]{Set: true, Value: false},
	}, later)
	if err != nil {
		t.Fatal(err)
	}
	if r.Label != "Radio" || *r.MaxTickets != 10 || r.Active || !r.Used {
		t.Fatalf("patched used code %+v", r)
	}
}

func TestListIsNewestFirstAndPagesWithoutGapsOrRepeats(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	// Two codes share a timestamp: the code breaks the tie.
	for i, code := range []string{"AAAA", "BBBB", "CCCC", "DDDD", "EEEE"} {
		at := t0.Add(time.Duration(i/2) * time.Minute)
		if _, err := s.Create(ctx, biz1, referral(code, ev1), at); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	var after *Cursor
	for range 5 {
		page, more, err := s.List(ctx, biz1, ev1, 2, after)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page {
			got = append(got, r.Code)
		}
		if !more {
			break
		}
		last := page[len(page)-1]
		after = &Cursor{CreatedAt: last.CreatedAt, Code: last.Code}
	}
	want := []string{"EEEE", "DDDD", "CCCC", "BBBB", "AAAA"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	empty, more, err := s.List(ctx, biz1, ev1, 2, &Cursor{CreatedAt: t0.Add(-time.Hour), Code: "ZZZZ"})
	if err != nil || len(empty) != 0 || more {
		t.Fatalf("past the end: %v %v %v", empty, more, err)
	}
}

func TestAVisitLeadsToTheEventAndCountsOnceADay(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	if _, err := s.Create(ctx, biz1, referral("RADIO-K7Q", ev1), t0); err != nil {
		t.Fatal(err)
	}
	ana, ben := strings.Repeat("a", 64), strings.Repeat("b", 64)
	v, err := s.Visit(ctx, "RADIO-K7Q", ana, t0)
	if err != nil {
		t.Fatal(err)
	}
	want := Visit{Code: "RADIO-K7Q", Label: "Radio Cuenca", Active: true, EventID: ev1, EventSlug: slug1, Counted: true}
	if v != want {
		t.Fatalf("visit = %+v, want %+v", v, want)
	}
	for _, c := range []struct {
		who     string
		at      time.Time
		counted bool
	}{
		{ana, t0.Add(time.Hour), false},     // same UTC day
		{ben, t0.Add(time.Hour), true},      // another visitor
		{ana, t0.Add(14 * time.Hour), true}, // the next UTC day
	} {
		v, err := s.Visit(ctx, "RADIO-K7Q", c.who, c.at)
		if err != nil || v.Counted != c.counted {
			t.Fatalf("visit by %s at %s: counted %v, %v; want %v", c.who[:1], c.at, v.Counted, err, c.counted)
		}
	}
	if n, err := s.Visits(ctx, "RADIO-K7Q"); err != nil || n != 3 {
		t.Fatalf("visits = %d, %v; want 3", n, err)
	}
}

func TestAVisitToACodeThatIsOffLeadsOnButNeverCounts(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	if _, err := s.Create(ctx, biz1, referral("RADIO-K7Q", ev1), t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, biz1, ev1, "RADIO-K7Q", Patch{Active: Opt[bool]{Set: true, Value: false}}, t0); err != nil {
		t.Fatal(err)
	}
	v, err := s.Visit(ctx, "RADIO-K7Q", strings.Repeat("a", 64), t0)
	if err != nil || v.Active || v.Counted || v.EventSlug != slug1 {
		t.Fatalf("visit = %+v, %v", v, err)
	}
	if n, _ := s.Visits(ctx, "RADIO-K7Q"); n != 0 {
		t.Fatalf("visits = %d, want 0", n)
	}
}

func TestAVisitToAnUnknownCodeOrAnEventWithoutASlugIsNotFound(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	if _, err := s.Visit(ctx, "NOPE-123", strings.Repeat("a", 64), t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown code: %v, want ErrNotFound", err)
	}
	// An event recorded before slugs were kept: its codes lead nowhere yet.
	if _, err := pool.Exec(ctx, `INSERT INTO published_events (event_id, business_id) VALUES ($1, $2)`, ev2, biz2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, biz2, referral("OLD-EVENT", ev2), t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Visit(ctx, "OLD-EVENT", strings.Repeat("a", 64), t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no slug: %v, want ErrNotFound", err)
	}
	// Its message read again fills the slug in, and the owner stays.
	if err := s.RecordPublished(ctx, ev2, biz1, slug2, "USD"); err != nil {
		t.Fatal(err)
	}
	v, err := s.Visit(ctx, "OLD-EVENT", strings.Repeat("a", 64), t0)
	if err != nil || v.EventSlug != slug2 {
		t.Fatalf("after the redelivery: %+v, %v", v, err)
	}
	if _, _, err := s.List(ctx, biz2, ev2, 10, nil); err != nil {
		t.Fatalf("the owner changed: %v", err)
	}
}

func order(n int) string { return fmt.Sprintf("f0000000-0000-4000-8000-%012d", n) }

// A code on ev1 with a cap of max discounted tickets (nil: no cap).
func capped(t *testing.T, s *Store, code string, max *int) {
	t.Helper()
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	r := referral(code, ev1)
	r.MaxTickets = max
	if _, err := s.Create(ctx, biz1, r, t0); err != nil {
		t.Fatal(err)
	}
}

func TestARedemptionReservesAgainstTheCapAllOrNothing(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	three := 3
	capped(t, s, "RADIO-K7Q", &three)

	q, err := s.Quote(ctx, "RADIO-K7Q", ev1, 2)
	if err != nil || q.Discount == nil || q.CapReached || q.Label != "Radio Cuenca" {
		t.Fatalf("quote %+v %v", q, err)
	}
	if n, _ := s.Redeemed(ctx, "RADIO-K7Q"); n != 0 {
		t.Fatalf("a quote reserved %d", n)
	}
	r, err := s.Redeem(ctx, order(1), "RADIO-K7Q", ev1, 2, t0)
	if err != nil || r.Discount == nil || r.Discount.Percent != 20 {
		t.Fatalf("redeem %+v %v", r, err)
	}
	// 2 of 3 reserved: an order of 2 does not fit, so it gets nothing.
	r, err = s.Redeem(ctx, order(2), "RADIO-K7Q", ev1, 2, t0)
	if err != nil || r.Discount != nil || !r.CapReached {
		t.Fatalf("over the cap %+v %v", r, err)
	}
	// An order of 1 still fits.
	if r, _ := s.Redeem(ctx, order(3), "RADIO-K7Q", ev1, 1, t0); r.Discount == nil {
		t.Fatalf("the last ticket: %+v", r)
	}
	if n, _ := s.Redeemed(ctx, "RADIO-K7Q"); n != 3 {
		t.Fatalf("reserved %d, want 3", n)
	}
	// The first reservation froze the discount.
	if _, err := s.Update(ctx, biz1, ev1, "RADIO-K7Q", Patch{Discount: Opt[*Discount]{Set: true}}, t0); !errors.Is(err, ErrUsed) {
		t.Fatalf("discount change after an order: %v", err)
	}
}

func TestARedemptionIsOncePerOrderAndReleasesOnce(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	two := 2
	capped(t, s, "RADIO-K7Q", &two)
	if _, err := s.Redeem(ctx, order(1), "RADIO-K7Q", ev1, 2, t0); err != nil {
		t.Fatal(err)
	}
	// The code is turned off; the order's retry still gets what it reserved.
	if _, err := s.pool.Exec(ctx, `UPDATE referrals SET active = false`); err != nil {
		t.Fatal(err)
	}
	r, err := s.Redeem(ctx, order(1), "RADIO-K7Q", ev1, 2, t0)
	if err != nil || r.Discount == nil {
		t.Fatalf("repeat %+v %v", r, err)
	}
	if n, _ := s.Redeemed(ctx, "RADIO-K7Q"); n != 2 {
		t.Fatalf("reserved %d after a repeat, want 2", n)
	}
	for range 2 {
		if err := s.Release(ctx, order(1)); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.Redeemed(ctx, "RADIO-K7Q"); n != 0 {
		t.Fatalf("reserved %d after release, want 0", n)
	}
	// Off now, so a new order ignores it.
	if _, err := s.Redeem(ctx, order(2), "RADIO-K7Q", ev1, 1, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an off code: %v", err)
	}
}

func TestACodeThatDoesNotApplyIsNotFound(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	capped(t, s, "RADIO-K7Q", nil)
	if _, err := s.Quote(ctx, "NOPE-123", ev1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := s.Quote(ctx, "RADIO-K7Q", ev2, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another event: %v", err)
	}
	// No cap: any number fits.
	if r, err := s.Redeem(ctx, order(1), "RADIO-K7Q", ev1, 100, t0); err != nil || r.Discount == nil {
		t.Fatalf("no cap: %+v %v", r, err)
	}
}

func TestACodeWithoutDiscountReservesNothing(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	plain := Referral{Code: "INSTAGRAM", EventID: ev1, Label: "Instagram"}
	if _, err := s.Create(ctx, biz1, plain, t0); err != nil {
		t.Fatal(err)
	}
	r, err := s.Redeem(ctx, order(1), "INSTAGRAM", ev1, 2, t0)
	if err != nil || r.Discount != nil || r.CapReached || r.Label != "Instagram" {
		t.Fatalf("plain %+v %v", r, err)
	}
	if n, _ := s.Redeemed(ctx, "INSTAGRAM"); n != 0 {
		t.Fatalf("reserved %d", n)
	}
}

// Ten orders race for a cap of 3 tickets, one each: exactly three win.
func TestOrdersRacingForTheLastTicketsNeverPassTheCap(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	three := 3
	capped(t, s, "RADIO-K7Q", &three)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 10 {
		wg.Go(func() {
			r, err := s.Redeem(ctx, order(i+1), "RADIO-K7Q", ev1, 1, t0)
			if err != nil {
				t.Error(err)
				return
			}
			if r.Discount != nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if n, _ := s.Redeemed(ctx, "RADIO-K7Q"); won != 3 || n != 3 {
		t.Fatalf("won %d, reserved %d, want 3 and 3", won, n)
	}
}

func TestResultsCountEachPaidOrderOnceWithVisitsAndATotal(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	capped(t, s, "RADIO-K7Q", nil)
	plain := referral("INSTAGRAM", ev1)
	plain.Discount, plain.MaxTickets = nil, nil
	if _, err := s.Create(ctx, biz1, plain, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	_, _ = s.Visit(ctx, "RADIO-K7Q", strings.Repeat("a", 64), t0)
	_, _ = s.Visit(ctx, "RADIO-K7Q", strings.Repeat("b", 64), t0)
	// order(1) is told twice, as a redelivered orders.order.paid would be.
	for _, p := range []struct {
		order, code       string
		tickets, discount int
	}{
		{order(1), "RADIO-K7Q", 2, 2000},
		{order(1), "RADIO-K7Q", 2, 2000},
		{order(2), "RADIO-K7Q", 1, 1000},
		{order(3), "INSTAGRAM", 3, 0},
	} {
		if err := s.CountPaid(ctx, p.order, p.code, p.tickets, int64(p.discount), t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Update(ctx, biz1, ev1, "INSTAGRAM", Patch{Active: Opt[bool]{Set: true, Value: false}}, t0); err != nil {
		t.Fatal(err)
	}
	got, err := s.Results(ctx, biz1, ev1)
	if err != nil {
		t.Fatal(err)
	}
	want := Results{EventID: ev1, Currency: "USD", Items: []Result{
		{Code: "INSTAGRAM", Label: "Radio Cuenca", Active: false, Counts: Counts{PaidOrders: 1, Tickets: 3}},
		{Code: "RADIO-K7Q", Label: "Radio Cuenca", Active: true, Counts: Counts{Visits: 2, PaidOrders: 2, Tickets: 3, DiscountCents: 3000}},
	}, Total: Counts{Visits: 2, PaidOrders: 3, Tickets: 6, DiscountCents: 3000}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("results\n%+v\nwant\n%+v", got, want)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM referral_orders`).Scan(&rows); err != nil || rows != 3 {
		t.Fatalf("rows %d, %v; want 3", rows, err)
	}
	if err := s.CountPaid(ctx, order(4), "NOPE-123", 1, 0, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown code: %v", err)
	}
}

func TestResultsAreNotFoundForAnotherBusinessOrAnEventWithoutACurrency(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	if r, err := s.Results(ctx, biz1, ev1); err != nil || len(r.Items) != 0 || r.Currency != "USD" {
		t.Fatalf("no codes yet: %+v %v", r, err)
	}
	if _, err := s.Results(ctx, biz2, ev1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another business: %v", err)
	}
	// An event recorded before currencies were kept.
	if _, err := pool.Exec(ctx, `INSERT INTO published_events (event_id, business_id) VALUES ($1, $2)`, ev2, biz1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Results(ctx, biz1, ev2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no currency: %v", err)
	}
}

func TestAnEventHoldsAtMost100Codes(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_ = s.RecordPublished(ctx, ev1, biz1, slug1, "USD")
	var wg sync.WaitGroup
	errs := make(chan error, MaxCodesPerEvent+5)
	// 105 creates race for 100 places: the event's row lock lets 100 in.
	for n := range MaxCodesPerEvent + 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Create(ctx, biz1, referral(fmt.Sprintf("MANY-%03d", n), ev1), t0)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	made, refused := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			made++
		case errors.Is(err, ErrTooManyCodes):
			refused++
		default:
			t.Fatal(err)
		}
	}
	if made != MaxCodesPerEvent || refused != 5 {
		t.Fatalf("made %d, refused %d", made, refused)
	}
}
