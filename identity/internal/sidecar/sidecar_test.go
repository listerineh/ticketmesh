package sidecar

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/token"
)

func TestParsePolicyAndMatch(t *testing.T) {
	p, err := ParsePolicy("GET /v1/events=public; POST /v1/events=role:organizer; * /v1/events/admin=role:admin; DELETE /v1=authenticated")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		method, path string
		found        bool
		want         Access
	}{
		{"GET", "/v1/events", true, Access{Public: true}},
		{"GET", "/v1/events/42", true, Access{Public: true}},
		{"POST", "/v1/events", true, Access{Role: "organizer"}},
		{"GET", "/v1/events/admin/x", true, Access{Role: "admin"}}, // longer prefix wins over GET /v1/events
		{"DELETE", "/v1/events/42", true, Access{}},
		{"PUT", "/v1/events/42", false, Access{}}, // no rule: deny
		{"GET", "/v1/eventsx", false, Access{}},   // segment boundary
		{"GET", "/other", false, Access{}},
	}
	for _, tc := range tests {
		rule, ok := p.Match(tc.method, tc.path)
		if ok != tc.found || (ok && rule.Access != tc.want) {
			t.Errorf("%s %s: got %+v %v, want %+v %v", tc.method, tc.path, rule.Access, ok, tc.want, tc.found)
		}
	}
}

func TestParsePolicyErrors(t *testing.T) {
	for _, s := range []string{"", "GET=public", "FETCH /x=public", "GET x=public", "GET /x=admin", "GET /x=role:"} {
		if _, err := ParsePolicy(s); err == nil {
			t.Errorf("%q: want error", s)
		}
	}
}

type harness struct {
	h        http.Handler
	key      *rsa.PrivateKey
	kid      string
	upstream *http.Request
}

const iss, aud = "http://auth:8081", "ticketmesh"

func newHarness(t *testing.T) *harness {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	hs := &harness{key: key, kid: token.Thumbprint(&key.PublicKey)}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			return
		}
		hs.upstream = r.Clone(r.Context())
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	policy, _ := ParsePolicy("GET /v1/events=public;POST /v1/events=role:organizer;GET /v1/me=authenticated")
	hs.h = New(Config{
		Upstream: u,
		Policy:   policy,
		Verifier: token.Verifier{Keys: func(k string) (*rsa.PublicKey, bool) {
			return &key.PublicKey, k == hs.kid
		}, Issuer: iss, Audience: aud},
		Ready:   func() bool { return true },
		Timeout: time.Second,
		Logger:  slog.New(slog.DiscardHandler),
	})
	return hs
}

