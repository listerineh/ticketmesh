// Package authapi is the HTTP API of the auth service: registration, token
// issuance, JWKS and OIDC discovery metadata.
package authapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/httpx"
	"github.com/listerineh/ticketmesh/identity/internal/password"
	"github.com/listerineh/ticketmesh/identity/internal/store"
	"github.com/listerineh/ticketmesh/identity/internal/token"
)

// Users is the subset of the store the API needs.
type Users interface {
	Create(ctx context.Context, email, hash string, roles []string) (string, error)
	ByEmail(ctx context.Context, email string) (store.User, error)
	Ping(ctx context.Context) error
}

// Keys is the subset of the key set the API needs.
type Keys interface {
	Signer() token.SigningKey
	JWKS() token.JWKS
}

// Config of the API.
type Config struct {
	Issuer    string // also the base URL other services reach auth at
	Audience  string
	TokenTTL  time.Duration
	Hashing   password.Params
	Now       func() time.Time
	Lifecycle *httpx.Lifecycle
	Logger    *slog.Logger
}

const maxBody = 16 << 10

// New returns the API handler.
func New(users Users, keys Keys, cfg Config) http.Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	a := &api{users: users, keys: keys, cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/register", a.register)
	mux.HandleFunc("POST /v1/auth/token", a.token)
	mux.HandleFunc("GET /.well-known/jwks.json", a.jwks)
	mux.HandleFunc("GET /.well-known/openid-configuration", a.discovery)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", a.readyz)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, r, http.StatusNotFound, "route_not_found", "no route for "+r.URL.Path)
	})
	return mux
}

type api struct {
	users Users
	keys  Keys
	cfg   Config
}

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (c credentials) validate() (string, string) {
	addr, err := mail.ParseAddress(c.Email)
	if err != nil || addr.Address != c.Email || len(c.Email) > 254 {
		return "email", "must be a plain email address"
	}
	if n := len([]rune(c.Password)); n < password.MinLength || n > password.MaxLength {
		return "password", "must be 12 to 128 characters"
	}
	return "", ""
}

func (a *api) register(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if err := httpx.DecodeJSON(w, r, maxBody, &c); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if field, msg := c.validate(); field != "" {
		httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", field+": "+msg)
		return
	}
	hash, err := password.Hash(c.Password, a.cfg.Hashing)
	if err != nil {
		a.internal(w, r, err)
		return
	}
	// Self-registration always yields a buyer. Roles are never client input.
	roles := []string{"buyer"}
	id, err := a.users.Create(r.Context(), c.Email, hash, roles)
	if errors.Is(err, store.ErrEmailTaken) {
		httpx.WriteError(w, r, http.StatusConflict, "email_taken", "email already registered")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": id, "email": c.Email, "roles": roles})
}

func (a *api) token(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if err := httpx.DecodeJSON(w, r, maxBody, &c); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if len(c.Password) > password.MaxLength*4 {
		a.invalidCredentials(w, r)
		return
	}
	u, err := a.users.ByEmail(r.Context(), c.Email)
	switch {
	case errors.Is(err, store.ErrNotFound):
		_ = password.VerifyDummy(c.Password) // same cost as a real check
		a.invalidCredentials(w, r)
		return
	case err != nil:
		a.internal(w, r, err)
		return
	}
	if err := password.Verify(c.Password, u.PasswordHash); err != nil {
		a.invalidCredentials(w, r)
		return
	}

	now := a.cfg.Now()
	signer := a.keys.Signer()
	raw, err := token.Sign(signer.Key, signer.Kid, token.Claims{
		Issuer:    a.cfg.Issuer,
		Subject:   u.ID,
		Audience:  token.Audience{a.cfg.Audience},
		IssuedAt:  now.Unix(),
		NotBefore: now.Unix(),
		ExpiresAt: now.Add(a.cfg.TokenTTL).Unix(),
		ID:        token.NewID(),
		Roles:     u.Roles,
	})
	if err != nil {
		a.internal(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token": raw,
		"token_type":   "Bearer",
		"expires_in":   int(a.cfg.TokenTTL.Seconds()),
	})
}

func (a *api) jwks(w http.ResponseWriter, _ *http.Request) {
	// Short cache: verifiers pick up a rotated key within minutes.
	w.Header().Set("Cache-Control", "public, max-age=300")
	httpx.WriteJSON(w, http.StatusOK, a.keys.JWKS())
}

// discovery publishes OIDC-style metadata so verifiers find the JWKS from the
// issuer alone. It lists only what exists: there is no /authorize endpoint
// (no browser login flow yet), so it is not advertised.
func (a *api) discovery(w http.ResponseWriter, _ *http.Request) {
	base := strings.TrimRight(a.cfg.Issuer, "/")
	w.Header().Set("Cache-Control", "public, max-age=300")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"issuer":                                base,
		"jwks_uri":                              base + "/.well-known/jwks.json",
		"token_endpoint":                        base + "/v1/auth/token",
		"id_token_signing_alg_values_supported": []string{token.AlgRS256},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"subject_types_supported":               []string{"public"},
		"claims_supported":                      []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "roles"},
	})
}

func (a *api) readyz(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Lifecycle != nil && a.cfg.Lifecycle.Draining() {
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := a.users.Ping(ctx); err != nil {
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "database"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *api) invalidCredentials(w http.ResponseWriter, r *http.Request) {
	httpx.WriteError(w, r, http.StatusUnauthorized, "invalid_credentials", "email or password is incorrect")
}

func (a *api) internal(w http.ResponseWriter, r *http.Request, err error) {
	a.cfg.Logger.ErrorContext(r.Context(), "internal error", "err", err, "path", r.URL.Path)
	httpx.WriteError(w, r, http.StatusInternalServerError, "internal", "internal error")
}
