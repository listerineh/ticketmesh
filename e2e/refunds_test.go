package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type refundCounts struct{ Orders, Refunded, InProgress int }

func eventRefunds(t *testing.T, base, event string, admin map[string]string) refundCounts {
	t.Helper()
	r, b := do(t, http.MethodGet, base+"/v1/admin/events/"+event+"/refunds", nil, admin)
	var c refundCounts
	if r.StatusCode != http.StatusOK || json.Unmarshal(b, &c) != nil {
		t.Fatalf("refund counts: %d %s", r.StatusCode, b)
	}
	return c
}

// orderSocket opens the buyer's order notifications and waits for `ready`.
func orderSocket(t *testing.T, base, buyer string) *wsConn {
	t.Helper()
	ws, status := dialWS(t, base, "/v1/notifications/ws?ticket="+url.QueryEscape(wsTicket(t, base, buyer)))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("socket: %d", status)
	}
	t.Cleanup(ws.close)
	if m, err := ws.next(10 * time.Second); err != nil || m["type"] != "ready" {
		t.Fatalf("first message %v, %v", m, err)
	}
	return ws
}

func cancelEvent(t *testing.T, base, event, reason string, admin map[string]string) {
	t.Helper()
	if r, b := do(t, http.MethodPost, base+"/v1/admin/events/"+event+"/cancel", map[string]any{"reason": reason}, admin); r.StatusCode != http.StatusOK {
		t.Fatalf("cancel: %d %s", r.StatusCode, b)
	}
}

// refundsOnSocket reads the socket until `want` orders were refunded, then a
// little longer: a second message for any of them is a failure.
func refundsOnSocket(t *testing.T, ws *wsConn, want int, reason string) {
	t.Helper()
	seen := map[string]int{}
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		m, err := ws.next(time.Until(deadline))
		if err != nil {
			if len(seen) >= want {
				break // quiet after the last one, as it should be
			}
			t.Fatalf("%d of %d refunds on the socket: %v", len(seen), want, err)
		}
		n, ok := m["notification"].(map[string]any)
		if !ok || n["kind"] != "refunded" {
			continue
		}
		why, _ := n["refund"].(map[string]any)
		if why["cause"] != "event_cancelled" || why["message"] != reason {
			t.Fatalf("the refund does not say why: %v", n)
		}
		id, _ := n["orderId"].(string)
		if seen[id]++; seen[id] > 1 {
			t.Fatalf("order %s was told of its refund %d times", id, seen[id])
		}
		if len(seen) == want {
			deadline = time.Now().Add(2 * time.Second)
		}
	}
	if len(seen) != want {
		t.Fatalf("%d refunds on the socket, want %d", len(seen), want)
	}
}

// TestCancelRefundsItsOrders is C23 and C25 end to end (F6 slice c, task c4):
// catalog's cancel reaches orders, which refunds a paid order through payments
// and a free one with no payment. The buyer's socket says so once, with the
// admin's reason; the order says why; the counts are an admin's only.
func TestCancelRefundsItsOrders(t *testing.T) {
	base := gatewayURL(t)
	adminToken := login(t, base, adminCreds())
	admin := bearer(adminToken)
	owner, _ := newBusinessMember(t, base, adminToken)
	buyer := newBuyer(t, base)

	r, b := do(t, http.MethodPost, base+"/v1/events", event("e2e-refunds-"+suffix()), bearer(owner))
	var d draft
	if r.StatusCode != http.StatusCreated || json.Unmarshal(b, &d) != nil {
		t.Fatalf("create: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodPost, base+"/v1/events/"+d.ID+"/publish", nil, bearer(owner)); r.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", r.StatusCode, b)
	}
	eventually(t, 20*time.Second, func() string {
		if r, _ := do(t, http.MethodGet, base+"/v1/inventory/events/"+d.ID+"/seats", nil, nil); r.StatusCode != http.StatusOK {
			return "inventory not ready: " + r.Status
		}
		return ""
	})
	code := "FREE-" + strings.ToUpper(suffix())
	eventually(t, 20*time.Second, func() string { // waits for the event to reach promotions
		r, b := do(t, http.MethodPost, base+"/v1/business/events/"+d.ID+"/referrals", map[string]any{
			"code": code, "label": "Free", "discount": map[string]any{"kind": "fixed", "amountCents": 5000}, "maxTickets": 5,
		}, bearer(owner))
		if r.StatusCode != http.StatusCreated {
			return r.Status + " " + string(b)
		}
		return ""
	})

	_, paid := placeOrder(t, base, buyer, "refund-paid-"+suffix(), d.ID, "platea-A-1")
	orderEventually(t, base, buyer, paid.OrderID, "paid", 20*time.Second)
	status, hold, errCode, _ := placeHold(t, base, buyer, "refund-free-"+suffix(), d.ID, nil, "platea-A-2")
	if status != http.StatusCreated {
		t.Fatalf("hold: %d %s", status, errCode)
	}
	r, b = do(t, http.MethodPost, base+"/v1/orders", map[string]any{"holdId": hold, "referralCode": code, "expectedTotalCents": 0}, holdHeaders(buyer, "refund-free-pay-"+suffix()))
	var free orderOut
	_ = json.Unmarshal(b, &free)
	if r.StatusCode != http.StatusCreated || free.Status != "paid" || free.PaymentID != "" {
		t.Fatalf("free order: %d %s", r.StatusCode, b)
	}

	if c := eventRefunds(t, base, d.ID, admin); c != (refundCounts{Orders: 2}) {
		t.Fatalf("counts before the cancel: %+v", c)
	}
	refundsURL := base + "/v1/admin/events/" + d.ID + "/refunds"
	for name, h := range map[string]map[string]string{"anonymous": nil, "buyer": bearer(buyer), "business": bearer(owner)} {
		want := http.StatusForbidden
		if h == nil {
			want = http.StatusUnauthorized
		}
		if r, b := do(t, http.MethodGet, refundsURL, nil, h); r.StatusCode != want {
			t.Errorf("counts as %s: %d %s", name, r.StatusCode, b)
		}
	}

	ws := orderSocket(t, base, buyer)
	reason := "The artist is ill (e2e)."
	cancelEvent(t, base, d.ID, reason, admin)
	cancelEvent(t, base, d.ID, "again", admin) // refunds nothing twice
	refundsOnSocket(t, ws, 2, reason)

	for _, id := range []string{paid.OrderID, free.OrderID} {
		orderEventually(t, base, buyer, id, "refunded", 10*time.Second)
		_, b := do(t, http.MethodGet, base+"/v1/orders/"+id, nil, bearer(buyer))
		var o struct {
			Refund *struct{ Cause, Message string }
		}
		_ = json.Unmarshal(b, &o)
		if o.Refund == nil || o.Refund.Cause != "event_cancelled" || o.Refund.Message != reason {
			t.Fatalf("the order does not say why: %s", b)
		}
	}
	if c := eventRefunds(t, base, d.ID, admin); c != (refundCounts{Orders: 2, Refunded: 2}) {
		t.Fatalf("counts after the refunds: %+v", c)
	}
}