func (hs *harness) token(t *testing.T, roles ...string) string {
	t.Helper()
	now := time.Now()
	raw, err := token.Sign(hs.key, hs.kid, token.Claims{
		Issuer: iss, Subject: "user-42", Audience: token.Audience{aud},
		IssuedAt: now.Unix(), NotBefore: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(), Roles: roles,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (hs *harness) do(method, path, bearer string, headers map[string]string) *httptest.ResponseRecorder {
	hs.upstream = nil
	req := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, req)
	return rec
}

func errCode(rec *httptest.ResponseRecorder) string {
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	return e.Error.Code
}

func TestSidecarDecisions(t *testing.T) {
	hs := newHarness(t)
	organizer := hs.token(t, "organizer")
	buyer := hs.token(t, "buyer")

	tests := []struct {
		name, method, path, bearer string
		headers                    map[string]string
		status                     int
		code                       string
		reachesUpstream            bool
	}{
		{"public route, no token", "GET", "/v1/events", "", nil, http.StatusTeapot, "", true},
		{"role route, no token", "POST", "/v1/events", "", nil, 401, "unauthorized", false},
		{"role route, garbage token", "POST", "/v1/events", "not.a.jwt", nil, 401, "unauthorized", false},
		{"role route, wrong role", "POST", "/v1/events", buyer, nil, 403, "insufficient_role", false},
		{"role route, right role", "POST", "/v1/events", organizer, nil, http.StatusTeapot, "", true},
		{"authenticated route, any role", "GET", "/v1/me", buyer, nil, http.StatusTeapot, "", true},
		{"no rule: deny even with a token", "DELETE", "/v1/events/1", organizer, nil, 403, "forbidden", false},
		{"spoofed role header without token", "POST", "/v1/events", "", map[string]string{"X-User-Roles": "organizer", "X-User-Id": "admin"}, 401, "unauthorized", false},
		{"basic auth is not a bearer", "POST", "/v1/events", "", map[string]string{"Authorization": "Basic YTpi"}, 401, "unauthorized", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := hs.do(tc.method, tc.path, tc.bearer, tc.headers)
			if rec.Code != tc.status || (tc.code != "" && errCode(rec) != tc.code) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
			if (hs.upstream != nil) != tc.reachesUpstream {
				t.Fatalf("reached upstream = %v, want %v", hs.upstream != nil, tc.reachesUpstream)
			}
			if rec.Code == 401 && rec.Header().Get("WWW-Authenticate") == "" {
				t.Error("401 without WWW-Authenticate")
			}
		})
	}
}

func TestIdentityHeadersComeOnlyFromTheToken(t *testing.T) {
	hs := newHarness(t)
	rec := hs.do("POST", "/v1/events", hs.token(t, "organizer", "buyer"), map[string]string{
		"X-User-Id": "someone-else", "X-User-Roles": "admin", "X-Forwarded-For": "203.0.113.7",
	})
	if rec.Code != http.StatusTeapot {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	u := hs.upstream
	if u.Header.Get("X-User-Id") != "user-42" || u.Header.Get("X-User-Roles") != "organizer,buyer" {
		t.Errorf("upstream identity = %q / %q", u.Header.Get("X-User-Id"), u.Header.Get("X-User-Roles"))
	}
	if u.Header.Get("Authorization") != "" {
		t.Error("bearer token forwarded to the service")
	}
	if u.Header.Get("X-Forwarded-For") != "203.0.113.7" {
		t.Errorf("gateway X-Forwarded-For lost: %q", u.Header.Get("X-Forwarded-For"))
	}

	// On a public route spoofed headers are dropped too.
	hs.do("GET", "/v1/events", "", map[string]string{"X-User-Id": "someone-else"})
	if got := hs.upstream.Header.Get("X-User-Id"); got != "" {
		t.Errorf("public route forwarded spoofed X-User-Id %q", got)
	}
}

func TestBusinessIdComesOnlyFromTheToken(t *testing.T) {
	hs := newHarness(t)
	now := time.Now()
	member, err := token.Sign(hs.key, hs.kid, token.Claims{
		Issuer: iss, Subject: "user-7", Audience: token.Audience{aud},
		IssuedAt: now.Unix(), NotBefore: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(),
		Roles: []string{"organizer"}, BusinessID: "biz-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := hs.do("POST", "/v1/events", member, map[string]string{"X-Business-Id": "biz-other"}); rec.Code != http.StatusTeapot {
		t.Fatalf("member: %d %s", rec.Code, rec.Body)
	}
	if got := hs.upstream.Header.Get("X-Business-Id"); got != "biz-1" {
		t.Errorf("member's business = %q, want the claim's", got)
	}

	// A token without the claim forwards none, whatever the client sent.
	hs.do("POST", "/v1/events", hs.token(t, "organizer"), map[string]string{"X-Business-Id": "biz-other"})
	if got := hs.upstream.Header.Get("X-Business-Id"); got != "" {
		t.Errorf("spoofed X-Business-Id reached the service: %q", got)
	}
	hs.do("GET", "/v1/events", "", map[string]string{"X-Business-Id": "biz-other"})
	if got := hs.upstream.Header.Get("X-Business-Id"); got != "" {
		t.Errorf("public route forwarded spoofed X-Business-Id %q", got)
	}
}

func TestJWKSRefreshOnUnknownKidIsRateLimited(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		_ = json.NewEncoder(w).Encode(token.JWKS{Keys: []token.JWK{token.PublicJWK(&key.PublicKey)}})
	}))
	defer srv.Close()

	clock := time.Unix(1_800_000_000, 0)
	c := &JWKSCache{URL: srv.URL, Client: srv.Client(), MinInterval: 30 * time.Second, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return clock }}
	if c.Ready() {
		t.Fatal("ready before first fetch")
	}
	if _, ok := c.Lookup(token.Thumbprint(&key.PublicKey)); !ok {
		t.Fatal("first lookup should fetch and find the key")
	}
	for range 100 {
		c.Lookup("random-kid-from-an-attacker")
	}
	if n := fetches.Load(); n != 1 {
		t.Fatalf("100 unknown kids caused %d fetches, want 1 (rate limited)", n)
	}
	clock = clock.Add(31 * time.Second)
	c.Lookup("another-unknown-kid")
	if n := fetches.Load(); n != 2 {
		t.Fatalf("after the interval: %d fetches, want 2", n)
	}
}

func TestTheGatewayDeadlineIsHonoured(t *testing.T) {
	hs := newHarness(t)
	ms := func(d time.Duration) string { return strconv.FormatInt(time.Now().Add(d).UnixMilli(), 10) }

	rec := hs.do(http.MethodGet, "/v1/events", "", map[string]string{DeadlineHeader: ms(-time.Second)})
	if rec.Code != http.StatusGatewayTimeout || errCode(rec) != "deadline_exceeded" || hs.upstream != nil {
		t.Fatalf("past deadline: %d %q, upstream reached=%v", rec.Code, errCode(rec), hs.upstream != nil)
	}

	future := ms(5 * time.Second)
	rec = hs.do(http.MethodGet, "/v1/events", "", map[string]string{DeadlineHeader: future})
	if rec.Code != http.StatusTeapot || hs.upstream == nil || hs.upstream.Header.Get(DeadlineHeader) != future {
		t.Fatalf("future deadline: %d; the service must still see the header", rec.Code)
	}

	if rec := hs.do(http.MethodGet, "/v1/events", "", map[string]string{DeadlineHeader: "soon"}); rec.Code != http.StatusTeapot {
		t.Fatalf("a malformed deadline is ignored, not fatal: %d", rec.Code)
	}
}

func TestUserEmailComesOnlyFromTheToken(t *testing.T) {
	hs := newHarness(t)
	now := time.Now()
	admin, err := token.Sign(hs.key, hs.kid, token.Claims{
		Issuer: iss, Subject: "user-9", Audience: token.Audience{aud},
		IssuedAt: now.Unix(), NotBefore: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(),
		Roles: []string{"organizer"}, Email: "admin@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	hs.do("POST", "/v1/events", admin, map[string]string{"X-User-Email": "someone@else.test"})
	if got := hs.upstream.Header.Get("X-User-Email"); got != "admin@example.com" {
		t.Errorf("X-User-Email = %q, want the claim's", got)
	}
	hs.do("POST", "/v1/events", hs.token(t, "organizer"), map[string]string{"X-User-Email": "someone@else.test"})
	if got := hs.upstream.Header.Get("X-User-Email"); got != "" {
		t.Errorf("spoofed X-User-Email reached the service: %q", got)
	}
}
