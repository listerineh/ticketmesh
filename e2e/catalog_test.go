// Package e2e drives the running stack through the gateway only, the way a
// client would. Start it with `docker compose up -d --wait`, then run
// `GATEWAY_URL=http://localhost:8080 go test ./...`. CI fails if these skip.
package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

var client = &http.Client{Timeout: 10 * time.Second}

func gatewayURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("GATEWAY_URL")
	if u == "" {
		t.Skip("GATEWAY_URL not set; start the stack with docker compose up -d --wait")
	}
	return u
}

func suffix() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func do(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	checkContract(t, method, url, resp, b)
	return resp, b
}

func event(slug string) map[string]any {
	return map[string]any{
		"slug":     slug,
		"name":     "E2E Show",
		"venue":    map[string]any{"name": "Teatro Sucre", "city": "Quito"},
		"startsAt": "2027-06-01T20:00:00-05:00",
		"currency": "USD",
		"seatMap": map[string]any{"sections": []any{
			map[string]any{"id": "platea", "name": "Platea", "priceCents": 5000, "rows": []any{
				map[string]any{"label": "A", "seats": 20},
				map[string]any{"label": "B", "seats": 20},
			}},
		}},
		// Publishing asks for a purchase limit since TicketStudio F3 slice d.
		"limits": map[string]any{"maxPerOrder": 10},
	}
}

type catalogEvent struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Status   string `json:"status"`
	Capacity int    `json:"capacity"`
}

func TestCreateThenReadThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	slug := "e2e-" + suffix()
	reqID := "e2e-req-" + suffix()

	headers := asOrganizer(t)
	headers["X-Request-Id"] = reqID
	resp, body := do(t, http.MethodPost, base+"/v1/events", event(slug), headers)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Request-Id"); got != reqID {
		t.Errorf("request id not propagated end to end: got %q want %q", got, reqID)
	}
	var created catalogEvent
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.Status != "draft" || created.Capacity != 40 {
		t.Fatalf("created = %+v", created)
	}

	// A draft is not public (F3 b2): its Location is a 404 until the business publishes it.
	loc := resp.Header.Get("Location")
	if resp, body := do(t, http.MethodGet, base+loc, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("draft read publicly: %d %s", resp.StatusCode, body)
	}
	resp, body = do(t, http.MethodPost, base+loc+"/publish", nil, asOrganizer(t))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}
	var published catalogEvent
	_ = json.Unmarshal(body, &published)
	resp, body = do(t, http.MethodGet, base+loc, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get %s: %d %s", loc, resp.StatusCode, body)
	}
	var fetched catalogEvent
	_ = json.Unmarshal(body, &fetched)
	if fetched != published || fetched.ID != created.ID || fetched.Status != "published" {
		t.Fatalf("fetched %+v, want %+v", fetched, published)
	}

	resp, body = do(t, http.MethodPost, base+"/v1/events", event(slug), asOrganizer(t))
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate slug: %d %s", resp.StatusCode, body)
	}
}

func TestListPaginatesThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	// A city of its own: walking every event on the stack would grow with each load run's
	// data (hundreds of pages of 2) until the read rate limit answers 429.
	city := "E2E Pages " + suffix()
	want := map[string]bool{}
	for range 5 {
		ev := event("e2e-page-" + suffix())
		ev["venue"] = map[string]any{"name": "Teatro Sucre", "city": city}
		resp, body := do(t, http.MethodPost, base+"/v1/events", ev, asOrganizer(t))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("seed: %d %s", resp.StatusCode, body)
		}
		// The public list shows published events only.
		var created catalogEvent
		_ = json.Unmarshal(body, &created)
		if resp, body := do(t, http.MethodPost, base+"/v1/events/"+created.ID+"/publish", nil, asOrganizer(t)); resp.StatusCode != http.StatusOK {
			t.Fatalf("publish: %d %s", resp.StatusCode, body)
		}
		want[created.ID] = true
	}
	list := base + "/v1/events?limit=2&city=" + url.QueryEscape(city)
	seen := map[string]bool{}
	next, pages := list, 0
	for ; next != ""; pages++ {
		if pages > 10 {
			t.Fatal("pagination does not terminate")
		}
		resp, body := do(t, http.MethodGet, next, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list: %d %s", resp.StatusCode, body)
		}
		var page struct {
			Items      []catalogEvent `json:"items"`
			NextCursor *string        `json:"nextCursor"`
		}
		_ = json.Unmarshal(body, &page)
		for _, e := range page.Items {
			if seen[e.ID] {
				t.Fatalf("event %s returned twice", e.ID)
			}
			seen[e.ID] = true
		}
		next = ""
		if page.NextCursor != nil {
			next = list + "&cursor=" + url.QueryEscape(*page.NextCursor)
		}
	}
	if pages != 3 || len(seen) != len(want) {
		t.Fatalf("%d pages with %d events, want 3 pages with the %d seeded", pages, len(seen), len(want))
	}
	for id := range seen {
		if !want[id] {
			t.Fatalf("event %s is not of city %q", id, city)
		}
	}
}

func TestErrorEnvelopes(t *testing.T) {
	base := gatewayURL(t)
	tests := []struct {
		name, method, path string
		body               any
		status             int
		code               string
	}{
		{"unknown route (gateway)", http.MethodGet, "/v1/nope", nil, http.StatusNotFound, "route_not_found"},
		{"unknown event (catalog)", http.MethodGet, "/v1/events/does-not-exist", nil, http.StatusNotFound, "not_found"},
		{"invalid body (catalog)", http.MethodPost, "/v1/events", map[string]any{"slug": "Bad Slug"}, http.StatusBadRequest, "validation_failed"},
		{"write without token (sidecar)", http.MethodPost, "/v1/events", map[string]any{"slug": "x"}, http.StatusUnauthorized, "unauthorized"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string(nil)
			if tc.code == "validation_failed" {
				headers = asOrganizer(t)
			}
			resp, body := do(t, tc.method, base+tc.path, tc.body, headers)
			var e struct {
				Error struct {
					Code      string `json:"code"`
					RequestID string `json:"request_id"`
				} `json:"error"`
			}
			_ = json.Unmarshal(body, &e)
			if resp.StatusCode != tc.status || e.Error.Code != tc.code || e.Error.RequestID == "" {
				t.Fatalf("got %d %s", resp.StatusCode, body)
			}
		})
	}
}

func TestGatewayReadiness(t *testing.T) {
	base := gatewayURL(t)
	resp, body := do(t, http.MethodGet, base+"/readyz", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz: %d %s", resp.StatusCode, body)
	}
}
