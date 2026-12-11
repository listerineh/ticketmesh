package e2e

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The organizer is seeded by compose (AUTH_DEV_SEED_ORGANIZER). These are
// test credentials for the local stack only.
func organizerCreds() map[string]string {
	email := os.Getenv("E2E_ORGANIZER_EMAIL")
	if email == "" {
		email = "organizer@ticketmesh.test"
	}
	pw := os.Getenv("E2E_ORGANIZER_PASSWORD")
	if pw == "" {
		pw = "local-organizer-pass"
	}
	return map[string]string{"email": email, "password": pw}
}

func login(t *testing.T, base string, creds map[string]string) string {
	t.Helper()
	resp, body := do(t, http.MethodPost, base+"/v1/auth/token", creds, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login %s: %d %s", creds["email"], resp.StatusCode, body)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("token response is cacheable: %q", resp.Header.Get("Cache-Control"))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(body, &tok)
	return tok.AccessToken
}

var (
	orgOnce  sync.Once
	orgToken string
)

// asOrganizer returns headers that authenticate as the seeded organizer.
func asOrganizer(t *testing.T) map[string]string {
	t.Helper()
	base := gatewayURL(t)
	orgOnce.Do(func() { orgToken = login(t, base, organizerCreds()) })
	return map[string]string{"Authorization": "Bearer " + orgToken}
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func claimsOf(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	_ = json.Unmarshal(raw, &c)
	return c
}

// TestAuthzThroughGatewayAndSidecar walks the access matrix of POST
// /v1/events end to end: gateway → catalog sidecar → catalog.
func TestAuthzThroughGatewayAndSidecar(t *testing.T) {
	base := gatewayURL(t)

	buyerCreds := map[string]string{"email": "buyer-" + suffix() + "@ticketmesh.test", "password": "a-long-buyer-password"}
	if resp, body := do(t, http.MethodPost, base+"/v1/auth/register", buyerCreds, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %s", resp.StatusCode, body)
	}
	buyer := login(t, base, buyerCreds)
	org := asOrganizer(t)

	// alg=none forgery claiming the organizer role.
	noneToken := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"http://auth:8081","sub":"x","aud":"ticketmesh","exp":4102444800,"roles":["organizer"]}`)) + "."

	// A real token with its payload swapped for one claiming organizer.
	parts := strings.Split(buyer, ".")
	escalated := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(
		`{"iss":"http://auth:8081","sub":"x","aud":"ticketmesh","exp":4102444800,"roles":["organizer"]}`)) + "." + parts[2]

	tests := []struct {
		name    string
		headers map[string]string
		status  int
		code    string
	}{
		{"no token", nil, http.StatusUnauthorized, "unauthorized"},
		{"spoofed identity headers", map[string]string{"X-User-Id": "admin", "X-User-Roles": "organizer"}, http.StatusUnauthorized, "unauthorized"},
		{"alg none forgery", bearer(noneToken), http.StatusUnauthorized, "unauthorized"},
		{"tampered payload", bearer(escalated), http.StatusUnauthorized, "unauthorized"},
		{"buyer lacks the role", bearer(buyer), http.StatusForbidden, "insufficient_role"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := do(t, http.MethodPost, base+"/v1/events", event("e2e-authz-"+suffix()), tc.headers)
			var e struct {
				Error struct{ Code string } `json:"error"`
			}
			_ = json.Unmarshal(body, &e)
			if resp.StatusCode != tc.status || e.Error.Code != tc.code {
				t.Fatalf("got %d %s", resp.StatusCode, body)
			}
			if resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
				t.Error("401 without WWW-Authenticate")
			}
		})
	}

	t.Run("organizer creates, createdBy is the token subject", func(t *testing.T) {
		resp, body := do(t, http.MethodPost, base+"/v1/events", event("e2e-authz-"+suffix()), org)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("got %d %s", resp.StatusCode, body)
		}
		var ev struct {
			CreatedBy string `json:"createdBy"`
		}
		_ = json.Unmarshal(body, &ev)
		if sub := claimsOf(t, orgToken)["sub"]; ev.CreatedBy == "" || ev.CreatedBy != sub {
			t.Fatalf("createdBy %q, token sub %v", ev.CreatedBy, sub)
		}
	})

	t.Run("reads stay public", func(t *testing.T) {
		if resp, body := do(t, http.MethodGet, base+"/v1/events?limit=1", nil, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d %s", resp.StatusCode, body)
		}
	})
}

func TestTokenClaimsAndDiscovery(t *testing.T) {
	base := gatewayURL(t)
	c := claimsOf(t, strings.TrimPrefix(asOrganizer(t)["Authorization"], "Bearer "))
	if c["iss"] != "http://auth:8081" || c["aud"] != "ticketmesh" || c["jti"] == "" {
		t.Errorf("claims %v", c)
	}
	if exp, iat := c["exp"].(float64), c["iat"].(float64); exp-iat != 900 {
		t.Errorf("token lifetime %vs, want 900s", exp-iat)
	}

	resp, body := do(t, http.MethodGet, base+"/.well-known/openid-configuration", nil, nil)
	var d map[string]any
	_ = json.Unmarshal(body, &d)
	if resp.StatusCode != http.StatusOK || d["jwks_uri"] != "http://auth:8081/.well-known/jwks.json" {
		t.Fatalf("discovery: %d %s", resp.StatusCode, body)
	}
	resp, body = do(t, http.MethodGet, base+"/.well-known/jwks.json", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"kty":"RSA"`) || strings.Contains(string(body), `"d":`) {
		t.Fatalf("jwks: %d %s", resp.StatusCode, body)
	}
}

