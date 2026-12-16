package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/promotions/internal/store"
)

const (
	eventID  = "e0000000-0000-4000-8000-000000000001"
	business = "c0000000-0000-4000-8000-000000000001"
)

var now = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

// fakeStore keeps what the handlers sent and answers what the test sets.
type fakeStore struct {
	created  store.Referral
	business string
	patch    store.Patch
	after    *store.Cursor
	limit    int
	items    []store.Referral
	more     bool
	err      error
	// visit is what Visit answers; visited is the code and hash it was asked.
	visit   store.Visit
	visited [2]string
	// terms is what Quote and Redeem answer; asked is what they were asked.
	terms store.Terms
	asked termsAsked
	// results is what Results answers.
	results store.Results
}

type termsAsked struct {
	redeem               bool
	orderID, code, event string
	tickets              int
}

func (f *fakeStore) Ping(context.Context) error { return nil }

func (f *fakeStore) Create(_ context.Context, b string, r store.Referral, at time.Time) (store.Referral, error) {
	f.business, f.created = b, r
	if f.err != nil {
		return store.Referral{}, f.err
	}
	r.Active, r.CreatedAt, r.UpdatedAt = true, at, at
	return r, nil
}

func (f *fakeStore) Update(_ context.Context, b, _, code string, p store.Patch, at time.Time) (store.Referral, error) {
	f.business, f.patch = b, p
	if f.err != nil {
		return store.Referral{}, f.err
	}
	return store.Referral{Code: code, EventID: eventID, Label: "x", Active: true, CreatedAt: at, UpdatedAt: at}, nil
}

func (f *fakeStore) List(_ context.Context, b, _ string, limit int, after *store.Cursor) ([]store.Referral, bool, error) {
	f.business, f.limit, f.after = b, limit, after
	return f.items, f.more, f.err
}

func (f *fakeStore) Visit(_ context.Context, code, hash string, _ time.Time) (store.Visit, error) {
	f.visited = [2]string{code, hash}
	return f.visit, f.err
}

func (f *fakeStore) Quote(_ context.Context, code, event string, tickets int) (store.Terms, error) {
	f.asked = termsAsked{code: code, event: event, tickets: tickets}
	return f.terms, f.err
}

func (f *fakeStore) Redeem(_ context.Context, orderID, code, event string, tickets int, _ time.Time) (store.Terms, error) {
	f.asked = termsAsked{redeem: true, orderID: orderID, code: code, event: event, tickets: tickets}
	return f.terms, f.err
}

func (f *fakeStore) Release(_ context.Context, orderID string) error {
	f.asked = termsAsked{orderID: orderID}
	return f.err
}

func (f *fakeStore) Results(_ context.Context, b, _ string) (store.Results, error) {
	f.business = b
	return f.results, f.err
}

