package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/gateway/internal/ratelimit"
)

func TestClientIP(t *testing.T) {
	lb := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	cases := []struct {
		name, remote, xff, want string
		trusted                 []netip.Prefix
	}{
		{"no proxy: the peer, XFF ignored", "203.0.113.7:5555", "1.2.3.4", "203.0.113.7", nil},
		{"untrusted peer cannot claim another IP", "203.0.113.7:5555", "1.2.3.4", "203.0.113.7", lb},
		{"trusted LB: right-most untrusted hop", "10.1.2.3:443", "1.2.3.4, 198.51.100.9", "198.51.100.9", lb},
		{"forged left part is ignored", "10.1.2.3:443", "6.6.6.6, 198.51.100.9, 10.4.4.4", "198.51.100.9", lb},
		{"malformed hop stops the walk", "10.1.2.3:443", "198.51.100.9, garbage", "10.1.2.3", lb},
		{"IPv4-mapped IPv6 is normalised", "[::ffff:203.0.113.7]:1", "", "203.0.113.7", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = c.remote
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			if got := ClientIP(c.trusted)(r); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestRateLimitSeparatesWritesReadsAndVisits(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	writes := ratelimit.New(1, 2, 100, clock)
	reads := ratelimit.New(1, 5, 100, clock)
	visits := ratelimit.New(1, 3, 100, clock)
	var limited []string
	h := RequestID()(RateLimit(writes, reads, visits, ClientIP(nil), func(c string) { limited = append(limited, c) })(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	do := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = "203.0.113.7:1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	for range 2 {
		if w := do(http.MethodPost, "/v1/orders"); w.Code != http.StatusNoContent {
			t.Fatalf("write within budget: %d", w.Code)
		}
	}
	w := do(http.MethodPost, "/v1/orders")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" || w.Header().Get("RateLimit-Limit") != "2" {
		t.Fatalf("third write: %d %v", w.Code, w.Header())
	}
	var body struct {
		Error struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Error.Code != "rate_limited" || body.Error.RequestID == "" {
		t.Fatalf("envelope: %s", w.Body)
	}
	if w := do(http.MethodGet, "/v1/events"); w.Code != http.StatusNoContent || w.Header().Get("RateLimit-Remaining") != "4" {
		t.Fatalf("reads have their own bucket: %d %v", w.Code, w.Header())
	}
	// Referral visits (C17) have their own bucket: the writes are spent, yet
	// three visits pass, and the fourth is limited as a visit.
	for range 3 {
		if w := do(http.MethodPost, "/v1/referrals/RADIO-K7Q/visits"); w.Code != http.StatusNoContent {
			t.Fatalf("visit within budget: %d", w.Code)
		}
	}
	if w := do(http.MethodPost, "/v1/referrals/RADIO-K7Q/visits"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("fourth visit: %d", w.Code)
	}
	// Only that exact path is a visit: anything else under /v1/referrals is a write.
	if w := do(http.MethodPost, "/v1/referrals/RADIO-K7Q/visits/x"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("not a visit path, so a write past its budget: %d", w.Code)
	}
	for range 10 {
		if w := do(http.MethodGet, "/healthz"); w.Code != http.StatusNoContent {
			t.Fatalf("probes are never limited: %d", w.Code)
		}
	}
	if len(limited) != 3 || limited[0] != "write" || limited[1] != "visit" || limited[2] != "write" {
		t.Fatalf("limited callback: %v", limited)
	}
}
