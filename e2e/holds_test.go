package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

// publishedEvent creates and publishes an event, then waits until its 40
// seats ("platea-A-1".."platea-B-20") exist in inventory.
func publishedEvent(t *testing.T, base string) string {
	t.Helper()
	id := createEvent(t, base)
	if resp, body := do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, asOrganizer(t)); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}
	eventually(t, 20*time.Second, func() string {
		if r, _ := do(t, http.MethodGet, base+"/v1/inventory/events/"+id+"/seats", nil, nil); r.StatusCode != http.StatusOK {
			return "inventory not ready: " + r.Status
		}
		return ""
	})
	return id
}

func newBuyer(t *testing.T, base string) string {
	t.Helper()
	creds := map[string]string{"email": "buyer-" + suffix() + "@ticketmesh.test", "password": "a-long-buyer-password"}
	if resp, body := do(t, http.MethodPost, base+"/v1/auth/register", creds, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %s", resp.StatusCode, body)
	}
	return login(t, base, creds)
}

func holdHeaders(token, key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": key}
}

// TestNoOversellThroughTheGateway: 20 real buyers, each with their own
// token, race for one seat through gateway → sidecar → inventory → Postgres.
func TestNoOversellThroughTheGateway(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)

	const buyers = 20
	tokens := make([]string, buyers)
	for i := range tokens {
		tokens[i] = newBuyer(t, base)
	}

	body := map[string]any{"eventId": ev, "seatIds": []string{"platea-A-1"}}
	statuses := make([]int, buyers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range buyers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, _ := do(t, http.MethodPost, base+"/v1/inventory/holds", body, holdHeaders(tokens[i], fmt.Sprintf("race-%d-%s", i, suffix())))
			statuses[i] = resp.StatusCode
		}()
	}
	close(start)
	wg.Wait()

	counts := map[int]int{}
	for _, s := range statuses {
		counts[s]++
	}
	if counts[http.StatusCreated] != 1 || counts[http.StatusConflict] != buyers-1 {
		t.Fatalf("status counts %v, want exactly one 201 and %d 409", counts, buyers-1)
	}

	var sum seatSummary
	_, b := do(t, http.MethodGet, base+"/v1/inventory/events/"+ev+"/seats", nil, nil)
	_ = json.Unmarshal(b, &sum)
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	if raw["held"] != 1.0 || raw["available"] != 39.0 {
		t.Fatalf("after the race: %s", b)
	}
}

func TestHoldLifecycleThroughTheGateway(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	ana, bo := newBuyer(t, base), newBuyer(t, base)
	body := map[string]any{"eventId": ev, "seatIds": []string{"platea-A-2", "platea-A-3"}}

	resp, b := do(t, http.MethodPost, base+"/v1/inventory/holds", body, holdHeaders(ana, "lifecycle-1"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hold: %d %s", resp.StatusCode, b)
	}
	var h struct {
		HoldID    string    `json:"holdId"`
		Status    string    `json:"status"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	_ = json.Unmarshal(b, &h)
	if h.Status != "held" || time.Until(h.ExpiresAt) < 9*time.Minute {
		t.Fatalf("hold %+v", h)
	}

	t.Run("retry with the same key returns the same hold", func(t *testing.T) {
		resp, b := do(t, http.MethodPost, base+"/v1/inventory/holds", body, holdHeaders(ana, "lifecycle-1"))
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Idempotent-Replayed") != "true" {
			t.Fatalf("retry: %d %s", resp.StatusCode, b)
		}
	})
	t.Run("another buyer cannot see or release it", func(t *testing.T) {
		if r, _ := do(t, http.MethodGet, base+"/v1/inventory/holds/"+h.HoldID, nil, bearer(bo)); r.StatusCode != http.StatusNotFound {
			t.Fatalf("bo GET: %d", r.StatusCode)
		}
		if r, _ := do(t, http.MethodDelete, base+"/v1/inventory/holds/"+h.HoldID, nil, bearer(bo)); r.StatusCode != http.StatusNotFound {
			t.Fatalf("bo DELETE: %d", r.StatusCode)
		}
	})
	t.Run("a held seat is unavailable to others, with the reason", func(t *testing.T) {
		r, b := do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-A-3", "platea-A-4"}}, holdHeaders(bo, "bo-attempt-1"))
		if r.StatusCode != http.StatusConflict || !json.Valid(b) {
			t.Fatalf("bo hold: %d %s", r.StatusCode, b)
		}
		var e struct {
			Error struct {
				Details struct {
					Unavailable []string `json:"unavailable"`
				} `json:"details"`
			} `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		if len(e.Error.Details.Unavailable) != 1 || e.Error.Details.Unavailable[0] != "platea-A-3" {
			t.Fatalf("unavailable %v", e.Error.Details.Unavailable)
		}
	})
	t.Run("release frees the seats", func(t *testing.T) {
		if r, _ := do(t, http.MethodDelete, base+"/v1/inventory/holds/"+h.HoldID, nil, bearer(ana)); r.StatusCode != http.StatusNoContent {
			t.Fatalf("release: %d", r.StatusCode)
		}
		if r, _ := do(t, http.MethodPost, base+"/v1/inventory/holds", map[string]any{"eventId": ev, "seatIds": []string{"platea-A-3"}}, holdHeaders(bo, "bo-attempt-2")); r.StatusCode != http.StatusCreated {
			t.Fatalf("seat not free after release: %d", r.StatusCode)
		}
	})
	t.Run("organizers and anonymous callers cannot hold", func(t *testing.T) {
		if r, _ := do(t, http.MethodPost, base+"/v1/inventory/holds", body, map[string]string{"Idempotency-Key": "anonymous-attempt-1"}); r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous: %d", r.StatusCode)
		}
		org := asOrganizer(t)
		org["Idempotency-Key"] = "organizer-attempt-1"
		if r, _ := do(t, http.MethodPost, base+"/v1/inventory/holds", body, org); r.StatusCode != http.StatusForbidden {
			t.Fatalf("organizer: %d", r.StatusCode)
		}
	})
}
