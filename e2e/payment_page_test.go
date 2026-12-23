package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const returnTo = "http://localhost:5173/es/orders/{orderId}"

type payableOrder struct {
	orderOut
	Payment *struct {
		URL       string `json:"url"`
		ExpiresAt string `json:"expiresAt"`
	} `json:"payment"`
}

// placeCheckout places an order for a hold that its buyer pays on the provider's page (C27).
func placeCheckout(t *testing.T, base, token, key, holdID string) (*http.Response, payableOrder, []byte) {
	t.Helper()
	body := map[string]any{"holdId": holdID, "checkout": map[string]any{"returnUrl": returnTo, "locale": "es"}}
	resp, raw := do(t, http.MethodPost, base+"/v1/orders", body, holdHeaders(token, key))
	var o payableOrder
	_ = json.Unmarshal(raw, &o)
	return resp, o, raw
}

// paymentPage waits for the order's link, as checkout does.
func paymentPage(t *testing.T, base, token, orderID string) string {
	t.Helper()
	var link string
	eventually(t, 10*time.Second, func() string {
		_, b := do(t, http.MethodGet, base+"/v1/orders/"+orderID, nil, bearer(token))
		var o payableOrder
		_ = json.Unmarshal(b, &o)
		if o.Payment == nil {
			return "no payment page yet, the order is " + o.Status
		}
		link = o.Payment.URL
		return ""
	})
	return link
}

// press sends one of the payment page's buttons, and returns where it redirects.
func press(t *testing.T, page, action string) (status int, location string) {
	t.Helper()
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.PostForm(page, url.Values{"action": {action}})
	if err != nil {
		t.Fatalf("payment page: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get("Location")
}

// TestAnOrderPaidOnTheProvidersPage is phase 17's C27 and C28 through the real stack: the order
// waits with a link only its buyer reads, a refused card can be tried again on the same page, the
// signed webhook pays the order, and the event's cancel gives the money back.
func TestAnOrderPaidOnTheProvidersPage(t *testing.T) {
	base := gatewayURL(t)
	admin := bearer(login(t, base, adminCreds()))
	ev := publishedEvent(t, base)
	ana, bo := newBuyer(t, base), newBuyer(t, base)
	status, holdID, code, _ := placeHold(t, base, ana, "c27-hold-ana", ev, nil, "platea-B-1", "platea-B-2")
	if status != http.StatusCreated {
		t.Fatalf("hold: %d %s", status, code)
	}

	resp, o, raw := placeCheckout(t, base, ana, "c27-checkout", holdID)
	if resp.StatusCode != http.StatusCreated || o.Status != "awaiting_payment" || o.Payment != nil {
		t.Fatalf("place: %d %s", resp.StatusCode, raw)
	}
	start := time.Now()
	page := paymentPage(t, base, ana, o.OrderID)
	t.Logf("order placed → payment page known: %s", time.Since(start))

	t.Run("another buyer never sees the link, and the list never carries it", func(t *testing.T) {
		if r, b := do(t, http.MethodGet, base+"/v1/orders/"+o.OrderID, nil, bearer(bo)); r.StatusCode != http.StatusNotFound {
			t.Fatalf("bo reads ana's order: %d %s", r.StatusCode, b)
		}
		_, b := do(t, http.MethodGet, base+"/v1/orders", nil, bearer(ana))
		if !strings.Contains(string(b), `"payable":true`) || strings.Contains(string(b), page) {
			t.Fatalf("ana's list: %s", b)
		}
	})

	t.Run("paying the same hold again names the waiting order", func(t *testing.T) {
		r, _, raw := placeCheckout(t, base, ana, "c27-again", holdID)
		if r.StatusCode != http.StatusConflict || !strings.Contains(string(raw), o.OrderID) {
			t.Fatalf("again: %d %s", r.StatusCode, raw)
		}
	})

	t.Run("a webhook nobody signed is refused at the gateway's route", func(t *testing.T) {
		r, b := do(t, http.MethodPost, base+"/v1/payments/webhooks/stripe", map[string]any{"id": "evt_forged"}, nil)
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("forged webhook: %d %s", r.StatusCode, b)
		}
		if r, b := do(t, http.MethodGet, base+"/v1/payments/healthz", nil, nil); r.StatusCode != http.StatusForbidden {
			t.Fatalf("another payments path: %d %s", r.StatusCode, b)
		}
	})

	t.Run("a refused card, then an approved one, on the same page", func(t *testing.T) {
		if status, _ := press(t, page, "refuse"); status >= 500 {
			t.Fatalf("refuse: %d", status)
		}
		if again := paymentPage(t, base, ana, o.OrderID); again != page {
			t.Fatal("a refused card must leave the same page open")
		}
		status, back := press(t, page, "approve")
		if want := strings.Replace(returnTo, "{orderId}", o.OrderID, 1) + "?payment=done"; status != http.StatusSeeOther || back != want {
			t.Fatalf("approve: %d, back to %q, want %q", status, back, want)
		}
		start := time.Now()
		paid := orderEventually(t, base, ana, o.OrderID, "paid", 20*time.Second)
		t.Logf("approved → order paid: %s", time.Since(start))
		if paid.PaymentID == "" {
			t.Fatalf("a paid order must name its payment: %+v", paid)
		}
		if _, b := do(t, http.MethodGet, base+"/v1/orders/"+o.OrderID, nil, bearer(ana)); strings.Contains(string(b), page) {
			t.Fatalf("a paid order still carries its link: %s", b)
		}
	})

	t.Run("the event's cancel refunds it through the provider", func(t *testing.T) {
		cancelEvent(t, base, ev, "The artist is ill.", admin)
		orderEventually(t, base, ana, o.OrderID, "refunded", 20*time.Second)
	})

	t.Run("the link is in no service's log", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Every service but the stand-in, which is the provider and owns the page.
		cmd := exec.CommandContext(ctx, "docker", "compose", "logs", "--no-color", "--since", "10m",
			"gateway", "orders", "orders-sidecar", "payments", "payments-sidecar", "notifier", "reporting", "nats")
		cmd.Dir = ".."
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), o.OrderID) {
			t.Fatalf("logs: %v, and they must name the order at least", err)
		}
		if session := page[strings.LastIndex(page, "/")+1:]; strings.Contains(string(out), session) {
			t.Fatal("a log carries the payment link")
		}
	})
}
