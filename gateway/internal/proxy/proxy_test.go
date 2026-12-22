package proxy

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/gateway/internal/config"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestMatchLongestPrefixOnSegmentBoundary(t *testing.T) {
	r := New([]config.Route{
		{Prefix: "/v1", Upstream: mustURL(t, "http://v1:1")},
		{Prefix: "/v1/events", Upstream: mustURL(t, "http://catalog:1")},
	}, time.Second, quiet())

	tests := []struct{ path, want string }{
		{"/v1/events", "catalog:1"},
		{"/v1/events/42", "catalog:1"},
		{"/v1/eventsx", "v1:1"},
		{"/v1/orders", "v1:1"},
		{"/v1", "v1:1"},
		{"/v2", ""},
		{"/", ""},
	}
	for _, tc := range tests {
		if got := r.Match(tc.path); got != tc.want {
			t.Errorf("Match(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestAWildcardSegmentTakesOnlyItsPaths(t *testing.T) {
	r := New([]config.Route{
		{Prefix: "/v1/business", Upstream: mustURL(t, "http://catalog:1")},
		{Prefix: "/v1/business/events/*/referrals", Upstream: mustURL(t, "http://promotions:1")},
		{Prefix: "/v1/business/events/*/sales", Upstream: mustURL(t, "http://reporting:1")},
		{Prefix: "/v1/admin", Upstream: mustURL(t, "http://auth:1")},
		{Prefix: "/v1/admin/reports", Upstream: mustURL(t, "http://reporting:1")},
		{Prefix: "/v1/admin/audit", Upstream: mustURL(t, "http://catalog:1")},
		{Prefix: "/v1/admin/audit/retries", Upstream: mustURL(t, "http://reporting:1")},
		{Prefix: "/v1/admin/audit/businesses", Upstream: mustURL(t, "http://auth:1")},
		{Prefix: "/v1/business/events/*/other/deeper", Upstream: mustURL(t, "http://deep:1")},
		{Prefix: "/v1/admin/events", Upstream: mustURL(t, "http://catalog:1")},
		{Prefix: "/v1/admin/events/*/refunds", Upstream: mustURL(t, "http://orders:1")},
	}, time.Second, quiet())

	tests := []struct{ path, want string }{
		{"/v1/business/events/e1/referrals", "promotions:1"},
		{"/v1/business/events/e1/referrals/RADIO-K7Q", "promotions:1"},
		{"/v1/business/events/e1/referrals/results", "promotions:1"},
		{"/v1/business/events/e1", "catalog:1"},
		{"/v1/business/events/e1/publish", "catalog:1"},
		{"/v1/business/events//referrals", "catalog:1"}, // * needs a segment
		{"/v1/business/events/e1/referralsx", "catalog:1"},
		{"/v1/business/events", "catalog:1"},
		{"/v1/business/venues", "catalog:1"},
		{"/v1/business/events/e1/other/deeper/x", "deep:1"},
		{"/v1/admin/events/e1/refunds", "orders:1"},     // C23
		{"/v1/business/events/e1/sales", "reporting:1"}, // C26
		{"/v1/admin/reports/revenue", "reporting:1"},
		{"/v1/admin/reports/problems/p1/retry", "reporting:1"},
		{"/v1/admin/audit", "catalog:1"}, // C24, each service its own rows
		{"/v1/admin/audit/retries", "reporting:1"},
		{"/v1/admin/audit/businesses", "auth:1"},
		{"/v1/admin/businesses", "auth:1"},
		{"/v1/admin/events/e1/cancel", "catalog:1"},
	}
	for _, tc := range tests {
		if got := r.Match(tc.path); got != tc.want {
			t.Errorf("Match(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
	if got := r.Prefix("/v1/business/events/e1/referrals"); got != "/v1/business/events/*/referrals" {
		t.Errorf("Prefix names the path, not the pattern: %q", got)
	}
}

func TestForwardsPathQueryAndHeaders(t *testing.T) {
	var got *http.Request
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "from upstream")
	}))
	defer up.Close()

	gw := httptest.NewServer(New([]config.Route{{Prefix: "/v1/events", Upstream: mustURL(t, up.URL)}}, time.Second, quiet()))
	defer gw.Close()

	req, _ := http.NewRequest(http.MethodGet, gw.URL+"/v1/events/7?status=published", nil)
	req.Header.Set("X-Request-Id", "req-12345678")
	req.Header.Set("X-User-Id", "attacker")
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req.Header.Set("Baggage", "tenant=evil")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusTeapot || string(body) != "from upstream" {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	if got.URL.Path != "/v1/events/7" || got.URL.RawQuery != "status=published" {
		t.Errorf("upstream saw %s?%s", got.URL.Path, got.URL.RawQuery)
	}
	if got.Header.Get("X-Request-Id") != "req-12345678" {
		t.Errorf("request id not forwarded: %q", got.Header.Get("X-Request-Id"))
	}
	if got.Header.Get("X-User-Id") != "" {
		t.Errorf("identity header leaked to upstream: %q", got.Header.Get("X-User-Id"))
	}
	// No tracer provider is installed here, so nothing re-injects: whatever
	// arrives upstream could only have come from the client.
	if got.Header.Get("Traceparent") != "" || got.Header.Get("Baggage") != "" {
		t.Errorf("client trace context leaked upstream: traceparent=%q baggage=%q", got.Header.Get("Traceparent"), got.Header.Get("Baggage"))
	}
	if xff := got.Header.Get("X-Forwarded-For"); xff != "127.0.0.1" {
		t.Errorf("X-Forwarded-For = %q, want only the real client address", xff)
	}
	if got.Header.Get("X-Forwarded-Host") == "" {
		t.Error("X-Forwarded-Host not set")
	}
}

// B14 (TicketStudio F4 slice c): catalog's cache headers reach the client as they are, the
// client's If-None-Match reaches catalog, and catalog's 304 comes back with no body.
func TestPassesCacheValidationThrough(t *testing.T) {
	const etag = `"abc123"`
	var sent string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = r.Header.Get("If-None-Match")
		w.Header().Set("Cache-Control", "public, max-age=0, s-maxage=60, stale-while-revalidate=300")
		w.Header().Set("ETag", etag)
		if sent == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = io.WriteString(w, `{"items":[]}`)
	}))
	defer up.Close()
	gw := httptest.NewServer(New([]config.Route{{Prefix: "/v1/events", Upstream: mustURL(t, up.URL)}}, time.Second, quiet()))
	defer gw.Close()

	for _, tc := range []struct {
		ifNoneMatch string
		status      int
		body        string
	}{
		{"", http.StatusOK, `{"items":[]}`},
		{etag, http.StatusNotModified, ""},
	} {
		req, _ := http.NewRequest(http.MethodGet, gw.URL+"/v1/events/cities", nil)
		if tc.ifNoneMatch != "" {
			req.Header.Set("If-None-Match", tc.ifNoneMatch)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status || string(body) != tc.body || sent != tc.ifNoneMatch {
			t.Fatalf("If-None-Match %q: %d %q, upstream saw %q", tc.ifNoneMatch, resp.StatusCode, body, sent)
		}
		if resp.Header.Get("ETag") != etag || resp.Header.Get("Cache-Control") != "public, max-age=0, s-maxage=60, stale-while-revalidate=300" {
			t.Fatalf("headers lost: etag %q cache-control %q", resp.Header.Get("ETag"), resp.Header.Get("Cache-Control"))
		}
	}
}

