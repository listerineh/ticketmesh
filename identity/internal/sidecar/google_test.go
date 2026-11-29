package sidecar

import (
	"crypto/rand"
	"crypto/rsa"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/token"
)

const (
	pushAudience = "https://payments-abc123-uc.a.run.app"
	pushAccount  = "pubsub-push@ticketmesh-prod.iam.gserviceaccount.com"
)

// googleHarness is a sidecar whose /internal routes accept only Google OIDC
// tokens from pushAccount; googleKey plays the part of Google's signing key.
type googleHarness struct {
	h         http.Handler
	googleKey *rsa.PrivateKey
	ours      *harness // a ticketmesh token issuer, to try the wrong kind of token
	upstream  *http.Request
}

func newGoogleHarness(t *testing.T, withGoogle bool) *googleHarness {
	t.Helper()
	gk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	gh := &googleHarness{googleKey: gk, ours: newHarness(t)}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gh.upstream = r.Clone(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	policy, err := ParsePolicy("POST /internal=google;GET /v1/me=authenticated")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Upstream: u, Policy: policy, Ready: func() bool { return true }, Timeout: time.Second,
		Logger: slog.New(slog.DiscardHandler),
		Verifier: token.Verifier{Keys: func(k string) (*rsa.PublicKey, bool) {
			return &gh.ours.key.PublicKey, k == gh.ours.kid
		}, Issuer: iss, Audience: aud},
	}
	if withGoogle {
		gkid := "google-key-1" // Google's kids are opaque, not RFC 7638 thumbprints
		cfg.Google = &GoogleAuth{
			Verifier: token.Verifier{Keys: func(k string) (*rsa.PublicKey, bool) { return &gk.PublicKey, k == gkid }, Audience: pushAudience},
			Invokers: map[string]bool{pushAccount: true},
		}
	}
	gh.h = New(cfg)
	return gh
}

func (gh *googleHarness) googleToken(t *testing.T, mutate func(*token.Claims)) string {
	t.Helper()
	now := time.Now()
	c := token.Claims{
		Issuer: "https://accounts.google.com", Subject: "113456789012345678901", Audience: token.Audience{pushAudience},
		IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix(), Email: pushAccount, EmailVerified: true,
	}
	if mutate != nil {
		mutate(&c)
	}
	raw, err := token.Sign(gh.googleKey, "google-key-1", c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (gh *googleHarness) post(path, bearerToken string, extra map[string]string) *httptest.ResponseRecorder {
	gh.upstream = nil
	req := httptest.NewRequest(http.MethodPost, path, nil)
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	gh.h.ServeHTTP(rec, req)
	return rec
}

func TestGoogleRuleAcceptsOnlyTheConfiguredServiceAccount(t *testing.T) {
	gh := newGoogleHarness(t, true)

	rec := gh.post("/internal/pubsub/orders-placed", gh.googleToken(t, nil), map[string]string{"X-User-Id": "spoofed"})
	if rec.Code != http.StatusNoContent || gh.upstream == nil {
		t.Fatalf("valid push token: %d", rec.Code)
	}
	if got := gh.upstream.Header.Get("X-User-Id"); got != "google:"+pushAccount {
		t.Fatalf("identity must come from the token, got %q", got)
	}
	if gh.upstream.Header.Get("Authorization") != "" {
		t.Fatal("the token must not reach the service")
	}

	legacy := gh.googleToken(t, func(c *token.Claims) { c.Issuer = "accounts.google.com" })
	if rec := gh.post("/internal/tick", legacy, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("Google's other issuer spelling: %d", rec.Code)
	}

	cases := []struct {
		name   string
		tok    string
		status int
		code   string
	}{
		{"no token", "", http.StatusUnauthorized, "unauthorized"},
		{"another service account", gh.googleToken(t, func(c *token.Claims) { c.Email = "someone@evil.iam.gserviceaccount.com" }), http.StatusForbidden, "not_an_invoker"},
		{"email not verified", gh.googleToken(t, func(c *token.Claims) { c.EmailVerified = false }), http.StatusForbidden, "not_an_invoker"},
		{"token for another service", gh.googleToken(t, func(c *token.Claims) { c.Audience = token.Audience{"https://orders-x.run.app"} }), http.StatusUnauthorized, "unauthorized"},
		{"not Google's issuer", gh.googleToken(t, func(c *token.Claims) { c.Issuer = "https://evil.example" }), http.StatusUnauthorized, "unauthorized"},
		{"expired", gh.googleToken(t, func(c *token.Claims) { c.ExpiresAt = time.Now().Add(-time.Hour).Unix() }), http.StatusUnauthorized, "unauthorized"},
		{"a valid ticketmesh token", gh.ours.token(t, "service"), http.StatusUnauthorized, "unauthorized"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := gh.post("/internal/pubsub/orders-placed", c.tok, nil)
			if rec.Code != c.status || errCode(rec) != c.code || gh.upstream != nil {
				t.Fatalf("got %d %q (upstream reached=%v), want %d %q", rec.Code, errCode(rec), gh.upstream != nil, c.status, c.code)
			}
		})
	}
}

func TestGoogleTokensDoNotOpenUserRoutes(t *testing.T) {
	gh := newGoogleHarness(t, true)
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+gh.googleToken(t, nil))
	rec := httptest.NewRecorder()
	gh.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("a Google token is not a ticketmesh identity: %d", rec.Code)
	}
}

func TestGoogleRuleIsClosedWhenNotConfigured(t *testing.T) {
	gh := newGoogleHarness(t, false)
	if rec := gh.post("/internal/tick", gh.googleToken(t, nil), nil); rec.Code != http.StatusForbidden || gh.upstream != nil {
		t.Fatalf("without SIDECAR_GOOGLE_AUDIENCE the route must stay closed: %d", rec.Code)
	}
}

func TestPolicyParsesGoogle(t *testing.T) {
	p, err := ParsePolicy("POST /internal=google")
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := p.Match(http.MethodPost, "/internal/pubsub/x"); !ok || !r.Access.Google {
		t.Fatalf("rule %+v", r)
	}
}

func TestByProtocolRoutesGRPCSeparately(t *testing.T) {
	var got string
	h := ByProtocol(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got = "http" }),
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got = "grpc" }),
	)
	for ct, want := range map[string]string{"application/grpc": "grpc", "application/grpc+proto": "grpc", "application/json": "http", "": "http"} {
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		if got != want {
			t.Fatalf("content type %q went to %s, want %s", ct, got, want)
		}
	}
}
