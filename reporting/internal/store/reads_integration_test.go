package store_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
	"github.com/listerineh/ticketmesh/reporting/internal/storetest"
)

const (
	discounted = "a0000000-0000-4000-8000-000000000005"
	elsewhere  = "a0000000-0000-4000-8000-000000000006"
	// In minutes after t0 (10:00 in Ecuador): the last of 22 December there and the first of 23,
	// both already the 23rd in UTC.
	lastMinute  = 839
	firstMinute = 840
)

// sold is history plus a discounted order in the day's last minute, a refund in the next day's
// first, and an order in euros for an event reporting never heard of.
func sold(t *testing.T) []events.Message {
	return append(history(t),
		order(t, lastMinute, events.Paid, discounted, 5000, "platea-A-6"),
		order(t, firstMinute, events.Refunded, paidOnly, 6500, "platea-A-1"),
		message(t, 20, events.Paid, "/orders", elsewhere, map[string]any{
			"orderId": elsewhere, "eventId": "e0000000-0000-4000-8000-000000000008", "seatIds": []string{"vip-A-1"}, "totalCents": 900, "currency": "EUR",
		}))
}

func day(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }

func TestRevenueByDayAndByBusiness(t *testing.T) {
	s, ctx := store.New(storetest.Pool(t, "reporting_store")), context.Background()
	if r, err := s.Revenue(ctx, day(1), day(31), false); err != nil || r.CountedSince != nil || len(r.Currencies) != 0 {
		t.Fatalf("before any message: %+v, %v", r, err)
	}
	record(t, s, sold(t))

	the22nd := store.Amounts{Orders: 4, Tickets: 13, PaidCents: 28000, RefundedOrders: 1, RefundedCents: 10000, RevenueCents: 18000}
	the23rd := store.Amounts{RefundedOrders: 1, RefundedCents: 6500, RevenueCents: -6500}
	both := store.Amounts{Orders: 4, Tickets: 13, PaidCents: 28000, RefundedOrders: 2, RefundedCents: 16500, RevenueCents: 11500}
	euros := store.Amounts{Orders: 1, Tickets: 1, PaidCents: 900, RevenueCents: 900}
	for name, c := range map[string]struct {
		from, to   int
		byBusiness bool
		want       []store.CurrencyRevenue
	}{
		"by day": {1, 31, false, []store.CurrencyRevenue{
			{Currency: "EUR", Total: euros, Rows: []store.RevenueRow{{Key: "2026-12-22", Amounts: euros}}},
			{Currency: "USD", Total: both, Rows: []store.RevenueRow{{Key: "2026-12-22", Amounts: the22nd}, {Key: "2026-12-23", Amounts: the23rd}}},
		}},
		"only the 23rd": {23, 23, false, []store.CurrencyRevenue{
			{Currency: "USD", Total: the23rd, Rows: []store.RevenueRow{{Key: "2026-12-23", Amounts: the23rd}}},
		}},
		"by business": {22, 23, true, []store.CurrencyRevenue{
			{Currency: "EUR", Total: euros, Rows: []store.RevenueRow{{Key: "", Amounts: euros}}},
			{Currency: "USD", Total: both, Rows: []store.RevenueRow{{Key: business, Amounts: both}}},
		}},
		"a quiet week": {1, 7, false, []store.CurrencyRevenue{}},
	} {
		r, err := s.Revenue(ctx, day(c.from), day(c.to), c.byBusiness)
		if err != nil || !reflect.DeepEqual(r.Currencies, c.want) {
			t.Errorf("%s: %+v, %v\nwant %+v", name, r.Currencies, err, c.want)
		}
		if r.CountedSince == nil || !r.CountedSince.Equal(t0.Add(time.Minute)) {
			t.Errorf("%s: counted since %v", name, r.CountedSince)
		}
	}
}

func TestAnEventsSalesPerBlock(t *testing.T) {
	s, ctx := store.New(storetest.Pool(t, "reporting_store")), context.Background()
	record(t, s, sold(t))
	got, err := s.EventSales(ctx, business, event)
	if err != nil {
		t.Fatal(err)
	}
	since := t0.Add(time.Minute)
	// Kept: the unfinished refund's order and the discounted one, a seat and two places each.
	want := store.EventSales{
		Currency: "USD", CountedSince: &since, RevenueCents: 11500, RefundedTickets: 7, RefundedCents: 16500,
		Blocks: []store.BlockSales{
			{ID: "platea", Kind: "seated", PriceCents: 3500, Capacity: 12, Sold: 2, RevenueCents: 7000},
			{ID: "pista", Kind: "standing", PriceCents: 1500, Capacity: 100, Sold: 4, RevenueCents: 6000},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	for name, ids := range map[string][2]string{
		"another business": {"c0000000-0000-4000-8000-000000000002", event},
		"an unknown event": {business, "e0000000-0000-4000-8000-000000000008"},
	} {
		if _, err := s.EventSales(ctx, ids[0], ids[1]); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
