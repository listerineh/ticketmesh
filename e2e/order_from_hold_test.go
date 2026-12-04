package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// payHold places an order for the buyer's own hold (C5): no second hold, the
// order starts at awaiting_payment and the saga pays it.
func payHold(t *testing.T, base, token, key, holdID, paymentToken string) (*http.Response, orderOut, string) {
	t.Helper()
	body := map[string]any{"holdId": holdID, "paymentToken": paymentToken}
	resp, raw := do(t, http.MethodPost, base+"/v1/orders", body, holdHeaders(token, key))
	var o orderOut
	_ = json.Unmarshal(raw, &o)
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	return resp, o, e.Error.Code
}

func holdStatus(t *testing.T, base, token, holdID string) string {
	t.Helper()
	_, b := do(t, http.MethodGet, base+"/v1/inventory/holds/"+holdID, nil, bearer(token))
	var h struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(b, &h)
	return h.Status
}

// TestOrderFromTheBuyersHold is phase 12's C5 through the real stack: the
// buyer holds with a countdown, a declined card cancels the order but keeps
// the hold, and another card on the same hold pays it.
func TestOrderFromTheBuyersHold(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	ana, bo := newBuyer(t, base), newBuyer(t, base)

	resp, b := do(t, http.MethodPost, base+"/v1/inventory/holds",
		map[string]any{"eventId": ev, "seatIds": []string{"platea-B-1", "platea-B-2"}}, holdHeaders(ana, "c5-hold-ana"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hold: %d %s", resp.StatusCode, b)
	}
	var h struct {
		HoldID string `json:"holdId"`
	}
	_ = json.Unmarshal(b, &h)

	t.Run("another buyer's hold is not found", func(t *testing.T) {
		r, _, code := payHold(t, base, bo, "c5-bo-attempt", h.HoldID, "tok_ok")
		if r.StatusCode != http.StatusNotFound || code != "hold_not_found" {
			t.Fatalf("bo: %d %q", r.StatusCode, code)
		}
	})

	t.Run("a declined card cancels the order and keeps the hold", func(t *testing.T) {
		r, o, _ := payHold(t, base, ana, "c5-declined", h.HoldID, "tok_declined")
		if r.StatusCode != http.StatusCreated || o.Status != "awaiting_payment" || o.HoldID != h.HoldID || o.TotalCents != 10000 {
			t.Fatalf("place: %d %+v", r.StatusCode, o)
		}
		final := orderEventually(t, base, ana, o.OrderID, "cancelled", 20*time.Second)
		if final.CancellationReason != "declined" {
			t.Fatalf("reason %q", final.CancellationReason)
		}
		if s := holdStatus(t, base, ana, h.HoldID); s != "held" {
			t.Fatalf("hold after decline is %q, want held", s)
		}
	})

	t.Run("another card on the same hold pays it", func(t *testing.T) {
		r, o, _ := payHold(t, base, ana, "c5-card-ok", h.HoldID, "tok_ok")
		if r.StatusCode != http.StatusCreated || o.Status != "awaiting_payment" {
			t.Fatalf("place: %d %+v", r.StatusCode, o)
		}
		final := orderEventually(t, base, ana, o.OrderID, "paid", 20*time.Second)
		if final.PaymentID == "" {
			t.Fatalf("a paid order must name its payment: %+v", final)
		}
		if s := holdStatus(t, base, ana, h.HoldID); s != "confirmed" {
			t.Fatalf("hold after payment is %q, want confirmed", s)
		}
		if sum := seats(t, base, ev); sum.Sold != 2 || sum.Held != 0 {
			t.Fatalf("seats after payment: %+v", sum)
		}

		replay, again, _ := payHold(t, base, ana, "c5-card-ok", h.HoldID, "tok_ok")
		if replay.StatusCode != http.StatusOK || replay.Header.Get("Idempotent-Replayed") != "true" || again.OrderID != o.OrderID {
			t.Fatalf("replay: %d %+v", replay.StatusCode, again)
		}
	})

	t.Run("a paid hold cannot be paid again", func(t *testing.T) {
		r, _, code := payHold(t, base, ana, "c5-pay-again", h.HoldID, "tok_ok")
		if r.StatusCode != http.StatusConflict || code != "hold_not_active" {
			t.Fatalf("again: %d %q", r.StatusCode, code)
		}
	})
}
