package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"
)

type eventSales struct {
	Blocks []struct {
		ID             string
		Capacity, Sold int
		RevenueCents   int
	}
	Total    struct{ Capacity, Sold, GrossCents, DiscountCents, RevenueCents int }
	Refunded struct{ Tickets, AmountCents int }
}

// TestASaleReachesTheReports is C26 end to end (phase 16, TicketStudio's F6 slice d, task d3): a
// business reads its event's sales and an admin the platform's revenue, both from reporting,
// which hears of each order over NATS. Every sale must be in the numbers within 5 s of the buyer
// asking to pay (SPEC-admin, decision 8). A cancelled event's refunds leave them again.
func TestASaleReachesTheReports(t *testing.T) {
	const sales, budget = 20, 5 * time.Second
	base := gatewayURL(t)
	adminToken := login(t, base, adminCreds())
	admin := bearer(adminToken)
	owner, business := newBusinessMember(t, base, adminToken)
	rival, _ := newBusinessMember(t, base, adminToken)
	buyer := newBuyer(t, base)

	r, b := do(t, http.MethodPost, base+"/v1/events", event("e2e-reports-"+suffix()), bearer(owner))
	var d draft
	if r.StatusCode != http.StatusCreated || json.Unmarshal(b, &d) != nil {
		t.Fatalf("create: %d %s", r.StatusCode, b)
	}
	url := base + "/v1/business/events/" + d.ID + "/sales"
	if r, _ := do(t, http.MethodGet, url, nil, bearer(owner)); r.StatusCode != http.StatusNotFound {
		t.Fatalf("a draft's sales: %d, want 404", r.StatusCode)
	}
	if r, b := do(t, http.MethodPost, base+"/v1/events/"+d.ID+"/publish", nil, bearer(owner)); r.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", r.StatusCode, b)
	}
	read := func() (s eventSales, status int) {
		t.Helper()
		r, b := do(t, http.MethodGet, url, nil, bearer(owner))
		if r.StatusCode == http.StatusOK {
			if err := json.Unmarshal(b, &s); err != nil {
				t.Fatal(err)
			}
		}
		return s, r.StatusCode
	}
	eventually(t, 20*time.Second, func() string {
		if r, _ := do(t, http.MethodGet, base+"/v1/inventory/events/"+d.ID+"/seats", nil, nil); r.StatusCode != http.StatusOK {
			return "inventory not ready: " + r.Status
		}
		if s, status := read(); status != http.StatusOK || s.Total.Capacity != 40 || s.Total.Sold != 0 {
			return fmt.Sprintf("sales not ready: %d %+v", status, s)
		}
		return ""
	})

	took := make([]time.Duration, 0, sales)
	for n := 1; n <= sales; n++ {
		start := time.Now()
		if r, o := placeOrder(t, base, buyer, "report-"+suffix(), d.ID, fmt.Sprintf("platea-A-%d", n)); r.StatusCode >= 300 {
			t.Fatalf("order %d: %d %+v", n, r.StatusCode, o)
		}
		for {
			s, _ := read()
			if s.Total.Sold == n {
				took = append(took, time.Since(start))
				break
			}
			if time.Since(start) > 20*time.Second {
				t.Fatalf("sale %d is not in the numbers after 20 s: %+v", n, s)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	slices.Sort(took)
	p50, p95 := took[sales/2-1], took[sales*95/100-1]
	t.Logf("order placed → sale in the business's numbers: p50 %s, p95 %s, max %s (%d sales, budget %s at p95)", p50, p95, took[sales-1], sales, budget)
	if p95 > budget {
		t.Errorf("p95 %s is over %s", p95, budget)
	}
	if s, _ := read(); s.Total.GrossCents != sales*5000 || s.Total.RevenueCents != sales*5000 || s.Total.DiscountCents != 0 || len(s.Blocks) != 1 || s.Blocks[0].Sold != sales {
		t.Fatalf("after %d sales: %+v", sales, s)
	}

	// The days either side of today, so midnight in Ecuador cannot split the test.
	from, to := time.Now().AddDate(0, 0, -1).UTC().Format(time.DateOnly), time.Now().AddDate(0, 0, 1).UTC().Format(time.DateOnly)
	reports := base + "/v1/admin/reports/revenue?from=" + from + "&to=" + to
	type amounts struct{ Orders, Tickets, PaidCents, RefundedOrders, RefundedCents, RevenueCents int }
	ofBusiness := func() amounts {
		t.Helper()
		r, b := do(t, http.MethodGet, reports+"&by=business", nil, admin)
		var report struct {
			Currencies []struct {
				Rows []struct {
					BusinessID *string
					amounts
				}
			}
		}
		if r.StatusCode != http.StatusOK || json.Unmarshal(b, &report) != nil {
			t.Fatalf("revenue: %d %s", r.StatusCode, b)
		}
		for _, c := range report.Currencies {
			for _, row := range c.Rows {
				if row.BusinessID != nil && *row.BusinessID == business {
					return row.amounts
				}
			}
		}
		return amounts{}
	}
	if got, want := ofBusiness(), (amounts{Orders: sales, Tickets: sales, PaidCents: sales * 5000, RevenueCents: sales * 5000}); got != want {
		t.Fatalf("the business's revenue: %+v, want %+v", got, want)
	}
	if r, b := do(t, http.MethodGet, reports, nil, admin); r.StatusCode != http.StatusOK {
		t.Fatalf("revenue by day: %d %s", r.StatusCode, b)
	}

	t.Run("only its business reads an event's sales, and only admins the revenue", func(t *testing.T) {
		for _, c := range []struct {
			name, url string
			headers   map[string]string
			want      int
		}{
			{"a rival", url, bearer(rival), http.StatusNotFound},
			{"a buyer", url, bearer(buyer), http.StatusForbidden},
			{"nobody", url, nil, http.StatusUnauthorized},
			{"revenue, a member", reports, bearer(owner), http.StatusForbidden},
			{"revenue, nobody", reports, nil, http.StatusUnauthorized},
			{"revenue, a bad range", base + "/v1/admin/reports/revenue?from=" + to + "&to=" + from, admin, http.StatusBadRequest},
		} {
			if r, b := do(t, http.MethodGet, c.url, nil, c.headers); r.StatusCode != c.want {
				t.Errorf("%s: %d %s, want %d", c.name, r.StatusCode, b, c.want)
			}
		}
	})

	t.Run("a cancelled event's refunds leave the numbers", func(t *testing.T) {
		cancelEvent(t, base, d.ID, "Reports test", admin)
		eventually(t, 45*time.Second, func() string {
			if s, _ := read(); s.Total.Sold != 0 || s.Total.RevenueCents != 0 || s.Refunded.Tickets != sales || s.Refunded.AmountCents != sales*5000 {
				return fmt.Sprintf("%+v", s)
			}
			return ""
		})
		want := amounts{Orders: sales, Tickets: sales, PaidCents: sales * 5000, RefundedOrders: sales, RefundedCents: sales * 5000}
		if got := ofBusiness(); got != want {
			t.Fatalf("the business's revenue: %+v, want %+v", got, want)
		}
	})
}
