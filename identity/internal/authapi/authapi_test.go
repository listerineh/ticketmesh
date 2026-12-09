package authapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/password"
	"github.com/listerineh/ticketmesh/identity/internal/store"
	"github.com/listerineh/ticketmesh/identity/internal/token"
)

type memUsers struct {
	mu      sync.Mutex
	users   map[string]store.User
	clients map[string]store.Client
}

func (m *memUsers) ClientByID(_ context.Context, id string) (store.Client, error) {
	c, ok := m.clients[id]
	if !ok {
		return store.Client{}, store.ErrClientNotFound
	}
	return c, nil
}

func (m *memUsers) Create(_ context.Context, email, hash string, roles []string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.ToLower(email)
	if _, ok := m.users[key]; ok {
		return "", store.ErrEmailTaken
	}
	id := "user-" + key
	m.users[key] = store.User{ID: id, Email: email, PasswordHash: hash, Roles: roles}
	return id, nil
}

func (m *memUsers) ByEmail(_ context.Context, email string) (store.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[strings.ToLower(email)]
	if !ok {
		return store.User{}, store.ErrNotFound
	}
	return u, nil
}

func (m *memUsers) CreateBusiness(_ context.Context, name, email, hash string) (store.Business, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.ToLower(email)
	if _, ok := m.users[key]; ok {
		return store.Business{}, store.ErrEmailTaken
	}
	b := store.Business{ID: "biz-" + name, Name: name, MemberID: "user-" + key}
	m.users[key] = store.User{ID: b.MemberID, Email: email, PasswordHash: hash, Roles: []string{"business"}, BusinessID: b.ID}
	return b, nil
}

func (m *memUsers) Ping(context.Context) error { return nil }

var now = time.Unix(1_800_000_000, 0)

const ordersSecret = "test-orders-client-secret-0123456789"

