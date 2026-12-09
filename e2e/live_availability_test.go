package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// waitForSeat reads the channel until a change says seat is in state, and
// returns that change's seq.
func waitForSeat(t *testing.T, ws *wsConn, seat, state string) (float64, time.Duration) {
	t.Helper()
	start := time.Now()
	deadline := start.Add(10 * time.Second)
	for time.Now().Before(deadline) {
		m, err := ws.next(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for %s %s: %v", seat, state, err)
		}
		a, ok := m["availability"].(map[string]any)
		if !ok || m["type"] != "availability" {
			continue
		}
		if seats, _ := a["seats"].(map[string]any); seats[seat] == state {
			seq, _ := a["seq"].(float64)
			return seq, time.Since(start)
		}
	}
	t.Fatalf("no change for %s %s", seat, state)
	return 0, 0
}

// TestLiveAvailabilityThroughTheGateway is C3 end to end (TicketStudio task
// f3): an anonymous page opens the event's channel through gateway → sidecar
// → notifier, and each hold and release travels inventory → core NATS →
// notifier → the socket, numbered right after the seq the page read.
func TestLiveAvailabilityThroughTheGateway(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	buyer := newBuyer(t, base)
	path := "/v1/notifications/events/" + ev + "/ws"

	ws, status := dialWS(t, base, path) // no token, no ticket
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("anonymous upgrade through the gateway: %d", status)
	}
	defer ws.close()
	if m, err := ws.next(10 * time.Second); err != nil || m["type"] != "ready" {
		t.Fatalf("first message %v, %v", m, err)
	}

	// Ready first, then C2: no change can fall between the two.
	_, b := do(t, http.MethodGet, base+"/v1/inventory/events/"+ev+"/availability", nil, nil)
	var c2 struct {
		Seq float64 `json:"seq"`
	}
	if err := json.Unmarshal(b, &c2); err != nil {
		t.Fatalf("availability: %s", b)
	}

	var holdID string
	t.Run("a hold reaches the page in under a second, numbered next", func(t *testing.T) {
		body := map[string]any{"eventId": ev, "seatIds": []string{"platea-A-5"}}
		resp, b := do(t, http.MethodPost, base+"/v1/inventory/holds", body, holdHeaders(buyer, "live-"+suffix()))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("hold: %d %s", resp.StatusCode, b)
		}
		var h struct {
			HoldID string `json:"holdId"`
		}
		_ = json.Unmarshal(b, &h)
		holdID = h.HoldID
		seq, took := waitForSeat(t, ws, "platea-A-5", "held")
		if seq != c2.Seq+1 {
			t.Errorf("seq %v, want %v (C2 said %v)", seq, c2.Seq+1, c2.Seq)
		}
		if took > time.Second {
			t.Errorf("the change took %v to arrive", took)
		}
		t.Logf("hold answered → change on the socket: %v", took)
	})

	t.Run("a release follows with the next number", func(t *testing.T) {
		if r, b := do(t, http.MethodDelete, base+"/v1/inventory/holds/"+holdID, nil, bearer(buyer)); r.StatusCode >= 300 {
			t.Fatalf("release: %d %s", r.StatusCode, b)
		}
		if seq, _ := waitForSeat(t, ws, "platea-A-5", "available"); seq != c2.Seq+2 {
			t.Errorf("seq %v, want %v", seq, c2.Seq+2)
		}
	})

	t.Run("one client gets 4 channels per event, then 429", func(t *testing.T) {
		other := publishedEvent(t, base)
		p := "/v1/notifications/events/" + other + "/ws"
		var tabs []*wsConn
		defer func() {
			for _, c := range tabs {
				c.close()
			}
		}()
		for i := range 4 {
			c, status := dialWS(t, base, p)
			if status != http.StatusSwitchingProtocols {
				t.Fatalf("channel %d: %d", i+1, status)
			}
			tabs = append(tabs, c)
		}
		if _, status := dialWS(t, base, p); status != http.StatusTooManyRequests {
			t.Fatalf("fifth channel: %d, want 429", status)
		}
	})

	t.Run("an id that is not a UUID is refused", func(t *testing.T) {
		if _, status := dialWS(t, base, "/v1/notifications/events/nope/ws"); status != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", status)
		}
	})
}
