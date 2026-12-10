package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

// mixedEvent publishes a layout v2 event: a seated "platea" (one row of 4
// at 3500) and a standing "pista" of the given capacity (1500 a place), with
// an optional purchase limit. It waits until inventory has it.
func mixedEvent(t *testing.T, base string, pista int, limits map[string]any) string {
	t.Helper()
	ev := map[string]any{
		"slug":     "e2e-mixed-" + suffix(),
		"name":     "E2E Mixed Show",
		"venue":    map[string]any{"name": "Teatro Sucre", "city": "Quito"},
		"startsAt": "2027-06-01T20:00:00-05:00",
		"currency": "USD",
		"seatMap": map[string]any{"blocks": []any{
			map[string]any{"kind": "seated", "id": "platea", "name": "Platea", "priceCents": 3500,
				"rows": []any{map[string]any{"label": "A", "seats": 4}}},
			map[string]any{"kind": "standing", "id": "pista", "name": "Pista", "priceCents": 1500, "capacity": pista},
		}},
	}
	if limits == nil {
		limits = map[string]any{"maxPerOrder": 10} // publishing asks for one since F3 slice d
	}
	ev["limits"] = limits
	resp, body := do(t, http.MethodPost, base+"/v1/events", ev, asOrganizer(t))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(body, &created)
	if resp, body := do(t, http.MethodPost, base+"/v1/events/"+created.ID+"/publish", nil, asOrganizer(t)); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}
	eventually(t, 20*time.Second, func() string {
		if r, _ := do(t, http.MethodGet, base+"/v1/inventory/events/"+created.ID+"/seats", nil, nil); r.StatusCode != http.StatusOK {
			return "inventory not ready: " + r.Status
		}
		return ""
	})
	return created.ID
}

type heldZone struct {
	ZoneID     string `json:"zoneId"`
	Quantity   int    `json:"quantity"`
	PriceCents int    `json:"priceCents"`
}