func setup(t *testing.T) (http.Handler, *memUsers, *token.KeySet) {
	t.Helper()
	dir := t.TempDir()
	if _, err := token.GenerateKeyFile(dir, now); err != nil {
		t.Fatal(err)
	}
	ks, err := token.LoadKeySet(dir)
	if err != nil {
		t.Fatal(err)
	}
	secretHash, err := password.Hash(ordersSecret, password.Params{MemoryKiB: 1024, Time: 1, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	users := &memUsers{users: map[string]store.User{}, clients: map[string]store.Client{
		"orders": {ID: "orders", SecretHash: secretHash, Roles: []string{"service"}},
	}}
	h := New(users, ks, Config{
		Issuer: "http://auth:8081", Audience: "ticketmesh", TokenTTL: 15 * time.Minute, ServiceTokenTTL: 5 * time.Minute,
		Hashing: password.Params{MemoryKiB: 1024, Time: 1, Threads: 1},
		Now:     func() time.Time { return now },
		Logger:  slog.New(slog.DiscardHandler),
	})
	return h, users, ks
}

func call(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return callAs(t, h, "", method, path, body)
}

func callAs(t *testing.T, h http.Handler, bearer, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if s, ok := body.(string); ok {
		buf.WriteString(s)
	} else if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, &buf)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	h.ServeHTTP(rec, req)
	return rec
}

func code(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	return e.Error.Code
}

func TestRegisterThenToken(t *testing.T) {
	h, _, ks := setup(t)
	creds := map[string]string{"email": "ana@example.com", "password": "a-long-password-1"}

	rec := call(t, h, http.MethodPost, "/v1/auth/register", creds)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"roles":["buyer"]`) {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}

	rec = call(t, h, http.MethodPost, "/v1/auth/token", creds)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token: %d %s cache=%q", rec.Code, rec.Body, rec.Header().Get("Cache-Control"))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tok)
	if tok.TokenType != "Bearer" || tok.ExpiresIn != 900 {
		t.Fatalf("token response %+v", tok)
	}

	claims, err := token.Verifier{Keys: ks.Lookup, Issuer: "http://auth:8081", Audience: "ticketmesh", Now: func() time.Time { return now }}.Verify(tok.AccessToken)
	if err != nil {
		t.Fatalf("issued token does not verify: %v", err)
	}
	if claims.Subject != "user-ana@example.com" || !claims.HasRole("buyer") || claims.ExpiresAt != now.Add(15*time.Minute).Unix() {
		t.Fatalf("claims %+v", claims)
	}
}

func TestRegisterValidation(t *testing.T) {
	h, _, _ := setup(t)
	tests := []struct {
		name   string
		body   any
		status int
		code   string
	}{
		{"short password", map[string]string{"email": "a@b.co", "password": "short"}, 400, "validation_failed"},
		{"display-name email", map[string]string{"email": "Ana <a@b.co>", "password": "a-long-password-1"}, 400, "validation_failed"},
		{"not an email", map[string]string{"email": "nope", "password": "a-long-password-1"}, 400, "validation_failed"},
		{"client picks a role", map[string]any{"email": "a@b.co", "password": "a-long-password-1", "roles": []string{"organizer"}}, 400, "bad_request"},
		{"trailing data", `{"email":"a@b.co","password":"a-long-password-1"}{}`, 400, "bad_request"},
		{"malformed", `{"email":`, 400, "bad_request"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(t, h, http.MethodPost, "/v1/auth/register", tc.body)
			if rec.Code != tc.status || code(t, rec) != tc.code {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestDuplicateEmailIsCaseInsensitive(t *testing.T) {
	h, _, _ := setup(t)
	call(t, h, http.MethodPost, "/v1/auth/register", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"})
	rec := call(t, h, http.MethodPost, "/v1/auth/register", map[string]string{"email": "ANA@example.com", "password": "a-long-password-1"})
	if rec.Code != http.StatusConflict || code(t, rec) != "email_taken" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

// TestLoginFailuresLookTheSame: unknown user and wrong password must be
// indistinguishable to the caller (same status, same code, same body shape).
func TestLoginFailuresLookTheSame(t *testing.T) {
	h, _, _ := setup(t)
	call(t, h, http.MethodPost, "/v1/auth/register", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"})

	wrong := call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "ana@example.com", "password": "not-the-password"})
	unknown := call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "nobody@example.com", "password": "not-the-password"})
	for name, rec := range map[string]*httptest.ResponseRecorder{"wrong password": wrong, "unknown user": unknown} {
		if rec.Code != http.StatusUnauthorized || code(t, rec) != "invalid_credentials" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

func TestJWKSAndDiscovery(t *testing.T) {
	h, _, ks := setup(t)
	rec := call(t, h, http.MethodGet, "/.well-known/jwks.json", nil)
	keys, err := token.ParseJWKS(rec.Body.Bytes())
	if err != nil || keys[ks.Signer().Kid] == nil {
		t.Fatalf("jwks: %v %s", err, rec.Body)
	}
	if strings.Contains(rec.Body.String(), `"d"`) || strings.Contains(rec.Body.String(), `"p"`) {
		t.Fatal("JWKS leaks private key material")
	}

	rec = call(t, h, http.MethodGet, "/.well-known/openid-configuration", nil)
	var d map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	if d["issuer"] != "http://auth:8081" || d["jwks_uri"] != "http://auth:8081/.well-known/jwks.json" {
		t.Fatalf("discovery %v", d)
	}
	if _, ok := d["authorization_endpoint"]; ok {
		t.Error("advertises an authorization endpoint that does not exist")
	}
}

func form(t *testing.T, h http.Handler, values url.Values, basicUser, basicPass string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/token", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basicUser != "" {
		req.SetBasicAuth(basicUser, basicPass)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func oauthCode(rec *httptest.ResponseRecorder) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	return e.Error
}

func TestClientCredentials(t *testing.T) {
	h, _, ks := setup(t)
	grant := url.Values{"grant_type": {"client_credentials"}}

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"client_secret_basic": form(t, h, grant, "orders", ordersSecret),
		"client_secret_post":  form(t, h, url.Values{"grant_type": {"client_credentials"}, "client_id": {"orders"}, "client_secret": {ordersSecret}}, "", ""),
	} {
		t.Run(name, func(t *testing.T) {
			if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
			var tok struct {
				AccessToken string `json:"access_token"`
				ExpiresIn   int    `json:"expires_in"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &tok)
			if tok.ExpiresIn != 300 {
				t.Fatalf("service token lives %ds, want 300", tok.ExpiresIn)
			}
			c, err := token.Verifier{Keys: ks.Lookup, Issuer: "http://auth:8081", Audience: "ticketmesh", Now: func() time.Time { return now }}.Verify(tok.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			if c.Subject != "svc:orders" || !c.HasRole("service") || c.HasRole("buyer") {
				t.Fatalf("claims %+v", c)
			}
		})
	}
}

func TestClientCredentialsRejects(t *testing.T) {
	h, _, _ := setup(t)
	grant := url.Values{"grant_type": {"client_credentials"}}
	tests := []struct {
		name       string
		rec        *httptest.ResponseRecorder
		status     int
		code       string
		authHeader bool
	}{
		{"wrong secret", form(t, h, grant, "orders", "not-the-secret"), 401, "invalid_client", true},
		{"unknown client", form(t, h, grant, "ghost", "whatever-secret"), 401, "invalid_client", true},
		{"no credentials", form(t, h, grant, "", ""), 401, "invalid_client", true},
		{"wrong grant", form(t, h, url.Values{"grant_type": {"password"}}, "orders", ordersSecret), 400, "unsupported_grant_type", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.rec.Code != tc.status || oauthCode(tc.rec) != tc.code {
				t.Fatalf("got %d %s", tc.rec.Code, tc.rec.Body)
			}
			if tc.authHeader && tc.rec.Header().Get("WWW-Authenticate") == "" {
				t.Error("401 without WWW-Authenticate")
			}
		})
	}
	// Unknown client and wrong secret must be indistinguishable.
	if a, b := tests[0].rec.Body.String(), tests[1].rec.Body.String(); a != b {
		t.Errorf("unknown client and wrong secret differ:\n%s\n%s", a, b)
	}
}

