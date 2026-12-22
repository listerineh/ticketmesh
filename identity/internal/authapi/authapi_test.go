package authapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/password"
	"github.com/listerineh/ticketmesh/identity/internal/store"
	"github.com/listerineh/ticketmesh/identity/internal/token"
)

type memUsers struct {
	mu       sync.Mutex
	users    map[string]store.User
	clients  map[string]store.Client
	refresh  map[string]*memRefresh // by hex of the hash
	families map[string]bool        // revoked
	// businesses in the order they were made, each a second after the last.
	businesses []store.BusinessSummary
	audit      []store.BusinessCreated // the newest first
}

type memRefresh struct {
	family, userID string
	expiresAt      time.Time
	spentAt        *time.Time
}

// The in-memory store keeps the same rules as store.SpendRefresh; the
// Postgres version is tested in store_integration_test.go.
func (m *memUsers) IssueRefresh(_ context.Context, userID string, hash []byte, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refresh[string(hash)] = &memRefresh{family: "fam-" + string(hash[:4]), userID: userID, expiresAt: expiresAt}
	return nil
}

func (m *memUsers) SpendRefresh(_ context.Context, oldHash, nextHash []byte, now time.Time, grace, ttl time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.refresh[string(oldHash)]
	if !ok || m.families[t.family] || !now.Before(t.expiresAt) {
		return "", store.ErrRefreshInvalid
	}
	if t.spentAt != nil && now.Sub(*t.spentAt) > grace {
		if next, ok := m.refresh[string(nextHash)]; ok && next.family == t.family && next.spentAt == nil {
			return t.userID, nil // a lost answer (ADR 0011)
		}
		m.families[t.family] = true
		return "", store.ErrRefreshReused
	}
	if t.spentAt == nil {
		t.spentAt = &now
	}
	if _, ok := m.refresh[string(nextHash)]; !ok {
		m.refresh[string(nextHash)] = &memRefresh{family: t.family, userID: t.userID, expiresAt: now.Add(ttl)}
	}
	return t.userID, nil
}

func (m *memUsers) ByID(_ context.Context, id string) (store.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if u.ID == id {
			return u, nil
		}
	}
	return store.User{}, store.ErrNotFound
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

