package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Compose's made-up values: they open psp-sandbox and nothing else.
const (
	sandboxKey      = "sk_test_local_sandbox"
	sandboxSecret   = "whsec_local_sandbox"
	webhookPath     = "/v1/payments/webhooks/stripe"
	webhookPerBurst = "400" // GATEWAY_RATELIMIT_WEBHOOK_BURST in Compose
)

// composeLogs reads what these services logged in the last ten minutes.
func composeLogs(t *testing.T, services ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := append([]string{"compose", "logs", "--no-color", "--no-log-prefix", "--since", "10m"}, services...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	return string(out)
}

// settledBy lists who found out that a payment was paid, once for each time payments said so.
func settledBy(t *testing.T, paymentID string) []string {
	t.Helper()
	var by []string
	for line := range strings.Lines(composeLogs(t, "payments")) {
		var l struct {
			Msg       string `json:"msg"`
			PaymentID string `json:"payment_id"`
			By        string `json:"by"`
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.Msg == "payment settled" && l.PaymentID == paymentID {
			by = append(by, l.By)
		}
	}
	return by
}

// signedAt is the provider's signature header for a body sent at a given time.
func signedAt(secret string, body []byte, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}

func postWebhook(base string, body []byte, signature string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, base+webhookPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", signature)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp, resp.Body.Close()
}

// completedEvent is the webhook the provider would send for the session behind a payment page.
func completedEvent(t *testing.T, page string) []byte {
	t.Helper()
	root, session, _ := strings.Cut(page, "/pay/")
	resp, raw := do(t, http.MethodGet, root+"/v1/checkout/sessions/"+session, nil, bearer(sandboxKey))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read the session: %d", resp.StatusCode)
	}
	return mustJSON(t, map[string]any{
		"id": "evt_" + suffix(), "object": "event", "type": "checkout.session.completed", "livemode": false,
		"data": map[string]any{"object": json.RawMessage(raw)},
	})
}

// waitingOrder is an order for one seat whose buyer is on the provider's page.
func waitingOrder(t *testing.T, base, seat string) (buyer, event, holdID, orderID, page string) {
	t.Helper()
	event, buyer = publishedEvent(t, base), newBuyer(t, base)
	status, holdID, code, _ := placeHold(t, base, buyer, "webhook-hold", event, nil, seat)
	if status != http.StatusCreated {
		t.Fatalf("hold: %d %s", status, code)
	}
	resp, o, raw := placeCheckout(t, base, buyer, "webhook-checkout", holdID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("place: %d %s", resp.StatusCode, raw)
	}
	return buyer, event, holdID, o.OrderID, paymentPage(t, base, buyer, o.OrderID)
}

func paySilently(t *testing.T, page string) {
	t.Helper()
	if status, _ := press(t, page, "approve_silently"); status != http.StatusSeeOther {
		t.Fatalf("approve_silently: %d", status)
	}
}

// TestTheProvidersWebhook is phase 17 slice (b) through the real stack: what happens when the
// provider's webhook is copied, forged, lost or late.
func TestTheProvidersWebhook(t *testing.T) {
	base := gatewayURL(t)

	t.Run("forged ones change nothing, and twenty copies pay once", func(t *testing.T) {
		t.Parallel()
		buyer, _, _, orderID, page := waitingOrder(t, base, "platea-B-1")
		ws := orderSocket(t, base, buyer)
		paySilently(t, page) // so that every webhook here is one we send
		body, now := completedEvent(t, page), time.Now()

		for name, forged := range map[string]struct {
			body      []byte
			signature string
		}{
			"another secret": {body, signedAt("whsec_other", body, now)},
			"altered":        {bytes.Replace(body, []byte(`"livemode":false`), []byte(`"livemode":true`), 1), signedAt(sandboxSecret, body, now)},
			"old":            {body, signedAt(sandboxSecret, body, now.Add(-10*time.Minute))},
		} {
			resp, err := postWebhook(base, forged.body, forged.signature)
			if err != nil || resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s: %v %v, want 400", name, resp, err)
			}
			if got := resp.Header.Get("RateLimit-Limit"); got != webhookPerBurst {
				t.Fatalf("webhooks have their own budget: RateLimit-Limit %q, want %s", got, webhookPerBurst)
			}
		}
		_, b := do(t, http.MethodGet, base+"/v1/orders/"+orderID, nil, bearer(buyer))
		var o orderOut
		if _ = json.Unmarshal(b, &o); o.Status != "awaiting_payment" {
			t.Fatalf("after the forged webhooks: %s", b)
		}

		const copies = 20
		results := make([]string, copies)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range copies {
			wg.Go(func() {
				<-start
				resp, err := postWebhook(base, body, signedAt(sandboxSecret, body, time.Now()))
				if err != nil {
					results[i] = err.Error()
				} else if resp.StatusCode != http.StatusOK {
					results[i] = resp.Status
				}
			})
		}
		close(start)
		wg.Wait()
		for i, bad := range results {
			if bad != "" {
				t.Fatalf("copy %d: %s", i, bad)
			}
		}

		paid := orderEventually(t, base, buyer, orderID, "paid", 20*time.Second)
		if n := waitForOrder(t, ws, orderID); n["kind"] != "paid" {
			t.Fatalf("first notification: %v", n)
		}
		quiet := time.Now().Add(3 * time.Second)
		for time.Now().Before(quiet) {
			m, err := ws.next(time.Until(quiet))
			if err != nil {
				break // nothing else came
			}
			if n, ok := m["notification"].(map[string]any); ok && n["orderId"] == orderID {
				t.Fatalf("told twice: %v", n)
			}
		}
		if by := settledBy(t, paid.PaymentID); !slices.Equal(by, []string{"webhook"}) {
			t.Fatalf("settled by %v, want one webhook", by)
		}
	})

	t.Run("a lost one is found by asking the provider", func(t *testing.T) {
		t.Parallel()
		buyer, _, _, orderID, page := waitingOrder(t, base, "platea-B-1")
		paySilently(t, page)
		start := time.Now()
		paid := orderEventually(t, base, buyer, orderID, "paid", 30*time.Second)
		t.Logf("paid with its webhook lost → order paid: %s", time.Since(start))
		if by := settledBy(t, paid.PaymentID); !slices.Equal(by, []string{"check"}) {
			t.Fatalf("settled by %v, want the check", by)
		}
	})

	t.Run("money for seats already given back is refunded", func(t *testing.T) {
		t.Parallel()
		buyer, event, holdID, orderID, page := waitingOrder(t, base, "platea-B-1")
		if r, b := do(t, http.MethodDelete, base+"/v1/inventory/holds/"+holdID, nil, bearer(buyer)); r.StatusCode != http.StatusNoContent {
			t.Fatalf("release: %d %s", r.StatusCode, b)
		}
		// Someone else has the seat by the time the money arrives.
		other := newBuyer(t, base)
		if status, _, code, _ := placeHold(t, base, other, "webhook-other", event, nil, "platea-B-1"); status != http.StatusCreated {
			t.Fatalf("the seat given back: %d %s", status, code)
		}
		if status, _ := press(t, page, "approve"); status != http.StatusSeeOther {
			t.Fatalf("approve: %d", status)
		}
		orderEventually(t, base, buyer, orderID, "refunded", 20*time.Second)
		_, b := do(t, http.MethodGet, base+"/v1/orders/"+orderID, nil, bearer(buyer))
		var o struct {
			Refund struct {
				Cause string `json:"cause"`
			} `json:"refund"`
		}
		if _ = json.Unmarshal(b, &o); o.Refund.Cause != "hold_lapsed" {
			t.Fatalf("the refund must say the seats were gone: %s", b)
		}
	})
}
