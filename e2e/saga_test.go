package e2e

import (
	"net/http"
	"testing"
	"time"
)

// TestPaymentSaga is the phase 7 flow through the real stack: the order is
// placed over HTTP, everything after that is events over NATS
// (orders.order.placed -> payments -> payments.payment.* -> orders) and gRPC
// calls to inventory. The simulated provider decides by the client's token.
func TestPaymentSaga(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)

	cases := []struct {
		name, token, seat, status, reason string
		sold                              int
		within                            time.Duration
	}{
		{"approved: seats sold, order paid", "tok_ok", "platea-A-1", "paid", "", 1, 20 * time.Second},
		{"declined: hold released, order cancelled", "tok_declined", "platea-A-2", "cancelled", "declined", 0, 20 * time.Second},
		{"no token: refused as invalid_token", "", "platea-A-3", "cancelled", "invalid_token", 0, 20 * time.Second},
		// Two transient failures: redelivered after 1 s and 5 s of backoff, then approved.
		{"flaky provider: retried, then paid", "tok_flaky", "platea-A-4", "paid", "", 1, 40 * time.Second},
	}
	// The group returns only when every parallel case inside it has finished.
	t.Run("each token", func(t *testing.T) {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				buyer := newBuyer(t, base)
				r, o := placeOrderPaying(t, base, buyer, "saga-"+c.seat, ev, c.token, c.seat)
				if r.StatusCode != http.StatusCreated || o.Status != "awaiting_payment" {
					t.Fatalf("place: %d %+v", r.StatusCode, o)
				}
				final := orderEventually(t, base, buyer, o.OrderID, c.status, c.within)
				if final.CancellationReason != c.reason {
					t.Fatalf("cancellation reason %q, want %q", final.CancellationReason, c.reason)
				}
				if c.status == "paid" && final.PaymentID == "" {
					t.Fatalf("a paid order must name its payment: %+v", final)
				}
			})
		}
	})

	t.Run("inventory agrees: approved seats sold, refused seats free again", func(t *testing.T) {
		if sum := seats(t, base, ev); sum.Sold != 2 || sum.Held != 0 {
			t.Fatalf("seats after the saga: %+v", sum)
		}
	})
}