type errBody struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func doJSON(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b errBody
	_ = json.NewDecoder(resp.Body).Decode(&b)
	return resp.StatusCode, b.Error.Code
}

func TestErrors(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	downURL := down.URL
	down.Close() // nothing listens there any more

	gw := httptest.NewServer(New([]config.Route{
		{Prefix: "/slow", Upstream: mustURL(t, slow.URL)},
		{Prefix: "/down", Upstream: mustURL(t, downURL)},
	}, 100*time.Millisecond, quiet()))
	defer gw.Close()

	tests := []struct {
		path       string
		wantStatus int
		wantCode   string
	}{
		{"/nope", http.StatusNotFound, "route_not_found"},
		{"/down/x", http.StatusBadGateway, "upstream_unavailable"},
		{"/slow/x", http.StatusGatewayTimeout, "upstream_timeout"},
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			status, code := doJSON(t, gw.URL+tc.path)
			if status != tc.wantStatus || code != tc.wantCode {
				t.Fatalf("got %d %q, want %d %q", status, code, tc.wantStatus, tc.wantCode)
			}
		})
	}
}

func TestNamesTheClientForUpstreamsAndDropsAForgedName(t *testing.T) {
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("X-Client-Ip"))
	}))
	defer up.Close()
	routes := []config.Route{{Prefix: "/v1/notifications", Upstream: mustURL(t, up.URL)}}

	named := httptest.NewServer(NewWithOptions(routes, Options{
		UpstreamTimeout: time.Second, Logger: quiet(),
		ClientIP: func(*http.Request) string { return "203.0.113.7" },
	}))
	defer named.Close()
	unnamed := httptest.NewServer(New(routes, time.Second, quiet()))
	defer unnamed.Close()

	for _, gw := range []string{named.URL, unnamed.URL} {
		req, _ := http.NewRequest(http.MethodGet, gw+"/v1/notifications/events/x/ws", nil)
		req.Header.Set("X-Client-Ip", "6.6.6.6")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if len(seen) != 2 || seen[0] != "203.0.113.7" || seen[1] != "" {
		t.Errorf("upstream saw X-Client-Ip %q, want the gateway's answer and then none", seen)
	}
}
