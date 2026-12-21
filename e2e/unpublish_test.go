package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestAdminUnpublishesAnEvent is C22 and C24 end to end (F6 slice b): an
// admin takes a published event off sale through gateway → sidecar →
// catalog; catalog's outbox carries catalog.event.unpublished over
// JetStream to inventory, which releases the buyer's hold (the event's page
// hears the seat freed) and refuses new holds with 404. The audit log names
// the admin by the token's email. A republish reopens the event.
func TestAdminUnpublishesAnEvent(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	ev := publishedEvent(t, base)
	buyer := newBuyer(t, base)

	resp, b := do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-A-7"}}, holdHeaders(buyer, "unpub-"+suffix()))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hold: %d %s", resp.StatusCode, b)
	}
	var hold struct {
		HoldID string `json:"holdId"`
	}
	_ = json.Unmarshal(b, &hold)

	// A paid order before the unpublish (b5a): it keeps naming its event.
	_, pub := do(t, http.MethodGet, base+"/v1/events/"+ev, nil, nil)
	var public struct {
		Name     string `json:"name"`
		StartsAt string `json:"startsAt"`
		Venue    struct{ Name, City string }
	}
	_ = json.Unmarshal(pub, &public)
	payer := newBuyer(t, base)
	resp, b = do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-B-2"}}, holdHeaders(payer, "unpub-paid-"+suffix()))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hold to pay: %d %s", resp.StatusCode, b)
	}
	var paidHold struct {
		HoldID string `json:"holdId"`
	}
	_ = json.Unmarshal(b, &paidHold)
	r0, paid, code := payHold(t, base, payer, "unpub-pay-"+suffix(), paidHold.HoldID, "tok_ok")
	if r0.StatusCode != http.StatusCreated {
		t.Fatalf("order: %d %s", r0.StatusCode, code)
	}
	eventually(t, 15*time.Second, func() string {
		_, b := do(t, http.MethodGet, base+"/v1/orders/"+paid.OrderID, nil, bearer(payer))
		var o struct{ Status string }
		_ = json.Unmarshal(b, &o)
		if o.Status != "paid" {
			return "order " + o.Status
		}
		return ""
	})

	ws, status := dialWS(t, base, "/v1/notifications/events/"+ev+"/ws")
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("event channel: %d", status)
	}
	defer ws.close()
	if m, err := ws.next(10 * time.Second); err != nil || m["type"] != "ready" {
		t.Fatalf("first message %v, %v", m, err)
	}

	reason := map[string]any{"reason": "The venue cancelled the date (e2e)."}
	if err := validateContract("admin.unpublish", mustJSON(t, reason)); err != nil {
		t.Fatalf("the request body breaks C22: %v", err)
	}
	t.Run("buyers, members and anonymous callers cannot unpublish", func(t *testing.T) {
		for name, h := range map[string]map[string]string{"anonymous": nil, "buyer": bearer(buyer), "organizer": asOrganizer(t)} {
			want := http.StatusForbidden
			if h == nil {
				want = http.StatusUnauthorized
			}
			if r, b := do(t, http.MethodPost, base+"/v1/admin/events/"+ev+"/unpublish", reason, h); r.StatusCode != want {
				t.Errorf("%s: %d %s", name, r.StatusCode, b)
			}
		}
	})

	start := time.Now()
	r, b := do(t, http.MethodPost, base+"/v1/admin/events/"+ev+"/unpublish", reason, bearer(admin))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("unpublish: %d %s", r.StatusCode, b)
	}
	var off struct{ Status string }
	_ = json.Unmarshal(b, &off)
	if off.Status != "draft" {
		t.Fatalf("unpublished event: %s", b)
	}

	t.Run("the held seat is freed on the event's channel", func(t *testing.T) {
		_, took := waitForSeat(t, ws, "platea-A-7", "available")
		t.Logf("unpublish answered → seat freed on the socket: %v (since the request: %v)", took, time.Since(start))
		r, b := do(t, http.MethodGet, base+"/v1/inventory/holds/"+hold.HoldID, nil, bearer(buyer))
		var h struct{ Status string }
		_ = json.Unmarshal(b, &h)
		if r.StatusCode != http.StatusOK || h.Status != "released" {
			t.Fatalf("the buyer's hold: %d %s", r.StatusCode, b)
		}
	})
	t.Run("a paid order still names its event, as it was when placed", func(t *testing.T) {
		r, b := do(t, http.MethodGet, base+"/v1/orders/"+paid.OrderID, nil, bearer(payer))
		if r.StatusCode != http.StatusOK {
			t.Fatalf("the order: %d %s", r.StatusCode, b)
		}
		if err := validateContract("orders.order", b); err != nil {
			t.Fatalf("the order breaks C6: %v", err)
		}
		var o struct {
			Status string
			Event  *struct {
				Name     string `json:"name"`
				StartsAt string `json:"startsAt"`
				Venue    struct{ Name, City string }
			}
		}
		_ = json.Unmarshal(b, &o)
		if o.Status != "paid" || o.Event == nil {
			t.Fatalf("the paid order: %s", b)
		}
		got, want := *o.Event, public
		if got.Name != want.Name || got.Venue != want.Venue {
			t.Fatalf("the order's event %+v, the public one was %+v", got, want)
		}
		if g, err1 := time.Parse(time.RFC3339, got.StartsAt); err1 != nil {
			t.Fatalf("startsAt %q: %v", got.StartsAt, err1)
		} else if w, _ := time.Parse(time.RFC3339, want.StartsAt); !g.Equal(w) {
			t.Fatalf("startsAt %s, the public one was %s", got.StartsAt, want.StartsAt)
		}
	})
	t.Run("new holds are 404 and the public page is gone", func(t *testing.T) {
		r, b := do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-A-8"}}, holdHeaders(buyer, "unpub-after-"+suffix()))
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("hold after unpublish: %d %s", r.StatusCode, b)
		}
		if r, _ := do(t, http.MethodGet, base+"/v1/events/"+ev, nil, nil); r.StatusCode != http.StatusNotFound {
			t.Fatalf("public read: %d", r.StatusCode)
		}
	})
	t.Run("the audit log names the admin, the event and the reason", func(t *testing.T) {
		r, b := do(t, http.MethodGet, base+"/v1/admin/audit?event="+ev, nil, bearer(admin))
		var page struct {
			Items []struct {
				Action string
				Actor  struct{ Email string }
				Target struct{ ID string }
				Reason string
			}
		}
		_ = json.Unmarshal(b, &page)
		if r.StatusCode != http.StatusOK || len(page.Items) != 1 {
			t.Fatalf("audit: %d %s", r.StatusCode, b)
		}
		got := page.Items[0]
		if got.Action != "event.unpublished" || got.Actor.Email != adminCreds()["email"] || got.Target.ID != ev || got.Reason != reason["reason"] {
			t.Fatalf("audit row: %+v", got)
		}
		if r, _ := do(t, http.MethodGet, base+"/v1/admin/audit", nil, bearer(buyer)); r.StatusCode != http.StatusForbidden {
			t.Fatalf("a buyer reads the audit log: %d", r.StatusCode)
		}
		if r, b := do(t, http.MethodPost, base+"/v1/admin/events/"+ev+"/unpublish", reason, bearer(admin)); r.StatusCode != http.StatusConflict {
			t.Fatalf("unpublish a draft: %d %s", r.StatusCode, b)
		}
	})
	t.Run("a republish reopens the same seats", func(t *testing.T) {
		if r, b := do(t, http.MethodPost, base+"/v1/events/"+ev+"/publish", nil, asOrganizer(t)); r.StatusCode != http.StatusOK {
			t.Fatalf("republish: %d %s", r.StatusCode, b)
		}
		eventually(t, 20*time.Second, func() string {
			r, b := do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-A-7"}}, holdHeaders(buyer, "unpub-again-"+suffix()))
			if r.StatusCode != http.StatusCreated {
				return "hold after republish: " + r.Status + " " + string(b)
			}
			return ""
		})
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
