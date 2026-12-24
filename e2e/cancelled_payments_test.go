package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// problemsPage reads the newest problems, and how many declined cards the last 7 days had.
func problemsPage(t *testing.T, base string, admin map[string]string) (items []problem, declined int) {
	t.Helper()
	r, b := do(t, http.MethodGet, base+"/v1/admin/reports/problems?limit=100", nil, admin)
	var page struct {
		FailedPayments struct {
			Rows []struct {
				Reason string
				Count  int
			}
		}
		Items []problem
	}
	if r.StatusCode != http.StatusOK || json.Unmarshal(b, &page) != nil {
		t.Fatalf("problems: %d %s", r.StatusCode, b)
	}
	for _, row := range page.FailedPayments.Rows {
		if row.Reason == "declined" {
			declined += row.Count
		}
	}
	return page.Items, declined
}

// refundAtTheProvider is what the owner does from the provider's dashboard after a refund failed.
func refundAtTheProvider(t *testing.T, page string) {
	t.Helper()
	root, session, _ := strings.Cut(page, "/pay/")
	r, b := do(t, http.MethodGet, root+"/v1/checkout/sessions/"+session, nil, bearer(sandboxKey))
	var s struct {
		PaymentIntent string `json:"payment_intent"`
	}
	if r.StatusCode != http.StatusOK || json.Unmarshal(b, &s) != nil || s.PaymentIntent == "" {
		t.Fatalf("read the session: %d", r.StatusCode)
	}
	req, err := http.NewRequest(http.MethodPost, root+"/v1/refunds", strings.NewReader(url.Values{"payment_intent": {s.PaymentIntent}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+sandboxKey)
	req.Header.Set("Idempotency-Key", "e2e-"+suffix())
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refund: %d", resp.StatusCode)
	}
}

// TestACancelledEventStopsTakingMoney is phase 17 slice (c) through the real stack: one buyer is on
// the payment page when the event is cancelled, another's refund waits at the provider, and a
// third's comes back. Problems counts the refused cards and lists the refund a person must make.
func TestACancelledEventStopsTakingMoney(t *testing.T) {
	base := gatewayURL(t)
	admin := bearer(login(t, base, adminCreds()))
	ev := publishedEvent(t, base)
	order := func(seat string) (buyer, orderID, page string) {
		t.Helper()
		buyer = newBuyer(t, base)
		status, hold, code, _ := placeHold(t, base, buyer, "cancelled-hold", ev, nil, seat)
		if status != http.StatusCreated {
			t.Fatalf("hold: %d %s", status, code)
		}
		resp, o, raw := placeCheckout(t, base, buyer, "cancelled-checkout", hold)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("place: %d %s", resp.StatusCode, raw)
		}
		return buyer, o.OrderID, paymentPage(t, base, buyer, o.OrderID)
	}
	ana, anas, anasPage := order("platea-A-1")
	bo, bos, bosPage := order("platea-A-2")
	cy, cys, cysPage := order("platea-A-3")

	_, before := problemsPage(t, base, admin)
	const refused = 3
	for range refused {
		if status, _ := press(t, anasPage, "refuse"); status != http.StatusOK {
			t.Fatalf("refuse: %d", status)
		}
	}
	for page, action := range map[string]string{bosPage: "approve_refund_waits", cysPage: "approve_refund_fails"} {
		if status, _ := press(t, page, action); status != http.StatusSeeOther {
			t.Fatalf("%s: %d", action, status)
		}
	}
	orderEventually(t, base, bo, bos, "paid", 20*time.Second)
	orderEventually(t, base, cy, cys, "paid", 20*time.Second)

	start := time.Now()
	cancelEvent(t, base, ev, "The artist is ill.", admin)

	// The provider holds this refund for 3 s: "refunded" any sooner would be a promise, not a fact.
	orderEventually(t, base, bo, bos, "refunding", 10*time.Second)
	orderEventually(t, base, bo, bos, "refunded", 20*time.Second)
	if took := time.Since(start); took < 3*time.Second {
		t.Fatalf("refunded after %s, before the provider said so", took)
	}

	orderEventually(t, base, ana, anas, "expired", 10*time.Second)
	eventually(t, 10*time.Second, func() string {
		// "bank" takes no money if the page is still open.
		if status, _ := press(t, anasPage, "bank"); status != http.StatusGone {
			return fmt.Sprintf("the payment page still answers %d", status)
		}
		return ""
	})

	listed := func() bool {
		items, _ := problemsPage(t, base, admin)
		for _, p := range items {
			if p.Kind == "refund_unfinished" && p.OrderID != nil && (*p.OrderID == bos || *p.OrderID == anas) {
				t.Fatalf("a refund that ended well, or never was, is a problem: %+v", p)
			}
		}
		for _, p := range items {
			if p.Kind == "refund_unfinished" && p.OrderID != nil && *p.OrderID == cys {
				return true
			}
		}
		return false
	}
	eventually(t, 20*time.Second, func() string {
		if !listed() {
			return "the failed refund is not in Problems"
		}
		return ""
	})
	refundAtTheProvider(t, cysPage)
	eventually(t, 20*time.Second, func() string {
		if listed() {
			return "the refund was made again and is still in Problems"
		}
		return ""
	})
	// The buyer was told once, and nothing about the failure changes it.
	orderEventually(t, base, cy, cys, "refunded", 5*time.Second)

	eventually(t, 10*time.Second, func() string {
		if _, now := problemsPage(t, base, admin); now < before+refused {
			return fmt.Sprintf("%d declined cards, %d before %d more", now, before, refused)
		}
		return ""
	})
}