func serve(t *testing.T, s *fakeStore, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if headers == nil {
		headers = map[string]string{"X-User-Id": "u-1", "X-Business-Id": business}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	New(s, Config{Now: func() time.Time { return now }}).ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return m
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return decode(t, rec)["error"].(map[string]any)["code"].(string)
}

const base = "/v1/business/events/" + eventID + "/referrals"

func TestCreateAnswers201WithTheCodeAndItsLocation(t *testing.T) {
	s := &fakeStore{}
	rec := serve(t, s, "POST", base,
		`{"code":"RADIO-K7Q","label":"  Radio Cuenca ","discount":{"kind":"percent","percent":20},"maxTickets":50}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Location"); got != base+"/RADIO-K7Q" {
		t.Fatalf("location %q", got)
	}
	if s.business != business || s.created.Label != "Radio Cuenca" || s.created.EventID != eventID {
		t.Fatalf("store got business %q, %+v", s.business, s.created)
	}
	if d := s.created.Discount; d == nil || *d != (store.Discount{Kind: "percent", Percent: 20}) {
		t.Fatalf("discount %+v", s.created.Discount)
	}
	m := decode(t, rec)
	if m["discount"].(map[string]any)["percent"].(float64) != 20 || m["createdAt"] != "2026-12-15T10:00:00Z" {
		t.Fatalf("answer %v", m)
	}
	if _, ok := m["discount"].(map[string]any)["amountCents"]; ok {
		t.Fatal("a percent discount carries amountCents")
	}
}

func TestCreateWithoutDiscountOrCapAnswersNulls(t *testing.T) {
	rec := serve(t, &fakeStore{}, "POST", base, `{"code":"INSTAGRAM","label":"Instagram","discount":null,"maxTickets":null}`, nil)
	m := decode(t, rec)
	if rec.Code != http.StatusCreated || m["discount"] != nil || m["maxTickets"] != nil {
		t.Fatalf("status %d, %v", rec.Code, m)
	}
	if _, ok := m["discount"]; !ok {
		t.Fatal("discount must be present as null")
	}
}

func TestCreateRefusesEveryWrongFieldAtOnce(t *testing.T) {
	rec := serve(t, &fakeStore{}, "POST", base,
		`{"code":"radio","label":"","discount":{"kind":"fixed","amountCents":0},"maxTickets":1.5,"extra":true}`, nil)
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "validation_failed" {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	paths := map[string]bool{}
	for _, d := range decode(t, rec)["error"].(map[string]any)["details"].([]any) {
		paths[d.(map[string]any)["path"].(string)] = true
	}
	for _, p := range []string{"code", "label", "discount.amountCents", "maxTickets", "extra"} {
		if !paths[p] {
			t.Errorf("no detail for %s in %v", p, paths)
		}
	}
}

func TestCreateValidation(t *testing.T) {
	cases := map[string]string{
		"missing fields":          `{"code":"RADIO-K7Q"}`,
		"percent over 100":        `{"code":"RADIO-K7Q","label":"x","discount":{"kind":"percent","percent":101},"maxTickets":null}`,
		"unknown discount kind":   `{"code":"RADIO-K7Q","label":"x","discount":{"kind":"bogo"},"maxTickets":null}`,
		"both amounts":            `{"code":"RADIO-K7Q","label":"x","discount":{"kind":"fixed","amountCents":5,"percent":5},"maxTickets":null}`,
		"a long label":            `{"code":"RADIO-K7Q","label":"` + strings.Repeat("a", 81) + `","discount":null,"maxTickets":null}`,
		"a code of 21 characters": `{"code":"` + strings.Repeat("A", 21) + `","label":"x","discount":null,"maxTickets":null}`,
		"a cap of zero":           `{"code":"RADIO-K7Q","label":"x","discount":null,"maxTickets":0}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			rec := serve(t, &fakeStore{}, "POST", base, body, nil)
			if rec.Code != http.StatusBadRequest || errCode(t, rec) != "validation_failed" {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
		})
	}
	if rec := serve(t, &fakeStore{}, "POST", base, `[1]`, nil); rec.Code != http.StatusBadRequest || errCode(t, rec) != "bad_request" {
		t.Fatalf("not an object: %d %s", rec.Code, rec.Body)
	}
}

func TestCreateMapsStoreErrors(t *testing.T) {
	body := `{"code":"RADIO-K7Q","label":"x","discount":null,"maxTickets":null}`
	for err, want := range map[error][2]any{
		store.ErrNotFound:     {http.StatusNotFound, "not_found"},
		store.ErrCodeTaken:    {http.StatusConflict, "code_taken"},
		store.ErrTooManyCodes: {http.StatusConflict, "too_many_codes"},
		errors.New("boom"):    {http.StatusInternalServerError, "internal"},
	} {
		rec := serve(t, &fakeStore{err: err}, "POST", base, body, nil)
		if rec.Code != want[0] || errCode(t, rec) != want[1] {
			t.Errorf("%v: %d %s", err, rec.Code, rec.Body)
		}
	}
	// An id that is not a UUID is an event that does not exist.
	rec := serve(t, &fakeStore{}, "POST", "/v1/business/events/nope/referrals", body, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bad id: %d", rec.Code)
	}
}

