package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

// Producer side of the HTTP contract TicketStudio reads (contracts/http, slice g): every answer
// inventory gives on the routes TicketStudio calls validates against the committed schema. The
// store is a fake filled the way the real one fills it; the Go e2e checks the real answers.
var (
	httpContracts = filepath.Join("..", "..", "..", "contracts", "http")
	compiled      sync.Map
)

func expectContract(t *testing.T, name string, body []byte) {
	t.Helper()
	s, ok := compiled.Load(name)
	if !ok {
		raw, err := os.ReadFile(filepath.Join(httpContracts, name+".v1.schema.json"))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		if err := c.AddResource(name, doc); err != nil {
			t.Fatal(err)
		}
		if s, err = c.Compile(name); err != nil {
			t.Fatal(err)
		}
		compiled.Store(name, s)
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("%s: not JSON: %s", name, body)
	}
	if err := s.(*jsonschema.Schema).Validate(v); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, body)
	}
}

func fullHold() store.Hold {
	return store.Hold{
		ID: holdID, EventID: eventID, SeatIDs: []string{"main-A-1"}, Status: "held",
		ExpiresAt: time.Unix(1_800_000_600, 0).UTC(),
		Seats:     []store.HeldSeat{{ID: "main-A-1", PriceCents: 3500}},
		Zones:     []store.HeldZone{{ZoneID: "pista", Quantity: 2, PriceCents: 1500}},
		Currency:  "USD", TotalCents: 6500,
	}
}

// placed answers a new hold the way the real store does (store/holds.go fillPricing): prices,
// currency, total, and empty lists rather than null.
type placed struct{ *fakeStore }

func (p placed) PlaceHold(ctx context.Context, r store.HoldRequest, now time.Time) (store.Hold, bool, error) {
	if _, _, err := p.fakeStore.PlaceHold(ctx, r, now); err != nil {
		return store.Hold{}, false, err
	}
	return fullHold(), false, nil
}

func TestAnswersKeepTheHTTPContract(t *testing.T) {
	f := &fakeStore{
		sum: store.Summary{EventID: eventID, Capacity: 32, Total: 30, Available: 28, Held: 1, Sold: 1,
			Sections: []store.SectionSummary{{Section: "main", Total: 30, Available: 28, Held: 1, Sold: 1}}},
		avail: store.Availability{EventID: eventID, Version: 7, Seq: 41,
			Seats: map[string]string{"main-A-1": "held", "main-A-2": "available", "main-A-3": "sold"},
			Zones: map[string]store.ZoneAvailability{"pista": {Available: 118}}},
		hold:   fullHold(),
		active: []store.Hold{fullHold()},
	}
	h := New(placed{f}, Config{Logger: slog.New(slog.DiscardHandler), HoldTTL: 10 * time.Minute, Now: func() time.Time { return time.Unix(1_800_000_000, 0) }})
	for _, c := range []struct{ name, method, path, body string }{
		{"inventory.seats", "GET", "/v1/inventory/events/" + eventID + "/seats", ""},
		{"inventory.availability", "GET", "/v1/inventory/events/" + eventID + "/availability", ""},
		{"inventory.hold", "POST", "/v1/inventory/holds", body},
		{"inventory.hold", "GET", "/v1/inventory/holds/" + holdID, ""},
		{"inventory.active-holds", "GET", "/v1/inventory/holds?status=held", ""},
	} {
		rec := do(h, c.method, c.path, c.body, buyer)
		if rec.Code >= 300 {
			t.Fatalf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
		expectContract(t, c.name, rec.Body.Bytes())
	}
	empty := do(handler(&fakeStore{}), "GET", "/v1/inventory/holds?status=held", "", buyer)
	expectContract(t, "inventory.active-holds", empty.Body.Bytes())
}

func TestErrorsKeepTheHTTPContract(t *testing.T) {
	for _, c := range []struct {
		store   *fakeStore
		details string
	}{
		{&fakeStore{holdErr: &store.UnavailableError{Seats: []string{"main-A-2"}}}, "error.seats-unavailable"},
		{&fakeStore{holdErr: &store.ZoneUnavailableError{Zones: []store.ZoneShort{{ZoneID: "pista", Available: 2}}}}, "error.zone-unavailable"},
		{&fakeStore{holdErr: &store.LimitExceededError{Limit: store.Limits{MaxPerOrder: &four}}}, "error.limit-exceeded"},
		{&fakeStore{holdErr: store.ErrNotFound}, ""},
		{&fakeStore{holdErr: store.ErrOnePerAccount}, ""},
	} {
		rec := do(handler(c.store), "POST", "/v1/inventory/holds", body, buyer)
		expectContract(t, "error", rec.Body.Bytes())
		if c.details != "" {
			var env struct {
				Error struct{ Details json.RawMessage } `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			expectContract(t, c.details, env.Error.Details)
		}
	}
	for _, path := range []string{"/v1/inventory/events/x/availability", "/v1/inventory/holds/" + holdID} {
		expectContract(t, "error", do(handler(&fakeStore{availErr: store.ErrNotFound, getErr: store.ErrHoldNotFound}), "GET", path, "", buyer).Body.Bytes())
	}
	expectContract(t, "error", do(handler(&fakeStore{}), "POST", "/v1/inventory/holds", body, nil).Body.Bytes())
}