func TestLoginFailuresAreUniform(t *testing.T) {
	base := gatewayURL(t)
	for name, creds := range map[string]map[string]string{
		"wrong password": {"email": organizerCreds()["email"], "password": "definitely-not-it"},
		"unknown user":   {"email": "ghost-" + suffix() + "@ticketmesh.test", "password": "definitely-not-it"},
	} {
		resp, body := do(t, http.MethodPost, base+"/v1/auth/token", creds, nil)
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "invalid_credentials") {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
		}
	}
}

// TestServiceTokenThroughGateway: the client_credentials grant (RFC 6749
// §4.4) that services use to call each other.
func TestServiceTokenThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	post := func(user, pass string) (*http.Response, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, base+"/v1/auth/token", strings.NewReader("grant_type=client_credentials"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(user, pass)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp, body
	}

	resp, body := post("orders", "local-orders-client-secret-0001")
	if resp.StatusCode != http.StatusOK || body["expires_in"] != 300.0 {
		t.Fatalf("got %d %v", resp.StatusCode, body)
	}
	c := claimsOf(t, body["access_token"].(string))
	if c["sub"] != "svc:orders" {
		t.Errorf("sub %v", c["sub"])
	}
	if roles, _ := c["roles"].([]any); len(roles) != 1 || roles[0] != "service" {
		t.Errorf("roles %v", c["roles"])
	}

	resp, body = post("orders", "wrong-secret-wrong-secret")
	if resp.StatusCode != http.StatusUnauthorized || body["error"] != "invalid_client" {
		t.Fatalf("wrong secret: %d %v", resp.StatusCode, body)
	}
}

// TestRefreshTokensThroughGateway is C9 end to end: a login's refresh token
// rotates, a repeat within the grace window gets the same answer, a spent token
// that comes back later gets it again while its successor is unused (ADR 0011),
// and revokes its family once the successor has been used.
func TestRefreshTokensThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	creds := map[string]string{"email": "refresh-" + suffix() + "@ticketmesh.test", "password": "a-long-buyer-password"}
	if resp, body := do(t, http.MethodPost, base+"/v1/auth/register", creds, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %s", resp.StatusCode, body)
	}
	type pair struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	read := func(resp *http.Response, body []byte) pair {
		t.Helper()
		var p pair
		if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &p) != nil || p.RefreshToken == "" {
			t.Fatalf("want a pair: %d %s", resp.StatusCode, body)
		}
		return p
	}
	refresh := func(rt string) (*http.Response, []byte) {
		return do(t, http.MethodPost, base+"/v1/auth/refresh", map[string]string{"refresh_token": rt}, nil)
	}

	first := read(do(t, http.MethodPost, base+"/v1/auth/token", creds, nil))
	second := read(refresh(first.RefreshToken))
	if second.RefreshToken == first.RefreshToken || claimsOf(t, second.AccessToken)["sub"] != claimsOf(t, first.AccessToken)["sub"] {
		t.Fatal("refresh did not rotate, or changed the user")
	}
	if again := read(refresh(first.RefreshToken)); again.RefreshToken != second.RefreshToken {
		t.Fatal("a repeat within the grace window must get the same refresh token")
	}

	// The new access token works where the old one did.
	if r, b := do(t, http.MethodGet, base+"/v1/orders", nil, bearer(second.AccessToken)); r.StatusCode != http.StatusOK {
		t.Fatalf("refreshed token refused: %d %s", r.StatusCode, b)
	}

	t.Run("after the grace window: a lost answer, then a copy", func(t *testing.T) {
		if testing.Short() {
			t.Skip("waits out the 5 s grace window")
		}
		time.Sleep(6 * time.Second)
		// The successor has never been used: the answer was lost on the way.
		if lost := read(refresh(first.RefreshToken)); lost.RefreshToken != second.RefreshToken {
			t.Fatal("a spent token whose successor is unused must get that successor again")
		}
		// The successor is used; after that the spent token can only be a copy.
		third := read(refresh(second.RefreshToken))
		// In this order: the spent token's return is what revokes the family.
		for _, c := range []struct{ name, token string }{
			{"the spent token", first.RefreshToken},
			{"the newest token", third.RefreshToken},
		} {
			r, b := refresh(c.token)
			if r.StatusCode != http.StatusUnauthorized || !strings.Contains(string(b), "invalid_refresh") {
				t.Errorf("%s: %d %s", c.name, r.StatusCode, b)
			}
		}
	})
}