// seedUser adds an account with any roles, as the dev seed would.
func seedUser(t *testing.T, users *memUsers, email string, roles []string) {
	t.Helper()
	hash, err := password.Hash("a-long-password-1", password.Params{MemoryKiB: 1024, Time: 1, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	users.users[strings.ToLower(email)] = store.User{ID: "user-" + email, Email: email, PasswordHash: hash, Roles: roles}
}

func login(t *testing.T, h http.Handler, email string) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": email, "password": "a-long-password-1"})
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tok); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("login %s: %d %s", email, rec.Code, rec.Body)
	}
	return tok.AccessToken
}

func verify(t *testing.T, ks *token.KeySet, raw string) token.Claims {
	t.Helper()
	c, err := token.Verifier{Keys: ks.Lookup, Issuer: "http://auth:8081", Audience: "ticketmesh", Now: func() time.Time { return now }}.Verify(raw)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClaimsPerRole(t *testing.T) {
	h, users, ks := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	call(t, h, http.MethodPost, "/v1/auth/register", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"})

	if c := verify(t, ks, login(t, h, "admin@example.com")); !c.HasRole("admin") || c.BusinessID != "" {
		t.Fatalf("admin claims %+v", c)
	}
	buyer := login(t, h, "ana@example.com")
	if c := verify(t, ks, buyer); !c.HasRole("buyer") || c.BusinessID != "" {
		t.Fatalf("buyer claims %+v", c)
	}
	// No business_id key at all for someone who is not a member.
	payload, _ := base64.RawURLEncoding.DecodeString(strings.Split(buyer, ".")[1])
	if strings.Contains(string(payload), "business_id") {
		t.Fatalf("buyer token carries business_id: %s", payload)
	}
}

func TestAdminCreatesABusinessWhoseMemberLogsIn(t *testing.T) {
	h, users, ks := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	admin := login(t, h, "admin@example.com")
	body := map[string]any{"name": "  Sample productions ", "member": map[string]string{"email": "owner@biz.test", "password": "a-long-password-1"}}

	rec := callAs(t, h, admin, http.MethodPost, "/v1/admin/businesses", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var got struct {
		ID     string
		Name   string
		Member struct{ ID, Email string }
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.ID == "" || got.Name != "Sample productions" || got.Member.Email != "owner@biz.test" {
		t.Fatalf("answer %+v", got)
	}

	c := verify(t, ks, login(t, h, "owner@biz.test"))
	if !c.HasRole("business") || c.HasRole("buyer") || c.BusinessID != got.ID || c.Subject != got.Member.ID {
		t.Fatalf("member claims %+v", c)
	}

	if rec := callAs(t, h, admin, http.MethodPost, "/v1/admin/businesses", body); rec.Code != http.StatusConflict || code(t, rec) != "email_taken" {
		t.Fatalf("taken email: %d %s", rec.Code, rec.Body)
	}
}

func TestAdminEndpointRefuses(t *testing.T) {
	h, users, ks := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	seedUser(t, users, "member@biz.test", []string{"business"})
	call(t, h, http.MethodPost, "/v1/auth/register", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"})
	admin := login(t, h, "admin@example.com")
	valid := map[string]any{"name": "Biz", "member": map[string]string{"email": "new@biz.test", "password": "a-long-password-1"}}

	// A token for another audience, signed with the right key.
	signer := ks.Signer()
	foreign, _ := token.Sign(signer.Key, signer.Kid, token.Claims{
		Issuer: "http://auth:8081", Subject: "x", Audience: token.Audience{"elsewhere"},
		IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(), Roles: []string{"admin"},
	})

	for _, tc := range []struct {
		name   string
		bearer string
		body   any
		status int
		code   string
	}{
		{"no token", "", valid, http.StatusUnauthorized, "unauthorized"},
		{"garbage token", "a.b.c", valid, http.StatusUnauthorized, "unauthorized"},
		{"other audience", foreign, valid, http.StatusUnauthorized, "unauthorized"},
		{"buyer", login(t, h, "ana@example.com"), valid, http.StatusForbidden, "insufficient_role"},
		{"business member", login(t, h, "member@biz.test"), valid, http.StatusForbidden, "insufficient_role"},
		{"blank name", admin, map[string]any{"name": "  ", "member": map[string]string{"email": "n@biz.test", "password": "a-long-password-1"}}, http.StatusBadRequest, "validation_failed"},
		{"long name", admin, map[string]any{"name": strings.Repeat("x", 121), "member": map[string]string{"email": "n@biz.test", "password": "a-long-password-1"}}, http.StatusBadRequest, "validation_failed"},
		{"short password", admin, map[string]any{"name": "Biz", "member": map[string]string{"email": "n@biz.test", "password": "short"}}, http.StatusBadRequest, "validation_failed"},
		{"unknown field", admin, `{"name":"Biz","roles":["admin"]}`, http.StatusBadRequest, "bad_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := callAs(t, h, tc.bearer, http.MethodPost, "/v1/admin/businesses", tc.body)
			if rec.Code != tc.status || code(t, rec) != tc.code {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
	}
	if _, err := users.ByEmail(context.Background(), "new@biz.test"); err == nil {
		t.Fatal("a refused request created an account")
	}
}
