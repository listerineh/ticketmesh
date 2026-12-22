package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/reporting/internal/store"
)

type fakeStore struct {
	err     error
	revenue store.Revenue
	sales   store.EventSales

	problems store.Problems
	retries  []store.Retry
	more     bool
	// asked is the last question the store got.
	asked *string
}

func (f fakeStore) Revenue(_ context.Context, from, to time.Time, byBusiness bool) (store.Revenue, error) {
	if f.asked != nil {
		*f.asked = fmt.Sprint(from.Format(time.DateOnly), " ", to.Format(time.DateOnly), " ", byBusiness)
	}
	return f.revenue, f.err
}

func (f fakeStore) EventSales(_ context.Context, businessID, eventID string) (store.EventSales, error) {
	if f.asked != nil {
		*f.asked = businessID + " " + eventID
	}
	return f.sales, f.err
}

func (f fakeStore) Problems(_ context.Context, now time.Time, limit int, after *store.Cursor) (store.Problems, error) {
	f.askedFor(limit, after)
	return f.problems, f.err
}

func (f fakeStore) Retries(_ context.Context, limit int, after *store.Cursor) ([]store.Retry, bool, error) {
	f.askedFor(limit, after)
	return f.retries, f.more, f.err
}

func (f fakeStore) askedFor(limit int, after *store.Cursor) {
	if f.asked != nil {
		*f.asked = fmt.Sprint(limit)
		if after != nil {
			*f.asked += " " + after.At.Format(time.RFC3339Nano) + " " + after.ID
		}
	}
}

func (f fakeStore) Retry(_ context.Context, _ time.Time, id string, by store.Actor, reason string, _ func(context.Context, store.DeadLetter) error) (store.Retry, error) {
	if f.asked != nil {
		*f.asked = id + " " + by.ID + " " + by.Email + " " + reason
	}
	if f.err != nil {
		return store.Retry{}, f.err
	}
	return f.retries[0], nil
}

func (f fakeStore) Ping(context.Context) error { return f.err }

func TestReadyOnlyWithItsConsumersAndItsDatabase(t *testing.T) {
	yes, no := func() bool { return true }, func() bool { return false }
	for name, c := range map[string]struct {
		store     fakeStore
		consuming func() bool
		path      string
		want      int
	}{
		"ready":               {fakeStore{}, yes, "/readyz", 200},
		"a consumer detached": {fakeStore{}, no, "/readyz", 503},
		"no database":         {fakeStore{err: errors.New("down")}, yes, "/readyz", 503},
		"alive without both":  {fakeStore{err: errors.New("down")}, no, "/healthz", 200},
		"no such route":       {fakeStore{}, yes, "/v1/anything", 404},
	} {
		w := httptest.NewRecorder()
		New(c.store, Config{Consuming: c.consuming}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, c.path, nil))
		if w.Code != c.want {
			t.Errorf("%s: %d, want %d", name, w.Code, c.want)
		}
	}
}

const (
	businessID = "c0000000-0000-4000-8000-000000000001"
	eventID    = "e0000000-0000-4000-8000-000000000001"
	month      = "/v1/admin/reports/revenue?from=2026-12-01&to=2026-12-31"
	salesPath  = "/v1/business/events/" + eventID + "/sales"
)

var (
	asAdmin  = map[string]string{"X-User-Id": "a", "X-User-Roles": "buyer,admin"}
	asMember = map[string]string{"X-User-Id": "m", "X-User-Roles": "business", "X-Business-Id": businessID}
	since    = time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
)

func get(s Store, path string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	New(s, Config{}).ServeHTTP(w, r)
	return w
}

// sameAsExample compares an answer with the contract's shared example, field by field.
func sameAsExample(t *testing.T, w *httptest.ResponseRecorder, example string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "http", "examples", example))
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("%d %s\nwant %s", w.Code, w.Body, b)
	}
	if c := w.Header().Get("Cache-Control"); c != "private, no-store" {
		t.Errorf("Cache-Control = %q", c)
	}
}

