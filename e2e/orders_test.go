package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

type orderOut struct {
	OrderID          string   `json:"orderId"`
	Status           string   `json:"status"`
	HoldID           string   `json:"holdId"`
	TotalCents       int      `json:"totalCents"`
	Currency         string   `json:"currency"`
	RejectionReason  string   `json:"rejectionReason"`
	UnavailableSeats []string `json:"unavailableSeats"`
}

func placeOrder(t *testing.T, base, token, key, event string, seats ...string) (*http.Response, orderOut) {
	t.Helper()
	resp, body := do(t, http.MethodPost, base+"/v1/orders", map[string]any{"eventId": event, "seatIds": seats}, holdHeaders(token, key))
	var o orderOut
	_ = json.Unmarshal(body, &o)
	return resp, o
}

// TestOrderHoldsSeatsOverGRPC is the phase 6 flow, through the gateway only:
// buyer → orders (FastAPI) → inventory gRPC via its h2c sidecar with a
// service token → Postgres; then the outbox relay publishes to NATS.
func TestOrderHoldsSeatsOverGRPC(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	ana, bo := newBuyer(t, base), newBuyer(t, base)

	resp, o := placeOrder(t, base, ana, "checkout-ana-1", ev, "platea-A-1", "platea-A-2")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("place: %d %+v", resp.StatusCode, o)
	}
	if o.Status != "awaiting_payment" || o.TotalCents != 10000 || o.Currency != "USD" || o.HoldID == "" {
		t.Fatalf("order %+v", o)
	}
	traceID := resp.Header.Get("X-Trace-Id")

	t.Run("the hold exists in inventory", func(t *testing.T) {
		_, b := do(t, http.MethodGet, base+"/v1/inventory/events/"+ev+"/seats", nil, nil)
		var sum map[string]any
		_ = json.Unmarshal(b, &sum)
		if sum["held"] != 2.0 {
			t.Fatalf("inventory after the order: %s", b)
		}
	})

	t.Run("retry with the same key returns the same order", func(t *testing.T) {
		r, again := placeOrder(t, base, ana, "checkout-ana-1", ev, "platea-A-1", "platea-A-2")
		if r.StatusCode != http.StatusOK || r.Header.Get("Idempotent-Replayed") != "true" || again.OrderID != o.OrderID || again.HoldID != o.HoldID {
			t.Fatalf("replay: %d %+v", r.StatusCode, again)
		}
	})

	t.Run("only the buyer can read it", func(t *testing.T) {
		if r, _ := do(t, http.MethodGet, base+"/v1/orders/"+o.OrderID, nil, bearer(ana)); r.StatusCode != http.StatusOK {
			t.Fatalf("owner: %d", r.StatusCode)
		}
		if r, _ := do(t, http.MethodGet, base+"/v1/orders/"+o.OrderID, nil, bearer(bo)); r.StatusCode != http.StatusNotFound {
			t.Fatalf("other buyer: %d", r.StatusCode)
		}
	})

	t.Run("a taken seat rejects another buyer's order with the reason", func(t *testing.T) {
		r, rej := placeOrder(t, base, bo, "checkout-bo-1", ev, "platea-A-2", "platea-A-3")
		if r.StatusCode != http.StatusConflict || rej.Status != "rejected" || len(rej.UnavailableSeats) != 1 || rej.UnavailableSeats[0] != "platea-A-2" {
			t.Fatalf("got %d %+v", r.StatusCode, rej)
		}
	})

	t.Run("organizers cannot place orders", func(t *testing.T) {
		org := asOrganizer(t)
		org["Idempotency-Key"] = "organizer-order-1"
		if r, _ := do(t, http.MethodPost, base+"/v1/orders", map[string]any{"eventId": ev, "seatIds": []string{"platea-B-1"}}, org); r.StatusCode != http.StatusForbidden {
			t.Fatalf("organizer: %d", r.StatusCode)
		}
	})

	t.Run("one trace spans gateway, orders, inventory gRPC and the outbox relay", func(t *testing.T) {
		jaeger := envOrSkip(t, "JAEGER_URL")
		eventually(t, 30*time.Second, func() string {
			r, err := client.Get(jaeger + "/api/traces/" + traceID)
			if err != nil {
				return err.Error()
			}
			defer r.Body.Close()
			var tr jaegerTrace
			if err := json.NewDecoder(r.Body).Decode(&tr); err != nil || len(tr.Data) == 0 {
				return "trace not found yet"
			}
			ops := map[string]bool{}
			for _, s := range tr.Data[0].Spans {
				ops[tr.Data[0].Processes[s.ProcessID].ServiceName+" "+s.OperationName] = true
			}
			for _, want := range []string{
				"inventory ticketmesh.inventory.v1.InventoryService/HoldSeats",
				"orders orders.order.placed publish",
			} {
				if !ops[want] {
					return fmt.Sprintf("missing span %q", want)
				}
			}
			for _, svc := range []string{"gateway", "orders-sidecar", "orders", "inventory-sidecar", "inventory"} {
				found := false
				for k := range ops {
					found = found || len(k) > len(svc) && k[:len(svc)+1] == svc+" "
				}
				if !found {
					return "no span from " + svc
				}
			}
			return ""
		})
	})
}

// TestConcurrentRetriesMakeOneOrder: a double-clicked checkout, 20 times,
// through the whole stack. One order, one hold.
func TestConcurrentRetriesMakeOneOrder(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	cy := newBuyer(t, base)

	const n = 20
	ids := make([]string, n)
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, o := placeOrder(t, base, cy, "double-click-checkout", ev, "platea-B-5")
			codes[i], ids[i] = r.StatusCode, o.OrderID
		}()
	}
	close(start)
	wg.Wait()

	unique := map[string]bool{}
	created := 0
	for i := range n {
		unique[ids[i]] = true
		switch codes[i] {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("request %d: status %d", i, codes[i])
		}
	}
	if len(unique) != 1 || created != 1 {
		t.Fatalf("%d concurrent retries: %d distinct orders, %d created; want 1 and 1", n, len(unique), created)
	}
	_, b := do(t, http.MethodGet, base+"/v1/inventory/events/"+ev+"/seats", nil, nil)
	var sum map[string]any
	_ = json.Unmarshal(b, &sum)
	if sum["held"] != 1.0 {
		t.Fatalf("one seat should be held once: %s", b)
	}
}
