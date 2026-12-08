package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

type fakeStore struct {
	active    []store.Hold
	activeErr error
	activeFor string
	avail     store.Availability
	availErr  error
	sum       store.Summary
	sumErr    error
	pingErr   error
	holdErr   error
	replayed  bool
	got       store.HoldRequest
	hold      store.Hold
	getErr    error
	relErr    error
}

func (f *fakeStore) Summary(context.Context, string, time.Time) (store.Summary, error) {
	return f.sum, f.sumErr
}
func (f *fakeStore) Availability(context.Context, string, time.Time) (store.Availability, error) {
	return f.avail, f.availErr
}
func (f *fakeStore) ActiveHolds(_ context.Context, buyer string, _ time.Time) ([]store.Hold, error) {
	f.activeFor = buyer
	return f.active, f.activeErr
}
func (f *fakeStore) Ping(context.Context) error { return f.pingErr }
func (f *fakeStore) PlaceHold(_ context.Context, r store.HoldRequest, now time.Time) (store.Hold, bool, error) {
	f.got = r
	if f.holdErr != nil {
		return store.Hold{}, false, f.holdErr
	}
	return store.Hold{ID: holdID, EventID: r.EventID, SeatIDs: r.SeatIDs, Status: "held", ExpiresAt: now.Add(r.TTL)}, f.replayed, nil
}
func (f *fakeStore) GetHold(context.Context, string, string, time.Time) (store.Hold, error) {
	return f.hold, f.getErr
}
func (f *fakeStore) ReleaseHold(context.Context, string, string, time.Time) error { return f.relErr }

const (
	eventID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	holdID  = "0b8f5c1e-2f4a-4d7e-9c3b-6a1d2e3f4a5b"
)

func handler(f *fakeStore) http.Handler {
	return New(f, Config{Logger: slog.New(slog.DiscardHandler), HoldTTL: 10 * time.Minute, Now: func() time.Time { return time.Unix(1_800_000_000, 0) }})
}