func TestRevenueByDayIsTheContractsExample(t *testing.T) {
	var asked string
	s := fakeStore{asked: &asked, revenue: store.Revenue{CountedSince: &since, Currencies: []store.CurrencyRevenue{{
		Currency: "USD",
		Total:    store.Amounts{Orders: 3, Tickets: 7, PaidCents: 17500, RefundedOrders: 1, RefundedCents: 5000, RevenueCents: 12500},
		Rows: []store.RevenueRow{
			{Key: "2026-12-21", Amounts: store.Amounts{Orders: 3, Tickets: 7, PaidCents: 17500, RevenueCents: 17500}},
			{Key: "2026-12-22", Amounts: store.Amounts{RefundedOrders: 1, RefundedCents: 5000, RevenueCents: -5000}},
		},
	}}}}
	sameAsExample(t, get(s, month, asAdmin), "admin.revenue.v1.json")
	if asked != "2026-12-01 2026-12-31 false" {
		t.Errorf("asked the store %q", asked)
	}
}

func TestRevenueByBusinessNamesAnUnknownOneNull(t *testing.T) {
	s := fakeStore{revenue: store.Revenue{Currencies: []store.CurrencyRevenue{{Currency: "USD", Rows: []store.RevenueRow{{Key: businessID}, {}}}}}}
	w := get(s, month+"&by=business", asAdmin)
	var got struct {
		By           string
		CountedSince *string
		Currencies   []struct {
			Rows []struct{ BusinessID *string }
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	rows := got.Currencies[0].Rows
	if got.By != "business" || got.CountedSince != nil || *rows[0].BusinessID != businessID || rows[1].BusinessID != nil {
		t.Fatalf("%s", w.Body)
	}
	if empty := get(fakeStore{}, month, asAdmin).Body.String(); !strings.Contains(empty, `"currencies":[]`) {
		t.Fatalf("nothing sold: %s", empty)
	}
}

func TestRevenueRefusesABadRange(t *testing.T) {
	const path = "/v1/admin/reports/revenue?"
	for query, want := range map[string]int{
		"":                                      400,
		"from=2026-12-01":                       400,
		"from=2026-02-30&to=2026-03-01":         400,
		"from=2026-12-02&to=2026-12-01":         400,
		"from=2026-12-01&to=2026-12-01":         200,
		"from=2026-01-01&to=2027-01-01":         200, // 366 days
		"from=2026-01-01&to=2027-01-02":         400,
		"from=2026-12-01&to=2026-12-31&by=week": 400,
	} {
		w := get(fakeStore{}, path+query, asAdmin)
		if w.Code != want || (want == 400) != strings.Contains(w.Body.String(), "validation_failed") {
			t.Errorf("%q: %d %s", query, w.Code, w.Body)
		}
	}
}

func TestEventSalesIsTheContractsExample(t *testing.T) {
	var asked string
	s := fakeStore{asked: &asked, sales: store.EventSales{
		Currency: "USD", CountedSince: &since, RevenueCents: 12000, RefundedTickets: 2, RefundedCents: 5000,
		Blocks: []store.BlockSales{{ID: "floor", Kind: "seated", PriceCents: 2500, Capacity: 20, Sold: 5, RevenueCents: 12500}},
	}}
	sameAsExample(t, get(s, salesPath, asMember), "reporting.event-sales.v1.json")
	if asked != businessID+" "+eventID {
		t.Errorf("asked the store %q", asked)
	}
}

func TestWhoMayRead(t *testing.T) {
	for name, c := range map[string]struct {
		path    string
		store   fakeStore
		headers map[string]string
		want    int
	}{
		"revenue, nobody":        {month, fakeStore{}, nil, 401},
		"revenue, a member":      {month, fakeStore{}, asMember, 403},
		"revenue, no such admin": {month, fakeStore{}, map[string]string{"X-User-Id": "x", "X-User-Roles": "administrator"}, 403},
		"revenue, store down":    {month, fakeStore{err: errors.New("down")}, asAdmin, 500},
		"sales, nobody":          {salesPath, fakeStore{}, nil, 401},
		"sales, an admin":        {salesPath, fakeStore{}, asAdmin, 403},
		"sales, not theirs":      {salesPath, fakeStore{err: store.ErrNotFound}, asMember, 404},
		"sales, not an id":       {"/v1/business/events/x/sales", fakeStore{}, asMember, 404},
		"sales, store down":      {salesPath, fakeStore{err: errors.New("down")}, asMember, 500},
	} {
		if w := get(c.store, c.path, c.headers); w.Code != c.want {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
