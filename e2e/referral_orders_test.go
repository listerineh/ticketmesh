package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

type quoteOut struct {
	HoldID        string `json:"holdId"`
	SubtotalCents int    `json:"subtotalCents"`
	DiscountCents int    `json:"discountCents"`
	TotalCents    int    `json:"totalCents"`
	Currency      string `json:"currency"`
	Referral      *struct {
		Code       string `json:"code"`
		Label      string `json:"label"`
		CapReached bool   `json:"capReached"`
	} `json:"referral"`
}

type pricedOrder struct {
	orderOut
	SubtotalCents int `json:"subtotalCents"`
	DiscountCents int `json:"discountCents"`
	Referral      *struct {
		Code  string `json:"code"`
		Label string `json:"label"`
	} `json:"referral"`
}

// TestOrdersPricedWithAReferralCode is phase 15 slice c (C18) through the real
// stack: gateway → orders → promotions (with a service token) → inventory.
// A quote reserves nothing; an order freezes its price and reserves its
// tickets against the code's cap; a code that does not apply is ignored; a
// changed price is refused; a free order is paid with no payment; a declined
// card gives the code's tickets back; and the results (C19) count each paid
// order with its code once.
func TestOrdersPricedWithAReferralCode(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	owner, _ := newBusinessMember(t, base, admin)

	r, b := do(t, http.MethodPost, base+"/v1/events", event("e2e-c18-"+suffix()), bearer(owner))
	var d draft
	if r.StatusCode != http.StatusCreated || json.Unmarshal(b, &d) != nil {
		t.Fatalf("create: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodPost, base+"/v1/events/"+d.ID+"/publish", nil, bearer(owner)); r.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", r.StatusCode, b)
	}
	ev := d.ID
	referrals := base + "/v1/business/events/" + ev + "/referrals"
	newCode := func(prefix string, discount map[string]any, maxTickets int) string {
		t.Helper()
		c := prefix + "-" + strings.ToUpper(suffix())
		body := map[string]any{"code": c, "label": "Radio " + prefix, "discount": discount, "maxTickets": maxTickets}
		// The first code waits for catalog.event.published to reach promotions.
		eventually(t, 20*time.Second, func() string {
			r, b := do(t, http.MethodPost, referrals, body, bearer(owner))
			if r.StatusCode != http.StatusCreated {
				return r.Status + " " + string(b)
			}
			return ""
		})
		return c
	}
	eventually(t, 20*time.Second, func() string {
		if r, _ := do(t, http.MethodGet, base+"/v1/inventory/events/"+ev+"/seats", nil, nil); r.StatusCode != http.StatusOK {
			return "inventory not ready: " + r.Status
		}
		return ""
	})
	pct := newCode("PCT", map[string]any{"kind": "percent", "percent": 20}, 50)
	free := newCode("FREE", map[string]any{"kind": "fixed", "amountCents": 5000}, 50)
	off := newCode("OFF", map[string]any{"kind": "percent", "percent": 50}, 50)
	capped := newCode("CAP", map[string]any{"kind": "percent", "percent": 10}, 3)
	if r, b := do(t, http.MethodPatch, referrals+"/"+off, map[string]any{"active": false}, bearer(owner)); r.StatusCode != http.StatusOK {
		t.Fatalf("turn off: %d %s", r.StatusCode, b)
	}
	used := func(code string) bool {
		t.Helper()
		_, b := do(t, http.MethodGet, referrals+"?limit=50", nil, bearer(owner))
		var p struct {
			Items []struct {
				Code string `json:"code"`
				Used bool   `json:"used"`
			} `json:"items"`
		}
		_ = json.Unmarshal(b, &p)
		for _, it := range p.Items {
			if it.Code == code {
				return it.Used
			}
		}
		t.Fatalf("code %s not listed: %s", code, b)
		return false
	}

	buyer := newBuyer(t, base)
	row := 0
	hold := func(n int) string {
		t.Helper()
		row++
		seatIDs := make([]string, n)
		for i := range seatIDs {
			seatIDs[i] = fmt.Sprintf("platea-A-%d", row*2+i-1)
		}
		r, b := do(t, http.MethodPost, base+"/v1/inventory/holds",
			map[string]any{"eventId": ev, "seatIds": seatIDs}, holdHeaders(buyer, "c18-hold-"+suffix()))
		var h struct {
			HoldID string `json:"holdId"`
		}
		if r.StatusCode != http.StatusCreated || json.Unmarshal(b, &h) != nil {
			t.Fatalf("hold %v: %d %s", seatIDs, r.StatusCode, b)
		}
		return h.HoldID
	}
	quote := func(holdID, code string) quoteOut {
		t.Helper()
		body := map[string]any{"holdId": holdID, "referralCode": code}
		mustKeep(t, "orders.quote-request", body) // what TicketStudio's BFF sends
		r, b := do(t, http.MethodPost, base+"/v1/orders/quote", body, bearer(buyer))
		var q quoteOut
		if r.StatusCode != http.StatusOK || json.Unmarshal(b, &q) != nil {
			t.Fatalf("quote: %d %s", r.StatusCode, b)
		}
		return q
	}
	order := func(body map[string]any) (*http.Response, pricedOrder, []byte) {
		t.Helper()
		mustKeep(t, "orders.order-from-hold", body)
		r, b := do(t, http.MethodPost, base+"/v1/orders", body, holdHeaders(buyer, "c18-order-"+suffix()))
		var o pricedOrder
		_ = json.Unmarshal(b, &o)
		return r, o, b
	}

	t.Run("a quote shows the discount and reserves nothing", func(t *testing.T) {
		h := hold(2)
		start := time.Now()
		q := quote(h, pct)
		t.Logf("quote through promotions: %s", time.Since(start).Round(time.Millisecond))
		if q.SubtotalCents != 10000 || q.DiscountCents != 2000 || q.TotalCents != 8000 || q.Referral == nil || q.Referral.Code != pct {
			t.Fatalf("quote %+v", q)
		}
		if used(pct) {
			t.Fatal("a quote must not reserve the code")
		}

		r, o, b := order(map[string]any{"holdId": h, "paymentToken": "tok_ok", "referralCode": pct, "expectedTotalCents": 8000})
		if r.StatusCode != http.StatusCreated || o.TotalCents != 8000 || o.SubtotalCents != 10000 || o.DiscountCents != 2000 ||
			o.Referral == nil || o.Referral.Code != pct {
			t.Fatalf("order: %d %s", r.StatusCode, b)
		}
		if !used(pct) {
			t.Fatal("an order with the code must mark it used")
		}
		paid := orderEventually(t, base, buyer, o.OrderID, "paid", 20*time.Second)
		if paid.TotalCents != 8000 || paid.PaymentID == "" {
			t.Fatalf("paid %+v", paid)
		}
	})

	t.Run("a code that is off is ignored", func(t *testing.T) {
		h := hold(1)
		if q := quote(h, off); q.DiscountCents != 0 || q.TotalCents != 5000 || q.Referral != nil {
			t.Fatalf("quote %+v", q)
		}
	})

	t.Run("a changed price is refused with the new quote", func(t *testing.T) {
		h := hold(1)
		r, _, b := order(map[string]any{"holdId": h, "paymentToken": "tok_ok", "referralCode": off, "expectedTotalCents": 2500})
		var e struct {
			Error struct {
				Code    string   `json:"code"`
				Details quoteOut `json:"details"`
			} `json:"error"`
		}
		if r.StatusCode != http.StatusConflict || json.Unmarshal(b, &e) != nil || e.Error.Code != "price_changed" || e.Error.Details.TotalCents != 5000 {
			t.Fatalf("%d %s", r.StatusCode, b)
		}
		if r, _, b := order(map[string]any{"holdId": h}); r.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(b), "payment_required") {
			t.Fatalf("no token on 50.00: %d %s", r.StatusCode, b)
		}
	})

	t.Run("a free order is paid at once with no payment", func(t *testing.T) {
		h := hold(1)
		r, o, b := order(map[string]any{"holdId": h, "referralCode": free, "expectedTotalCents": 0})
		if r.StatusCode != http.StatusCreated || o.Status != "paid" || o.TotalCents != 0 || o.PaymentID != "" || o.DiscountCents != 5000 {
			t.Fatalf("free: %d %s", r.StatusCode, b)
		}
		if s := holdStatus(t, base, buyer, h); s != "confirmed" {
			t.Fatalf("hold of a free order is %q, want confirmed", s)
		}
	})

	t.Run("the cap is all or nothing, and a declined card gives its tickets back", func(t *testing.T) {
		first, second := hold(2), hold(2)
		r, o, b := order(map[string]any{"holdId": first, "paymentToken": "tok_declined", "referralCode": capped})
		if r.StatusCode != http.StatusCreated || o.DiscountCents != 1000 {
			t.Fatalf("first: %d %s", r.StatusCode, b)
		}
		if q := quote(second, capped); q.DiscountCents != 0 || q.Referral == nil || !q.Referral.CapReached {
			t.Fatalf("2 more on a cap of 3 with 2 reserved: %+v", q)
		}
		orderEventually(t, base, buyer, o.OrderID, "cancelled", 20*time.Second)
		// orders.order.cancelled reaches promotions, which releases the 2 tickets.
		eventually(t, 20*time.Second, func() string {
			if q := quote(second, capped); q.DiscountCents != 1000 || q.Referral.CapReached {
				return fmt.Sprintf("after the decline: %+v", q)
			}
			return ""
		})
	})

	// C19, slice d: promotions counts orders.order.paid, a few seconds behind.
	t.Run("results count each paid order with its code, never a declined one", func(t *testing.T) {
		type counts struct {
			Visits        int `json:"visits"`
			PaidOrders    int `json:"paidOrders"`
			Tickets       int `json:"tickets"`
			DiscountCents int `json:"discountCents"`
		}
		var res struct {
			Currency string `json:"currency"`
			Items    []struct {
				Code   string `json:"code"`
				Active bool   `json:"active"`
				counts
			} `json:"items"`
			Total counts `json:"total"`
		}
		want := map[string]counts{
			pct:    {PaidOrders: 1, Tickets: 2, DiscountCents: 2000},
			free:   {PaidOrders: 1, Tickets: 1, DiscountCents: 5000},
			off:    {},
			capped: {},
		}
		eventually(t, 20*time.Second, func() string {
			r, b := do(t, http.MethodGet, referrals+"/results", nil, bearer(owner))
			if r.StatusCode != http.StatusOK || json.Unmarshal(b, &res) != nil {
				return r.Status + " " + string(b)
			}
			if len(res.Items) != len(want) || res.Total != (counts{PaidOrders: 2, Tickets: 3, DiscountCents: 7000}) {
				return string(b)
			}
			for _, it := range res.Items {
				if w, ok := want[it.Code]; !ok || it.counts != w || it.Active != (it.Code != off) {
					return string(b)
				}
			}
			return ""
		})
		if res.Currency != "USD" || res.Items[0].Code != capped {
			t.Fatalf("currency %q, newest %q; want USD and %s", res.Currency, res.Items[0].Code, capped)
		}
		rival, _ := newBusinessMember(t, base, admin)
		if r, b := do(t, http.MethodGet, referrals+"/results", nil, bearer(rival)); r.StatusCode != http.StatusNotFound {
			t.Fatalf("a rival's results: %d %s", r.StatusCode, b)
		}
	})
}

// mustKeep checks a request body this test sends against its contract
// (C18's requests are contract files too, exported from TicketStudio).
func mustKeep(t *testing.T, name string, body map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateContract(name, raw); err != nil {
		t.Fatalf("request: %v", err)
	}
}