func (m *memUsers) CreateBusiness(_ context.Context, by store.Actor, name, email, hash string) (store.Business, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.ToLower(email)
	if _, ok := m.users[key]; ok {
		return store.Business{}, store.ErrEmailTaken
	}
	n := len(m.businesses) + 1
	b := store.Business{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", n), Name: name, MemberID: "user-" + key}
	m.users[key] = store.User{ID: b.MemberID, Email: email, PasswordHash: hash, Roles: []string{"business"}, BusinessID: b.ID}
	m.businesses = append(m.businesses, store.BusinessSummary{
		ID: b.ID, Name: name, MemberID: b.MemberID, MemberEmail: email,
		CreatedAt: now.Add(time.Duration(n) * time.Second),
	})
	m.audit = append([]store.BusinessCreated{{
		ID: fmt.Sprintf("a0000000-0000-4000-8000-%012d", n), At: now.Add(time.Duration(n) * time.Second), Actor: by, BusinessID: b.ID, BusinessName: name,
	}}, m.audit...)
	return b, nil
}

func (m *memUsers) BusinessAudit(_ context.Context, limit int, after *store.BusinessCursor) ([]store.BusinessCreated, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.audit
	if after != nil {
		i := slices.IndexFunc(rows, func(r store.BusinessCreated) bool { return r.ID == after.ID && r.At.Equal(after.CreatedAt) })
		if i < 0 {
			return nil, false, errors.New("the cursor names no row")
		}
		rows = rows[i+1:]
	}
	if len(rows) > limit {
		return rows[:limit], true, nil
	}
	return rows, false, nil
}

func (m *memUsers) ListBusinesses(_ context.Context, limit int, after *store.BusinessCursor) ([]store.BusinessSummary, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.BusinessSummary
	for i := len(m.businesses) - 1; i >= 0; i-- {
		b := m.businesses[i]
		if after != nil && !(b.CreatedAt.Before(after.CreatedAt) || (b.CreatedAt.Equal(after.CreatedAt) && b.ID < after.ID)) {
			continue
		}
		out = append(out, b)
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

func (m *memUsers) BusinessesByIDs(_ context.Context, ids []string) ([]store.BusinessSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.BusinessSummary
	for _, id := range ids {
		for _, b := range m.businesses {
			if b.ID == id {
				out = append(out, b)
			}
		}
	}
	return out, nil
}

func (m *memUsers) Ping(context.Context) error { return nil }

var now = time.Unix(1_800_000_000, 0)

// clock moves the API's time forward from now; tests reset it (none run in parallel).
var clock atomic.Value

func init() { clock.Store(time.Duration(0)) }

func advance(t *testing.T, d time.Duration) {
	t.Helper()
	clock.Store(clock.Load().(time.Duration) + d)
	t.Cleanup(func() { clock.Store(time.Duration(0)) })
}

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
	users := &memUsers{users: map[string]store.User{}, refresh: map[string]*memRefresh{}, families: map[string]bool{}, clients: map[string]store.Client{
		"orders": {ID: "orders", SecretHash: secretHash, Roles: []string{"service"}},
	}}
	h := New(users, ks, Config{
		Issuer: "http://auth:8081", Audience: "ticketmesh", TokenTTL: 15 * time.Minute, ServiceTokenTTL: 5 * time.Minute,
		Hashing: password.Params{MemoryKiB: 1024, Time: 1, Threads: 1},
		Now:     func() time.Time { return now.Add(clock.Load().(time.Duration)) },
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
	at := now.Add(clock.Load().(time.Duration))
	c, err := token.Verifier{Keys: ks.Lookup, Issuer: "http://auth:8081", Audience: "ticketmesh", Now: func() time.Time { return at }}.Verify(raw)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClaimsPerRole(t *testing.T) {
	h, users, ks := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	call(t, h, http.MethodPost, "/v1/auth/register", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"})

	// The email names the actor in the audit log (C24).
	if c := verify(t, ks, login(t, h, "admin@example.com")); !c.HasRole("admin") || c.BusinessID != "" || c.Email != "admin@example.com" {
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

func TestAdminListsBusinessesNewestFirstAPageAtATime(t *testing.T) {
	h, users, _ := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	admin := login(t, h, "admin@example.com")
	for i := 1; i <= 3; i++ {
		body := map[string]any{"name": fmt.Sprintf("Biz %d", i), "member": map[string]string{"email": fmt.Sprintf("m%d@biz.test", i), "password": "a-long-password-1"}}
		if rec := callAs(t, h, admin, http.MethodPost, "/v1/admin/businesses", body); rec.Code != http.StatusCreated {
			t.Fatalf("create %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	type page struct {
		Items []struct {
			ID, Name, CreatedAt string
			Member              struct{ ID, Email string }
		}
		NextCursor *string
	}
	read := func(path string) page {
		t.Helper()
		rec := callAs(t, h, admin, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		var p page
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := read("/v1/admin/businesses?limit=2")
	if len(first.Items) != 2 || first.Items[0].Name != "Biz 3" || first.Items[1].Name != "Biz 2" || first.NextCursor == nil {
		t.Fatalf("first page %+v", first)
	}
	if first.Items[0].Member.Email != "m3@biz.test" || first.Items[0].CreatedAt != now.Add(3*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("row %+v", first.Items[0])
	}
	second := read("/v1/admin/businesses?limit=2&cursor=" + *first.NextCursor)
	if len(second.Items) != 1 || second.Items[0].Name != "Biz 1" || second.NextCursor != nil {
		t.Fatalf("second page %+v", second)
	}
	if all := read("/v1/admin/businesses"); len(all.Items) != 3 || all.NextCursor != nil {
		t.Fatalf("default page %+v", all)
	}
}

func TestAdminReadsBusinessesByID(t *testing.T) {
	h, users, _ := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	admin := login(t, h, "admin@example.com")
	for i := 1; i <= 2; i++ {
		body := map[string]any{"name": fmt.Sprintf("Biz %d", i), "member": map[string]string{"email": fmt.Sprintf("m%d@biz.test", i), "password": "a-long-password-1"}}
		if rec := callAs(t, h, admin, http.MethodPost, "/v1/admin/businesses", body); rec.Code != http.StatusCreated {
			t.Fatalf("create %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	first, second := "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	unknown := "00000000-0000-4000-8000-0000000000ff"
	rec := callAs(t, h, admin, http.MethodGet, "/v1/admin/businesses?ids="+second+","+unknown+","+first, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	var page struct {
		Items []struct {
			ID     string
			Member struct{ Email string }
		}
		NextCursor *string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].ID != second || page.Items[1].ID != first ||
		page.Items[0].Member.Email != "m2@biz.test" || page.NextCursor != nil {
		t.Fatalf("page %+v", page)
	}
	many := strings.TrimSuffix(strings.Repeat(first+",", 101), ",")
	for _, bad := range []string{"", "nope", first + ",", many} {
		rec := callAs(t, h, admin, http.MethodGet, "/v1/admin/businesses?ids="+bad, nil)
		if rec.Code != http.StatusBadRequest || code(t, rec) != "validation_failed" {
			t.Fatalf("ids=%.40s: %d %s", bad, rec.Code, rec.Body)
		}
	}
}

func TestBusinessListRefuses(t *testing.T) {
	h, users, _ := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	seedUser(t, users, "member@biz.test", []string{"business"})
	call(t, h, http.MethodPost, "/v1/auth/register", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"})
	admin := login(t, h, "admin@example.com")
	notOurs := base64.RawURLEncoding.EncodeToString([]byte(`["2026-12-01T12:00:00Z","biz-1"]`))
	for _, tc := range []struct {
		name, bearer, query string
		status              int
		code                string
	}{
		{"no token", "", "", http.StatusUnauthorized, "unauthorized"},
		{"buyer", login(t, h, "ana@example.com"), "", http.StatusForbidden, "insufficient_role"},
		{"business member", login(t, h, "member@biz.test"), "", http.StatusForbidden, "insufficient_role"},
		{"limit 0", admin, "?limit=0", http.StatusBadRequest, "validation_failed"},
		{"limit 101", admin, "?limit=101", http.StatusBadRequest, "validation_failed"},
		{"cursor not base64", admin, "?cursor=%25%25", http.StatusBadRequest, "invalid_cursor"},
		{"cursor without a uuid", admin, "?cursor=" + notOurs, http.StatusBadRequest, "invalid_cursor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := callAs(t, h, tc.bearer, http.MethodGet, "/v1/admin/businesses"+tc.query, nil)
			if rec.Code != tc.status || code(t, rec) != tc.code {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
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

type pair struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int    `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	RefreshExpiresIn int    `json:"refresh_expires_in"`
}

func tokens(t *testing.T, rec *httptest.ResponseRecorder) pair {
	t.Helper()
	var p pair
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &p) != nil {
		t.Fatalf("want a token pair, got %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token pair is cacheable: %q", rec.Header().Get("Cache-Control"))
	}
	return p
}

func refreshWith(t *testing.T, h http.Handler, rt string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": rt})
}

func expectInvalidRefresh(t *testing.T, rec *httptest.ResponseRecorder, what string) {
	t.Helper()
	if rec.Code != http.StatusUnauthorized || code(t, rec) != "invalid_refresh" {
		t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
	}
}

func TestLoginReturnsARefreshTokenThatRotates(t *testing.T) {
	h, users, ks := setup(t)
	seedUser(t, users, "ana@example.com", []string{"buyer"})
	first := tokens(t, call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"}))
	if !token.WellFormedRefresh(first.RefreshToken) || first.RefreshExpiresIn != 30*24*3600 {
		t.Fatalf("login pair %+v", first)
	}

	advance(t, 14*time.Minute)
	second := tokens(t, refreshWith(t, h, first.RefreshToken))
	if second.RefreshToken == first.RefreshToken || second.AccessToken == first.AccessToken {
		t.Fatal("a refresh must rotate both tokens")
	}
	c := verify(t, ks, second.AccessToken)
	if c.Subject != "user-ana@example.com" || c.ExpiresAt != now.Add(14*time.Minute+15*time.Minute).Unix() {
		t.Fatalf("refreshed claims %+v", c)
	}
	// The successor rotates in turn.
	third := tokens(t, refreshWith(t, h, second.RefreshToken))
	if third.RefreshToken == second.RefreshToken {
		t.Fatal("the successor did not rotate")
	}
}

func TestRefreshGraceReuseAndRevocation(t *testing.T) {
	h, users, _ := setup(t)
	seedUser(t, users, "ana@example.com", []string{"buyer"})
	first := tokens(t, call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"}))
	second := tokens(t, refreshWith(t, h, first.RefreshToken))

	// Two requests raced: the late one, within 5 s, gets the same refresh token.
	advance(t, 5*time.Second)
	again := tokens(t, refreshWith(t, h, first.RefreshToken))
	if again.RefreshToken != second.RefreshToken {
		t.Fatal("a repeat within grace must answer the same successor")
	}

	// Later, while the successor has never been used, the answer was lost on
	// the way (ADR 0011): the same successor again, however late.
	advance(t, time.Minute)
	lost := tokens(t, refreshWith(t, h, first.RefreshToken))
	if lost.RefreshToken != second.RefreshToken {
		t.Fatal("a spent token whose successor is unused must answer that successor")
	}

	// Once the successor is used, the spent token is taken as stolen: refused,
	// and the family with it.
	third := tokens(t, refreshWith(t, h, second.RefreshToken))
	advance(t, time.Second)
	expectInvalidRefresh(t, refreshWith(t, h, first.RefreshToken), "late reuse")
	expectInvalidRefresh(t, refreshWith(t, h, third.RefreshToken), "successor of a revoked family")

	// A new login is a new family.
	fresh := tokens(t, call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"}))
	tokens(t, refreshWith(t, h, fresh.RefreshToken))
}

func TestRefreshRefusals(t *testing.T) {
	h, users, _ := setup(t)
	seedUser(t, users, "ana@example.com", []string{"buyer"})
	p := tokens(t, call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"}))

	expectInvalidRefresh(t, refreshWith(t, h, ""), "empty")
	expectInvalidRefresh(t, refreshWith(t, h, "not-a-token"), "malformed")
	expectInvalidRefresh(t, refreshWith(t, h, token.NewRefresh()), "unknown")
	if rec := call(t, h, http.MethodPost, "/v1/auth/refresh", `{"refresh_token":"x","extra":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	advance(t, 30*24*time.Hour)
	expectInvalidRefresh(t, refreshWith(t, h, p.RefreshToken), "expired")
}

func TestRefreshMintsFromTheAccountAsItIsNow(t *testing.T) {
	h, users, ks := setup(t)
	seedUser(t, users, "ana@example.com", []string{"buyer"})
	p := tokens(t, call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"}))
	u := users.users["ana@example.com"]
	u.Roles, u.BusinessID = []string{"business"}, "biz-1"
	users.users["ana@example.com"] = u

	c := verify(t, ks, tokens(t, refreshWith(t, h, p.RefreshToken)).AccessToken)
	if !c.HasRole("business") || c.HasRole("buyer") || c.BusinessID != "biz-1" {
		t.Fatalf("claims after a role change %+v", c)
	}
}

func TestConcurrentRefreshesShareOneSuccessor(t *testing.T) {
	h, users, _ := setup(t)
	seedUser(t, users, "ana@example.com", []string{"buyer"})
	p := tokens(t, call(t, h, http.MethodPost, "/v1/auth/token", map[string]string{"email": "ana@example.com", "password": "a-long-password-1"}))

	var wg sync.WaitGroup
	got := make(chan string, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := refreshWith(t, h, p.RefreshToken)
			var q pair
			_ = json.Unmarshal(rec.Body.Bytes(), &q)
			if rec.Code != http.StatusOK {
				got <- "status " + http.StatusText(rec.Code)
				return
			}
			got <- q.RefreshToken
		}()
	}
	wg.Wait()
	close(got)
	var first string
	for rt := range got {
		if first == "" {
			first = rt
		}
		if rt != first || !token.WellFormedRefresh(rt) {
			t.Fatalf("concurrent refreshes answered %q and %q", first, rt)
		}
	}
	if len(users.refresh) != 2 {
		t.Fatalf("family has %d tokens, want the spent one and one successor", len(users.refresh))
	}
}

func TestTheAuditLogSaysWhoCreatedEachBusiness(t *testing.T) {
	h, users, _ := setup(t)
	seedUser(t, users, "admin@example.com", []string{"admin"})
	seedUser(t, users, "buyer@example.com", []string{"buyer"})
	admin, buyer := login(t, h, "admin@example.com"), login(t, h, "buyer@example.com")
	const path = "/v1/admin/audit/businesses"
	if rec := callAs(t, h, admin, http.MethodGet, path, nil); strings.TrimSpace(rec.Body.String()) != `{"items":[],"nextCursor":null}` {
		t.Fatalf("empty: %d %s", rec.Code, rec.Body)
	}
	for i := 1; i <= 3; i++ {
		body := map[string]any{"name": fmt.Sprintf("Biz %d", i), "member": map[string]string{"email": fmt.Sprintf("m%d@biz.test", i), "password": "a-long-password-1"}}
		if rec := callAs(t, h, admin, http.MethodPost, "/v1/admin/businesses", body); rec.Code != http.StatusCreated {
			t.Fatalf("create %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	type page struct {
		Items []struct {
			ID, At, Action string
			Actor          struct{ ID, Email string }
			Target         struct{ Kind, ID, Name string }
		}
		NextCursor *string
	}
	read := func(query string) (p page) {
		t.Helper()
		rec := callAs(t, h, admin, http.MethodGet, path+query, nil)
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &p) != nil || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
		}
		return p
	}
	first := read("?limit=2")
	if len(first.Items) != 2 || first.NextCursor == nil {
		t.Fatalf("first page %+v", first)
	}
	row := first.Items[0]
	if row.Action != "business.created" || row.Actor.ID != users.users["admin@example.com"].ID || row.Actor.Email != "admin@example.com" ||
		row.Target.Kind != "business" || row.Target.ID != users.businesses[2].ID || row.Target.Name != "Biz 3" || row.At != now.Add(3*time.Second).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("row %+v", row)
	}
	if second := read("?limit=2&cursor=" + *first.NextCursor); len(second.Items) != 1 || second.Items[0].Target.Name != "Biz 1" || second.NextCursor != nil {
		t.Fatalf("second page %+v", second)
	}
	for _, c := range []struct {
		bearer, query, code string
		status              int
	}{
		{"", "", "unauthorized", http.StatusUnauthorized},
		{buyer, "", "insufficient_role", http.StatusForbidden},
		{admin, "?limit=0", "validation_failed", http.StatusBadRequest},
		{admin, "?limit=101", "validation_failed", http.StatusBadRequest},
		{admin, "?cursor=nope", "invalid_cursor", http.StatusBadRequest},
	} {
		if rec := callAs(t, h, c.bearer, http.MethodGet, path+c.query, nil); rec.Code != c.status || code(t, rec) != c.code {
			t.Errorf("%q: %d %s, want %d %s", c.query, rec.Code, rec.Body, c.status, c.code)
		}
	}
}
