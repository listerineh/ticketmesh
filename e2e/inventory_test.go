package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

type seatSummary struct {
	EventID   string `json:"eventId"`
	Capacity  int    `json:"capacity"`
	Total     int    `json:"total"`
	Available int    `json:"available"`
	Sections  []struct {
		Section string `json:"section"`
		Total   int    `json:"total"`
	} `json:"sections"`
}

func createEvent(t *testing.T, base string) (id string) {
	t.Helper()
	resp, body := do(t, http.MethodPost, base+"/v1/events", event("e2e-inv-"+suffix()), asOrganizer(t))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var ev struct{ ID string }
	_ = json.Unmarshal(body, &ev)
	return ev.ID
}

// TestPublishMaterialisesSeatsOverJetStream is the first asynchronous flow:
// catalog (outbox) -> NATS JetStream -> inventory (inbox) -> Postgres.
func TestPublishMaterialisesSeatsOverJetStream(t *testing.T) {
	base := gatewayURL(t)
	id := createEvent(t, base)
	seatsURL := base + "/v1/inventory/events/" + id + "/seats"

	if resp, body := do(t, http.MethodGet, seatsURL, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("draft event already has inventory: %d %s", resp.StatusCode, body)
	}

	resp, body := do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, asOrganizer(t))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}
	publishTrace := resp.Header.Get("X-Trace-Id")
	published := time.Now()

	if resp, body := do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, asOrganizer(t)); resp.StatusCode != http.StatusConflict {
		t.Fatalf("second publish: %d %s, want 409", resp.StatusCode, body)
	}

	var sum seatSummary
	eventually(t, 20*time.Second, func() string {
		r, b := do(t, http.MethodGet, seatsURL, nil, nil)
		if r.StatusCode != http.StatusOK {
			return "inventory not materialised yet: " + r.Status
		}
		_ = json.Unmarshal(b, &sum)
		return ""
	})
	t.Logf("seats visible %s after publish", time.Since(published).Round(time.Millisecond))
	if sum.Capacity != 40 || sum.Total != 40 || sum.Available != 40 || len(sum.Sections) != 1 {
		t.Fatalf("summary %+v, want 40 seats in 1 section", sum)
	}

	t.Run("one trace crosses the broker", func(t *testing.T) {
		jaeger := envOrSkip(t, "JAEGER_URL")
		eventually(t, 30*time.Second, func() string {
			r, err := client.Get(jaeger + "/api/traces/" + publishTrace)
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
			for _, want := range []string{"catalog catalog.event.published publish", "inventory catalog.event.published process"} {
				if !ops[want] {
					return "missing span " + want
				}
			}
			return ""
		})
	})
}

func TestBuyerCannotPublish(t *testing.T) {
	base := gatewayURL(t)
	id := createEvent(t, base)
	creds := map[string]string{"email": "buyer-pub-" + suffix() + "@ticketmesh.test", "password": "a-long-buyer-password"}
	do(t, http.MethodPost, base+"/v1/auth/register", creds, nil)
	resp, body := do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, bearer(login(t, base, creds)))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("buyer publish: %d %s", resp.StatusCode, body)
	}
}
