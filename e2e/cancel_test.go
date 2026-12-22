package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestAdminCancelsAnEvent is C23 end to end (F6 slice c, task c2): an admin
// cancels a published event through gateway → sidecar → catalog; the message
// catalog.event.cancelled reaches inventory, which releases the buyer's hold
// (the event's page hears the seat freed) and refuses new ones. The event's
// public page answers 200 and says why; no list has it; nothing reopens it.
// The refunds of its paid orders are in refunds_test.go.
func TestAdminCancelsAnEvent(t *testing.T) {
	base := gatewayURL(t)
	admin := bearer(login(t, base, adminCreds()))
	ev := publishedEvent(t, base)
	buyer := newBuyer(t, base)

	resp, b := do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-A-7"}}, holdHeaders(buyer, "cancel-"+suffix()))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hold: %d %s", resp.StatusCode, b)
	}
	var hold struct {
		HoldID string `json:"holdId"`
	}
	_ = json.Unmarshal(b, &hold)

	ws, status := dialWS(t, base, "/v1/notifications/events/"+ev+"/ws")
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("event channel: %d", status)
	}
	defer ws.close()
	if m, err := ws.next(10 * time.Second); err != nil || m["type"] != "ready" {
		t.Fatalf("first message %v, %v", m, err)
	}

	cancelURL := base + "/v1/admin/events/" + ev + "/cancel"
	reason := map[string]any{"reason": "The artist is ill (e2e)."}
	if err := validateContract("admin.cancel", mustJSON(t, reason)); err != nil {
		t.Fatalf("the request body breaks C23: %v", err)
	}
	t.Run("buyers, members and anonymous callers cannot cancel", func(t *testing.T) {
		for name, h := range map[string]map[string]string{"anonymous": nil, "buyer": bearer(buyer), "organizer": asOrganizer(t)} {
			want := http.StatusForbidden
			if h == nil {
				want = http.StatusUnauthorized
			}
			if r, b := do(t, http.MethodPost, cancelURL, reason, h); r.StatusCode != want {
				t.Errorf("%s: %d %s", name, r.StatusCode, b)
			}
		}
	})

	type event struct {
		Status       string
		Version      int
		Cancellation *struct{ At, Reason string }
	}
	start := time.Now()
	r, b := do(t, http.MethodPost, cancelURL, reason, admin)
	var off event
	_ = json.Unmarshal(b, &off)
	if r.StatusCode != http.StatusOK || off.Status != "cancelled" || off.Cancellation == nil || off.Cancellation.Reason != reason["reason"] {
		t.Fatalf("cancel: %d %s", r.StatusCode, b)
	}

	t.Run("the held seat is freed on the event's channel", func(t *testing.T) {
		_, took := waitForSeat(t, ws, "platea-A-7", "available")
		t.Logf("cancel answered → seat freed on the socket: %v (since the request: %v)", took, time.Since(start))
		r, b := do(t, http.MethodGet, base+"/v1/inventory/holds/"+hold.HoldID, nil, bearer(buyer))
		var h struct{ Status string }
		_ = json.Unmarshal(b, &h)
		if r.StatusCode != http.StatusOK || h.Status != "released" {
			t.Fatalf("the buyer's hold: %d %s", r.StatusCode, b)
		}
	})
	t.Run("new holds are 404; the public page says it was cancelled; the list has it no more", func(t *testing.T) {
		r, b := do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-A-8"}}, holdHeaders(buyer, "cancel-after-"+suffix()))
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("hold after the cancel: %d %s", r.StatusCode, b)
		}
		r, b = do(t, http.MethodGet, base+"/v1/events/"+ev, nil, nil)
		var public event
		_ = json.Unmarshal(b, &public)
		if r.StatusCode != http.StatusOK || public.Status != "cancelled" || public.Cancellation == nil || *public.Cancellation != *off.Cancellation {
			t.Fatalf("public read: %d %s", r.StatusCode, b)
		}
		for cursor := ""; ; {
			r, b := do(t, http.MethodGet, base+"/v1/events?limit=100"+cursor, nil, nil)
			var page struct {
				Items      []struct{ ID, Status string }
				NextCursor *string
			}
			_ = json.Unmarshal(b, &page)
			if r.StatusCode != http.StatusOK {
				t.Fatalf("list: %d %s", r.StatusCode, b)
			}
			for _, e := range page.Items {
				if e.ID == ev || e.Status != "published" {
					t.Fatalf("the public list has %+v", e)
				}
			}
			if page.NextCursor == nil {
				break
			}
			cursor = "&cursor=" + *page.NextCursor
		}
	})
	t.Run("a second cancel answers the same event, and nothing publishes it again", func(t *testing.T) {
		r, b := do(t, http.MethodPost, cancelURL, map[string]any{"reason": "another"}, admin)
		var again event
		_ = json.Unmarshal(b, &again)
		if r.StatusCode != http.StatusOK || again.Version != off.Version || again.Cancellation == nil || *again.Cancellation != *off.Cancellation {
			t.Fatalf("second cancel: %d %s", r.StatusCode, b)
		}
		if r, b := do(t, http.MethodPost, base+"/v1/events/"+ev+"/publish", nil, asOrganizer(t)); r.StatusCode != http.StatusConflict {
			t.Fatalf("publish a cancelled event: %d %s", r.StatusCode, b)
		}
		r, b = do(t, http.MethodGet, base+"/v1/admin/audit?event="+ev, nil, admin)
		var page struct {
			Items []struct{ Action, Reason string }
		}
		_ = json.Unmarshal(b, &page)
		if r.StatusCode != http.StatusOK || len(page.Items) != 1 || page.Items[0].Action != "event.cancelled" || page.Items[0].Reason != reason["reason"] {
			t.Fatalf("audit: %d %s", r.StatusCode, b)
		}
	})
}