func TestPatchTellsAbsentFromNull(t *testing.T) {
	s := &fakeStore{}
	rec := serve(t, s, "PATCH", base+"/RADIO-K7Q", `{"maxTickets":null,"active":false}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	p := s.patch
	if !p.MaxTickets.Set || p.MaxTickets.Value != nil || !p.Active.Set || p.Active.Value {
		t.Fatalf("patch %+v", p)
	}
	if p.Label.Set || p.Discount.Set {
		t.Fatalf("absent fields were set: %+v", p)
	}
}

func TestPatchErrors(t *testing.T) {
	cases := []struct {
		name, path, body string
		err              error
		status           int
		code             string
	}{
		{"empty patch", base + "/RADIO-K7Q", `{}`, nil, 400, "validation_failed"},
		{"the code is not patchable", base + "/RADIO-K7Q", `{"code":"OTHER"}`, nil, 400, "validation_failed"},
		{"active null", base + "/RADIO-K7Q", `{"active":null}`, nil, 400, "validation_failed"},
		{"a used code's discount", base + "/RADIO-K7Q", `{"discount":null}`, store.ErrUsed, 409, "referral_used"},
		{"not one of the event's codes", base + "/RADIO-K7Q", `{"label":"x"}`, store.ErrNotFound, 404, "not_found"},
		{"a lower-case code in the path", base + "/radio", `{"label":"x"}`, nil, 404, "not_found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := serve(t, &fakeStore{err: c.err}, "PATCH", c.path, c.body, nil)
			if rec.Code != c.status || errCode(t, rec) != c.code {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestListPagesWithAnOpaqueCursor(t *testing.T) {
	at := time.Date(2026, 12, 14, 15, 0, 0, 123000, time.UTC)
	s := &fakeStore{items: []store.Referral{{Code: "RADIO-K7Q", EventID: eventID, Label: "x", CreatedAt: at, UpdatedAt: at}}, more: true}
	rec := serve(t, s, "GET", base+"?limit=1", "", nil)
	if rec.Code != http.StatusOK || s.limit != 1 || s.after != nil {
		t.Fatalf("status %d, limit %d, after %v", rec.Code, s.limit, s.after)
	}
	cursor, _ := decode(t, rec)["nextCursor"].(string)
	if cursor == "" {
		t.Fatalf("no cursor: %s", rec.Body)
	}
	s.more = false
	rec = serve(t, s, "GET", base+"?cursor="+cursor, "", nil)
	if rec.Code != http.StatusOK || s.limit != 50 {
		t.Fatalf("status %d, limit %d", rec.Code, s.limit)
	}
	if s.after == nil || !s.after.CreatedAt.Equal(at) || s.after.Code != "RADIO-K7Q" {
		t.Fatalf("cursor read as %+v", s.after)
	}
	if m := decode(t, rec); m["nextCursor"] != nil {
		t.Fatalf("last page has a cursor: %v", m)
	}
}

func TestListAnswersAnEmptyPageAsItems(t *testing.T) {
	rec := serve(t, &fakeStore{}, "GET", base, "", nil)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"items":[],"nextCursor":null}` {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestListErrors(t *testing.T) {
	for _, c := range []struct {
		path   string
		err    error
		status int
		code   string
	}{
		{base + "?limit=0", nil, 400, "validation_failed"},
		{base + "?limit=101", nil, 400, "validation_failed"},
		{base + "?limit=x", nil, 400, "validation_failed"},
		{base + "?cursor=not-ours", nil, 400, "invalid_cursor"},
		{base, store.ErrNotFound, 404, "not_found"},
	} {
		rec := serve(t, &fakeStore{err: c.err}, "GET", c.path, "", nil)
		if rec.Code != c.status || errCode(t, rec) != c.code {
			t.Errorf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
	}
}

func TestCallerWithoutIdentityOrBusiness(t *testing.T) {
	if rec := serve(t, &fakeStore{}, "GET", base, "", map[string]string{}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no identity: %d", rec.Code)
	}
	if rec := serve(t, &fakeStore{}, "GET", base, "", map[string]string{"X-User-Id": "u-1"}); rec.Code != http.StatusForbidden {
		t.Fatalf("no business: %d", rec.Code)
	}
}

func TestAVisitAnswersWhereTheCodeLeads(t *testing.T) {
	hash := strings.Repeat("a", 64)
	s := &fakeStore{visit: store.Visit{Code: "RADIO-K7Q", Label: "Radio Cuenca", Active: true, EventID: eventID, EventSlug: "sample-night", Counted: true}}
	// Public: no identity headers.
	rec := serve(t, s, "POST", "/v1/referrals/radio-k7q/visits", `{"visitorHash":"`+hash+`"}`, map[string]string{})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if s.visited != [2]string{"RADIO-K7Q", hash} {
		t.Fatalf("asked %v, want the code in upper case", s.visited)
	}
	want := map[string]any{"code": "RADIO-K7Q", "label": "Radio Cuenca", "active": true, "eventId": eventID, "eventSlug": "sample-night", "counted": true}
	got := decode(t, rec)
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %v, want %v (%v)", k, got[k], v, got)
		}
	}
}

func TestAVisitErrors(t *testing.T) {
	hash := `{"visitorHash":"` + strings.Repeat("a", 64) + `"}`
	for _, c := range []struct {
		name, path, body string
		err              error
		status           int
		code             string
	}{
		{"unknown code", "/v1/referrals/NOPE-123/visits", hash, store.ErrNotFound, 404, "not_found"},
		{"not a code", "/v1/referrals/a!/visits", hash, nil, 404, "not_found"},
		{"an IP, not a hash", "/v1/referrals/RADIO-K7Q/visits", `{"visitorHash":"203.0.113.7"}`, nil, 400, "validation_failed"},
		{"no hash", "/v1/referrals/RADIO-K7Q/visits", `{}`, nil, 400, "validation_failed"},
		{"an extra field", "/v1/referrals/RADIO-K7Q/visits", `{"visitorHash":"` + strings.Repeat("a", 64) + `","ip":"x"}`, nil, 400, "validation_failed"},
		{"the store fails", "/v1/referrals/RADIO-K7Q/visits", hash, errors.New("down"), 500, "internal"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := serve(t, &fakeStore{err: c.err}, "POST", c.path, c.body, map[string]string{})
			if rec.Code != c.status || errCode(t, rec) != c.code {
				t.Fatalf("status %d %s, want %d %s", rec.Code, rec.Body, c.status, c.code)
			}
		})
	}
}

const orderID = "f0000000-0000-4000-8000-000000000001"

func TestTermsAnswerTheDiscountForAnOrder(t *testing.T) {
	twenty := &store.Discount{Kind: "percent", Percent: 20}
	for _, c := range []struct {
		name, path, body string
		want             termsAsked
	}{
		{"a quote reserves nothing", "/internal/referrals/radio-k7q/quote",
			`{"eventId":"` + eventID + `","tickets":2}`,
			termsAsked{code: "RADIO-K7Q", event: eventID, tickets: 2}},
		{"a redemption names its order", "/internal/referrals/RADIO-K7Q/redemptions",
			`{"orderId":"` + orderID + `","eventId":"` + eventID + `","tickets":2}`,
			termsAsked{redeem: true, orderID: orderID, code: "RADIO-K7Q", event: eventID, tickets: 2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &fakeStore{terms: store.Terms{Code: "RADIO-K7Q", Label: "Radio Cuenca", Discount: twenty}}
			rec := serve(t, s, "POST", c.path, c.body, map[string]string{})
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			if s.asked != c.want {
				t.Fatalf("asked %+v, want %+v", s.asked, c.want)
			}
			got := decode(t, rec)
			d, _ := got["discount"].(map[string]any)
			if got["code"] != "RADIO-K7Q" || got["label"] != "Radio Cuenca" || got["capReached"] != false ||
				d["kind"] != "percent" || d["percent"] != float64(20) {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestTermsWhenTheCapIsReachedAnswerNoDiscount(t *testing.T) {
	s := &fakeStore{terms: store.Terms{Code: "RADIO-K7Q", Label: "Radio Cuenca", CapReached: true}}
	rec := serve(t, s, "POST", "/internal/referrals/RADIO-K7Q/quote", `{"eventId":"`+eventID+`","tickets":3}`, map[string]string{})
	got := decode(t, rec)
	if rec.Code != http.StatusOK || got["discount"] != nil || got["capReached"] != true {
		t.Fatalf("status %d, got %v", rec.Code, got)
	}
}

func TestTermsErrors(t *testing.T) {
	quote := `{"eventId":"` + eventID + `","tickets":2}`
	redeem := `{"orderId":"` + orderID + `","eventId":"` + eventID + `","tickets":2}`
	for _, c := range []struct {
		name, path, body string
		err              error
		status           int
		code             string
	}{
		{"a code that does not apply", "/internal/referrals/NOPE-123/quote", quote, store.ErrNotFound, 404, "not_found"},
		{"not a code", "/internal/referrals/a!/redemptions", redeem, nil, 404, "not_found"},
		{"a redemption without its order", "/internal/referrals/RADIO-K7Q/redemptions", quote, nil, 400, "validation_failed"},
		{"a quote with an order", "/internal/referrals/RADIO-K7Q/quote", redeem, nil, 400, "validation_failed"},
		{"no tickets", "/internal/referrals/RADIO-K7Q/quote", `{"eventId":"` + eventID + `","tickets":0}`, nil, 400, "validation_failed"},
		{"too many tickets", "/internal/referrals/RADIO-K7Q/quote", `{"eventId":"` + eventID + `","tickets":101}`, nil, 400, "validation_failed"},
		{"not an event id", "/internal/referrals/RADIO-K7Q/quote", `{"eventId":"x","tickets":2}`, nil, 400, "validation_failed"},
		{"the store fails", "/internal/referrals/RADIO-K7Q/redemptions", redeem, errors.New("down"), 500, "internal"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := serve(t, &fakeStore{err: c.err}, "POST", c.path, c.body, map[string]string{})
			if rec.Code != c.status || errCode(t, rec) != c.code {
				t.Fatalf("status %d %s, want %d %s", rec.Code, rec.Body, c.status, c.code)
			}
		})
	}
}

func TestReleaseGivesAnOrdersReservationBack(t *testing.T) {
	s := &fakeStore{}
	rec := serve(t, s, "POST", "/internal/referrals/redemptions/"+orderID+"/release", "", map[string]string{})
	if rec.Code != http.StatusNoContent || s.asked.orderID != orderID {
		t.Fatalf("status %d, asked %+v", rec.Code, s.asked)
	}
	if rec := serve(t, &fakeStore{}, "POST", "/internal/referrals/redemptions/x/release", "", map[string]string{}); rec.Code != 404 {
		t.Fatalf("not an order id: %d", rec.Code)
	}
	if rec := serve(t, &fakeStore{err: errors.New("down")}, "POST", "/internal/referrals/redemptions/"+orderID+"/release", "", map[string]string{}); rec.Code != 500 {
		t.Fatalf("store down: %d", rec.Code)
	}
}

func TestResultsAnswerEveryCodeAndTheTotal(t *testing.T) {
	s := &fakeStore{results: store.Results{
		EventID: eventID, Currency: "USD",
		Items: []store.Result{
			{Code: "RADIO-K7Q", Label: "Radio Cuenca", Active: true, Counts: store.Counts{Visits: 42, PaidOrders: 5, Tickets: 9, DiscountCents: 6300}},
			{Code: "INSTAGRAM", Label: "Instagram", Counts: store.Counts{Visits: 7, PaidOrders: 1, Tickets: 2}},
		},
		Total: store.Counts{Visits: 49, PaidOrders: 6, Tickets: 11, DiscountCents: 6300},
	}}
	rec := serve(t, s, "GET", base+"/results", "", nil)
	if rec.Code != http.StatusOK || s.business != business {
		t.Fatalf("%d %s, business %q", rec.Code, rec.Body, s.business)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("cache-control %q", got)
	}
	want := `{"eventId":"` + eventID + `","currency":"USD","items":[` +
		`{"code":"RADIO-K7Q","label":"Radio Cuenca","active":true,"visits":42,"paidOrders":5,"tickets":9,"discountCents":6300},` +
		`{"code":"INSTAGRAM","label":"Instagram","active":false,"visits":7,"paidOrders":1,"tickets":2,"discountCents":0}],` +
		`"total":{"visits":49,"paidOrders":6,"tickets":11,"discountCents":6300}}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Fatalf("body\n%s\nwant\n%s", got, want)
	}
}

func TestResultsOfAnEventWithoutCodesAnswerAnEmptyList(t *testing.T) {
	rec := serve(t, &fakeStore{results: store.Results{EventID: eventID, Currency: "USD", Items: []store.Result{}}}, "GET", base+"/results", "", nil)
	if m := decode(t, rec); rec.Code != http.StatusOK || len(m["items"].([]any)) != 0 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestResultsErrors(t *testing.T) {
	for _, c := range []struct {
		path    string
		err     error
		headers map[string]string
		status  int
		code    string
	}{
		{base + "/results", store.ErrNotFound, nil, 404, "not_found"},
		{"/v1/business/events/nope/referrals/results", nil, nil, 404, "not_found"},
		{base + "/results", errors.New("boom"), nil, 500, "internal"},
		{base + "/results", nil, map[string]string{"X-User-Id": "u-1"}, 403, "forbidden"},
	} {
		rec := serve(t, &fakeStore{err: c.err}, "GET", c.path, "", c.headers)
		if rec.Code != c.status || errCode(t, rec) != c.code {
			t.Errorf("%s %v: %d %s", c.path, c.err, rec.Code, rec.Body)
		}
	}
}
