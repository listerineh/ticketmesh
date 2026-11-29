package authapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/password"
	"github.com/listerineh/ticketmesh/identity/internal/store"
	"github.com/listerineh/ticketmesh/identity/internal/token"
)

type memUsers struct {
	mu    sync.Mutex
	users map[string]store.User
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

func (m *memUsers) Ping(context.Context) error { return nil }

var now = time.Unix(1_800_000_000, 0)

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
	users := &memUsers{users: map[string]store.User{}}
	h := New(users, ks, Config{
		Issuer: "http://auth:8081", Audience: "ticketmesh", TokenTTL: 15 * time.Minute,
		Hashing: password.Params{MemoryKiB: 1024, Time: 1, Threads: 1},
		Now:     func() time.Time { return now },
		Logger:  slog.New(slog.DiscardHandler),
	})
	return h, users, ks
}

func call(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if s, ok := body.(string); ok {
		buf.WriteString(s)
	} else if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, &buf))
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