// placeHold holds seats and places and returns the status, the hold id and
// the error code and details, whichever came back.
func placeHold(t *testing.T, base, token, key, event string, zones []heldZone, seats ...string) (status int, holdID, code string, details json.RawMessage) {
	t.Helper()
	body := map[string]any{"eventId": event}
	if len(seats) > 0 {
		body["seatIds"] = seats
	}
	if len(zones) > 0 {
		zs := make([]map[string]any, len(zones))
		for i, z := range zones {
			zs[i] = map[string]any{"zoneId": z.ZoneID, "quantity": z.Quantity}
		}
		body["zones"] = zs
	}
	resp, raw := do(t, http.MethodPost, base+"/v1/inventory/holds", body, holdHeaders(token, key))
	var out struct {
		HoldID string `json:"holdId"`
		Error  struct {
			Code    string          `json:"code"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out.HoldID, out.Error.Code, out.Error.Details
}

func pistaLeft(t *testing.T, base, event string) int {
	t.Helper()
	_, b := do(t, http.MethodGet, base+"/v1/inventory/events/"+event+"/availability", nil, nil)
	var a struct {
		Zones map[string]struct {
			Available int `json:"available"`
		} `json:"zones"`
	}
	_ = json.Unmarshal(b, &a)
	return a.Zones["pista"].Available
}

// TestAMixedHoldIsPaidWithItsPlaces is phase 12's C4 through the real stack:
// a hold of 2 seats and 3 places, an order from it, the saga pays it, and
// the order and the zone counter say so.
func TestAMixedHoldIsPaidWithItsPlaces(t *testing.T) {
	base := gatewayURL(t)
	ev := mixedEvent(t, base, 50, nil)
	ana := newBuyer(t, base)

	status, holdID, code, _ := placeHold(t, base, ana, "d4-mixed", ev, []heldZone{{ZoneID: "pista", Quantity: 3}}, "platea-A-1", "platea-A-2")
	if status != http.StatusCreated {
		t.Fatalf("hold: %d %s", status, code)
	}
	if left := pistaLeft(t, base, ev); left != 47 {
		t.Fatalf("pista has %d left, want 47", left)
	}
	r, o, code := payHold(t, base, ana, "d4-mixed-pay", holdID, "tok_ok")
	if r.StatusCode != http.StatusCreated || o.TotalCents != 2*3500+3*1500 {
		t.Fatalf("order: %d %q %+v", r.StatusCode, code, o)
	}
	orderEventually(t, base, ana, o.OrderID, "paid", 20*time.Second)
	_, b := do(t, http.MethodGet, base+"/v1/orders/"+o.OrderID, nil, bearer(ana))
	var got struct {
		SeatIDs []string   `json:"seatIds"`
		Zones   []heldZone `json:"zones"`
	}
	_ = json.Unmarshal(b, &got)
	if len(got.SeatIDs) != 2 || len(got.Zones) != 1 || got.Zones[0] != (heldZone{ZoneID: "pista", Quantity: 3, PriceCents: 1500}) {
		t.Fatalf("paid order: %s", b)
	}
	if s := holdStatus(t, base, ana, holdID); s != "confirmed" {
		t.Fatalf("hold is %q, want confirmed", s)
	}
	if left := pistaLeft(t, base, ev); left != 47 {
		t.Fatalf("pista has %d left after the sale, want 47", left)
	}
}

// A zone that runs out answers 409 zone_unavailable with what is left,
// through the gateway, and takes nothing.
func TestAZoneSoldOut(t *testing.T) {
	base := gatewayURL(t)
	ev := mixedEvent(t, base, 3, nil)
	ana, bo := newBuyer(t, base), newBuyer(t, base)

	if status, _, code, _ := placeHold(t, base, ana, "d4-take-2", ev, []heldZone{{ZoneID: "pista", Quantity: 2}}); status != http.StatusCreated {
		t.Fatalf("ana: %d %s", status, code)
	}
	status, _, code, details := placeHold(t, base, bo, "d4-want-2", ev, []heldZone{{ZoneID: "pista", Quantity: 2}}, "platea-A-3")
	if status != http.StatusConflict || code != "zone_unavailable" {
		t.Fatalf("bo: %d %s", status, code)
	}
	var d struct {
		Zones []struct {
			ZoneID    string `json:"zoneId"`
			Available int    `json:"available"`
		} `json:"zones"`
	}
	if err := json.Unmarshal(details, &d); err != nil || len(d.Zones) != 1 || d.Zones[0].ZoneID != "pista" || d.Zones[0].Available != 1 {
		t.Fatalf("details: %s", details)
	}
	// Bo's seat was not taken either.
	if status, _, code, _ := placeHold(t, base, bo, "d4-seat-only", ev, nil, "platea-A-3"); status != http.StatusCreated {
		t.Fatalf("the seat should still be free: %d %s", status, code)
	}
}

// One per account through the gateway: an account racing itself gets one
// hold; a second ticket is over the limit; another account is unaffected.
func TestOnePerAccountThroughTheGateway(t *testing.T) {
	base := gatewayURL(t)
	ev := mixedEvent(t, base, 50, map[string]any{"onePerAccount": true})
	ana, bo := newBuyer(t, base), newBuyer(t, base)

	status, _, code, details := placeHold(t, base, ana, "d4-two-tickets", ev, []heldZone{{ZoneID: "pista", Quantity: 2}})
	if status != http.StatusUnprocessableEntity || code != "limit_exceeded" || string(details) != `{"limit":{"onePerAccount":true}}` {
		t.Fatalf("two tickets: %d %s %s", status, code, details)
	}

	const tries = 10
	statuses := make([]int, tries)
	codes := make([]string, tries)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range tries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			statuses[i], _, codes[i], _ = placeHold(t, base, ana, fmt.Sprintf("d4-race-%d", i), ev, []heldZone{{ZoneID: "pista", Quantity: 1}})
		}()
	}
	close(start)
	wg.Wait()
	won := 0
	for i, s := range statuses {
		switch {
		case s == http.StatusCreated:
			won++
		case s == http.StatusConflict && codes[i] == "one_per_account":
		default:
			t.Errorf("try %d: %d %s", i, s, codes[i])
		}
	}
	if won != 1 {
		t.Fatalf("%d holds won, want 1", won)
	}
	if status, _, code, _ := placeHold(t, base, bo, "d4-bo-one-place", ev, []heldZone{{ZoneID: "pista", Quantity: 1}}); status != http.StatusCreated {
		t.Fatalf("bo: %d %s", status, code)
	}
}