// post is do for goroutines, where t.Fatal is not allowed: a status other than
// 201 comes back as an error.
func post(url string, body any, headers map[string]string, out any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("POST %s: %d %s", url, resp.StatusCode, b)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// TestAHundredOrdersAreRefundedInTime is decision 11 of F6 slice (c): 100 paid
// orders refunded within 30 s of the cancel, each told once. Phase 17 slice (c)
// asks the same of orders paid on the provider's page, whose refunds are calls to
// it, and times how long the cancel leaves an open payment page taking money.
func TestAHundredOrdersAreRefundedInTime(t *testing.T) {
	t.Run("paid with tokens", func(t *testing.T) {
		hundredRefunds(t, map[string]any{"paymentToken": "tok_ok"})
	})
	t.Run("paid on the provider's page", func(t *testing.T) {
		hundredRefunds(t, map[string]any{"checkout": map[string]any{"returnUrl": returnTo, "locale": "en"}})
	})
}

func hundredRefunds(t *testing.T, payment map[string]any) {
	t.Helper()
	const orders, budget = 100, 30 * time.Second
	onPage := payment["checkout"] != nil
	placed := orders
	if onPage {
		placed++ // the last one is never paid: its page is open when the event is cancelled
	}
	base := gatewayURL(t)
	admin := bearer(login(t, base, adminCreds()))
	ev := mixedEvent(t, base, 200, nil)
	buyer := newBuyer(t, base)

	// Four at a time stays under the gateway's write limit (100 a second, burst 200).
	ids := make([]string, placed)
	place := func(i int) error {
		body := map[string]any{"eventId": ev, "zones": []any{map[string]any{"zoneId": "pista", "quantity": 1}}}
		var hold struct{ HoldID string }
		if err := post(base+"/v1/inventory/holds", body, holdHeaders(buyer, fmt.Sprintf("hundred-hold-%03d", i)), &hold); err != nil {
			return err
		}
		body = map[string]any{"holdId": hold.HoldID}
		maps.Copy(body, payment)
		var o orderOut
		err := post(base+"/v1/orders", body, holdHeaders(buyer, fmt.Sprintf("hundred-pay-%03d", i)), &o)
		ids[i] = o.OrderID
		return err
	}
	jobs, errs := make(chan int), make(chan error, placed)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if err := place(i); err != nil {
					errs <- err
				}
			}
		}()
	}
	for i := range placed {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var unpaid string
	if onPage {
		for _, id := range ids[:orders] {
			if status, _ := press(t, paymentPage(t, base, buyer, id), "approve"); status != http.StatusSeeOther {
				t.Fatalf("approve: %d", status)
			}
		}
		unpaid = paymentPage(t, base, buyer, ids[orders])
	}
	eventually(t, 60*time.Second, func() string {
		if c := eventRefunds(t, base, ev, admin); c.Orders != orders {
			return fmt.Sprintf("%d of %d orders paid", c.Orders, orders)
		}
		return ""
	})

	ws := orderSocket(t, base, buyer)
	reason := "The venue flooded (e2e)."
	start := time.Now()
	cancelEvent(t, base, ev, reason, admin)
	for unpaid != "" {
		// "bank" takes no money if the page is still open.
		if status, _ := press(t, unpaid, "bank"); status == http.StatusGone {
			t.Logf("open payment page closed %v after the cancel was asked for", time.Since(start).Round(time.Millisecond))
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the payment page is still open 10 s after the cancel")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for c := (refundCounts{}); c != (refundCounts{Orders: orders, Refunded: orders}); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > budget {
			t.Fatalf("not refunded within %v: %+v", budget, c)
		}
		c = eventRefunds(t, base, ev, admin)
	}
	took := time.Since(start)
	t.Logf("%d paid orders refunded %v after the cancel was asked for (budget %v)", orders, took.Round(time.Millisecond), budget)
	refundsOnSocket(t, ws, orders, reason)
}