func do(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var buyer = map[string]string{"X-User-Id": "buyer-1", "Idempotency-Key": "checkout-123"}

const body = `{"eventId":"` + eventID + `","seatIds":["main-A-1","main-A-2"]}`

func TestSeats(t *testing.T) {
	ok := handler(&fakeStore{sum: store.Summary{EventID: eventID, Capacity: 30, Total: 30, Available: 30}})
	if rec := do(ok, "GET", "/v1/inventory/events/"+eventID+"/seats", "", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"available":30`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if rec := do(ok, "GET", "/v1/inventory/events/not-a-uuid/seats", "", nil); rec.Code != 404 {
		t.Fatalf("bad id: %d", rec.Code)
	}
	if rec := do(handler(&fakeStore{sumErr: store.ErrNotFound}), "GET", "/v1/inventory/events/"+eventID+"/seats", "", nil); rec.Code != 404 {
		t.Fatalf("not materialised: %d", rec.Code)
	}
	if rec := do(handler(&fakeStore{sumErr: errors.New("boom")}), "GET", "/v1/inventory/events/"+eventID+"/seats", "", nil); rec.Code != 500 {
		t.Fatalf("store error: %d", rec.Code)
	}
}

func TestPlaceHold(t *testing.T) {
	f := &fakeStore{}
	rec := do(handler(f), "POST", "/v1/inventory/holds", body, buyer)
	if rec.Code != http.StatusCreated || rec.Header().Get("Location") != "/v1/inventory/holds/"+holdID {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if f.got.BuyerID != "buyer-1" || f.got.IdempotencyKey != "checkout-123" || f.got.TTL != 10*time.Minute || len(f.got.SeatIDs) != 2 {
		t.Fatalf("store got %+v", f.got)
	}

	replay := do(handler(&fakeStore{replayed: true}), "POST", "/v1/inventory/holds", body, buyer)
	if replay.Code != http.StatusOK || replay.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %v", replay.Code, replay.Header())
	}
}

func TestPlaceHoldErrors(t *testing.T) {
	tests := []struct {
		name    string
		store   *fakeStore
		body    string
		headers map[string]string
		status  int
		code    string
	}{
		{"no identity", &fakeStore{}, body, map[string]string{"Idempotency-Key": "checkout-123"}, 401, "unauthorized"},
		{"no idempotency key", &fakeStore{}, body, map[string]string{"X-User-Id": "b"}, 400, "idempotency_key_required"},
		{"too many seats", &fakeStore{}, `{"eventId":"` + eventID + `","seatIds":["1","2","3","4","5","6","7","8","9","10","11"]}`, buyer, 400, "validation_failed"},
		{"duplicate seats", &fakeStore{}, `{"eventId":"` + eventID + `","seatIds":["a","a"]}`, buyer, 400, "validation_failed"},
		{"bad event id", &fakeStore{}, `{"eventId":"x","seatIds":["a"]}`, buyer, 400, "validation_failed"},
		{"unknown field", &fakeStore{}, `{"eventId":"` + eventID + `","seatIds":["a"],"price":0}`, buyer, 400, "bad_request"},
		{"seats taken", &fakeStore{holdErr: &store.UnavailableError{Seats: []string{"main-A-2"}}}, body, buyer, 409, "seats_unavailable"},
		{"unknown event", &fakeStore{holdErr: store.ErrNotFound}, body, buyer, 404, "not_found"},
		{"key reused", &fakeStore{holdErr: store.ErrIdempotencyReuse}, body, buyer, 422, "idempotency_key_reused"},
		{"nothing to hold", &fakeStore{}, `{"eventId":"` + eventID + `","seatIds":[]}`, buyer, 400, "validation_failed"},
		{"seats and places over 10", &fakeStore{}, `{"eventId":"` + eventID + `","seatIds":["a"],"zones":[{"zoneId":"pista","quantity":10}]}`, buyer, 400, "validation_failed"},
		{"a zone twice", &fakeStore{}, `{"eventId":"` + eventID + `","zones":[{"zoneId":"pista","quantity":1},{"zoneId":"pista","quantity":1}]}`, buyer, 400, "validation_failed"},
		{"no places", &fakeStore{}, `{"eventId":"` + eventID + `","zones":[{"zoneId":"pista","quantity":0}]}`, buyer, 400, "validation_failed"},
		{"bad zone id", &fakeStore{}, `{"eventId":"` + eventID + `","zones":[{"zoneId":"Pista!","quantity":1}]}`, buyer, 400, "validation_failed"},
		{"zone short", &fakeStore{holdErr: &store.ZoneUnavailableError{Zones: []store.ZoneShort{{ZoneID: "pista", Available: 2}}}}, body, buyer, 409, "zone_unavailable"},
		{"over the limit", &fakeStore{holdErr: &store.LimitExceededError{Limit: store.Limits{MaxPerOrder: &four}}}, body, buyer, 422, "limit_exceeded"},
		{"one per account", &fakeStore{holdErr: store.ErrOnePerAccount}, body, buyer, 409, "one_per_account"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(handler(tc.store), "POST", "/v1/inventory/holds", tc.body, tc.headers)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
	}
	over := do(handler(&fakeStore{holdErr: &store.LimitExceededError{Limit: store.Limits{MaxPerOrder: &four}}}), "POST", "/v1/inventory/holds", body, buyer)
	if !strings.Contains(over.Body.String(), `"details":{"limit":{"maxPerOrder":4}}`) {
		t.Fatalf("422 does not say the limit: %s", over.Body)
	}
	yes := true
	one := do(handler(&fakeStore{holdErr: &store.LimitExceededError{Limit: store.Limits{OnePerAccount: &yes}}}), "POST", "/v1/inventory/holds", body, buyer)
	if !strings.Contains(one.Body.String(), `"details":{"limit":{"onePerAccount":true}}`) {
		t.Fatalf("422 does not say the limit: %s", one.Body)
	}
	short := do(handler(&fakeStore{holdErr: &store.ZoneUnavailableError{Zones: []store.ZoneShort{{ZoneID: "pista", Available: 2}}}}), "POST", "/v1/inventory/holds", body, buyer)
	if !strings.Contains(short.Body.String(), `"zones":[{"zoneId":"pista","available":2}]`) {
		t.Fatalf("409 does not say what is left: %s", short.Body)
	}
	f := &fakeStore{}
	places := do(handler(f), "POST", "/v1/inventory/holds", `{"eventId":"`+eventID+`","zones":[{"zoneId":"pista","quantity":3}]}`, buyer)
	if places.Code != http.StatusCreated || len(f.got.Zones) != 1 || f.got.Zones[0] != (store.ZoneRequest{ZoneID: "pista", Quantity: 3}) {
		t.Fatalf("a hold of places only: %d %s %+v", places.Code, places.Body, f.got)
	}
	rec := do(handler(&fakeStore{holdErr: &store.UnavailableError{Seats: []string{"main-A-2"}}}), "POST", "/v1/inventory/holds", body, buyer)
	if !strings.Contains(rec.Body.String(), `"unavailable":["main-A-2"]`) {
		t.Fatalf("409 does not list the unavailable seats: %s", rec.Body)
	}
}

var four = 4

func TestGetAndReleaseHold(t *testing.T) {
	who := map[string]string{"X-User-Id": "buyer-1"}
	if rec := do(handler(&fakeStore{hold: store.Hold{ID: holdID, Status: "held"}}), "GET", "/v1/inventory/holds/"+holdID, "", who); rec.Code != 200 {
		t.Fatalf("get: %d", rec.Code)
	}
	if rec := do(handler(&fakeStore{getErr: store.ErrHoldNotFound}), "GET", "/v1/inventory/holds/"+holdID, "", who); rec.Code != 404 {
		t.Fatalf("someone else's hold must look missing: %d", rec.Code)
	}
	if rec := do(handler(&fakeStore{}), "DELETE", "/v1/inventory/holds/"+holdID, "", who); rec.Code != 204 {
		t.Fatalf("release: %d", rec.Code)
	}
	if rec := do(handler(&fakeStore{relErr: store.ErrHoldNotActive}), "DELETE", "/v1/inventory/holds/"+holdID, "", who); rec.Code != 409 {
		t.Fatalf("release twice: %d", rec.Code)
	}
	if rec := do(handler(&fakeStore{}), "DELETE", "/v1/inventory/holds/"+holdID, "", nil); rec.Code != 401 {
		t.Fatalf("release without identity: %d", rec.Code)
	}
}

func TestReadyzRequiresConsumerAndDatabase(t *testing.T) {
	consuming := false
	h := New(&fakeStore{}, Config{Logger: slog.New(slog.DiscardHandler), Consuming: func() bool { return consuming }})
	if rec := do(h, "GET", "/readyz", "", nil); rec.Code != 503 {
		t.Fatalf("consumer detached: %d", rec.Code)
	}
	consuming = true
	if rec := do(h, "GET", "/readyz", "", nil); rec.Code != 200 {
		t.Fatalf("all good: %d", rec.Code)
	}
	dbDown := New(&fakeStore{pingErr: errors.New("down")}, Config{Logger: slog.New(slog.DiscardHandler), Consuming: func() bool { return true }})
	if rec := do(dbDown, "GET", "/readyz", "", nil); rec.Code != 503 {
		t.Fatalf("database down: %d", rec.Code)
	}
}

func TestAvailability(t *testing.T) {
	f := &fakeStore{avail: store.Availability{
		EventID: eventID, Version: 42,
		Seats: map[string]string{"platea-A-2": "available", "platea-A-3": "held"},
		Zones: map[string]store.ZoneAvailability{"pista": {Available: 90}},
	}}
	rec := do(handler(f), "GET", "/v1/inventory/events/"+eventID+"/availability", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=1" {
		t.Errorf("Cache-Control = %q", cc)
	}
	body := rec.Body.String()
	for _, want := range []string{`"version":42`, `"platea-A-3":"held"`, `"pista":{"available":90}`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}
}

func TestAvailabilityNotFound(t *testing.T) {
	for name, c := range map[string]struct {
		path string
		err  error
	}{
		"not a uuid":       {"/v1/inventory/events/nope/availability", nil},
		"not materialised": {"/v1/inventory/events/" + eventID + "/availability", store.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(handler(&fakeStore{availErr: c.err}), "GET", c.path, "", nil)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestAvailabilityStoreFailure(t *testing.T) {
	rec := do(handler(&fakeStore{availErr: errors.New("db down")}), "GET", "/v1/inventory/events/"+eventID+"/availability", "", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestActiveHolds(t *testing.T) {
	f := &fakeStore{active: []store.Hold{{ID: holdID, EventID: eventID, SeatIDs: []string{"platea-A-2"}, Status: "held"}}}
	rec := do(handler(f), "GET", "/v1/inventory/holds?status=held", "", map[string]string{"X-User-Id": "buyer-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if f.activeFor != "buyer-1" {
		t.Errorf("listed holds for %q, want the caller", f.activeFor)
	}
	if !strings.Contains(rec.Body.String(), `"items":[{"holdId":"`+holdID) {
		t.Errorf("body %s", rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
}

func TestActiveHoldsEmptyIsAList(t *testing.T) {
	rec := do(handler(&fakeStore{}), "GET", "/v1/inventory/holds?status=held", "", map[string]string{"X-User-Id": "buyer-1"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestActiveHoldsRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		path    string
		headers map[string]string
		code    int
	}{
		"no caller identity": {"/v1/inventory/holds?status=held", nil, http.StatusUnauthorized},
		"another status":     {"/v1/inventory/holds?status=sold", map[string]string{"X-User-Id": "b"}, http.StatusBadRequest},
		"no status":          {"/v1/inventory/holds", map[string]string{"X-User-Id": "b"}, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			if rec := do(handler(&fakeStore{}), "GET", c.path, "", c.headers); rec.Code != c.code {
				t.Fatalf("status %d, want %d: %s", rec.Code, c.code, rec.Body)
			}
		})
	}
}
