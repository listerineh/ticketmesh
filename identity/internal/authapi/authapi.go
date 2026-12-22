// Package authapi is the HTTP API of the auth service: registration, token
// issuance, JWKS and OIDC discovery metadata.
package authapi

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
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
	ClientByID(ctx context.Context, id string) (store.Client, error)
	CreateBusiness(ctx context.Context, by store.Actor, name, email, hash string) (store.Business, error)
	BusinessAudit(ctx context.Context, limit int, after *store.BusinessCursor) ([]store.BusinessCreated, bool, error)
	ListBusinesses(ctx context.Context, limit int, after *store.BusinessCursor) ([]store.BusinessSummary, bool, error)
	BusinessesByIDs(ctx context.Context, ids []string) ([]store.BusinessSummary, error)
	ByID(ctx context.Context, id string) (store.User, error)
	IssueRefresh(ctx context.Context, userID string, hash []byte, expiresAt time.Time) error
	SpendRefresh(ctx context.Context, oldHash, nextHash []byte, now time.Time, grace, ttl time.Duration) (string, error)
	Ping(ctx context.Context) error
}

// Keys is the subset of the key set the API needs.
type Keys interface {
	Signer() token.SigningKey
	JWKS() token.JWKS
	Lookup(kid string) (*rsa.PublicKey, bool)
}

// Config of the API.
type Config struct {
	Issuer   string // also the base URL other services reach auth at
	Audience string
	TokenTTL time.Duration
	// ServiceTokenTTL is shorter than TokenTTL: services fetch a new token
	// cheaply and often, so a leaked one is useful for less time.
	ServiceTokenTTL time.Duration
	// RefreshTTL is how long a refresh token lasts unused (30 days); each
	// refresh starts it again. RefreshGrace is how late a spent one may come
	// back and still get the same answer (ADR 0010).
	RefreshTTL   time.Duration
	RefreshGrace time.Duration
	Hashing      password.Params
	Now          func() time.Time
	Lifecycle    *httpx.Lifecycle
	Logger       *slog.Logger
}

const maxBody = 16 << 10

// New returns the API handler.
func New(users Users, keys Keys, cfg Config) http.Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RefreshTTL == 0 {
		cfg.RefreshTTL = 30 * 24 * time.Hour
	}
	if cfg.RefreshGrace == 0 {
		cfg.RefreshGrace = 5 * time.Second
	}
	a := &api{users: users, keys: keys, cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/register", a.register)
	mux.HandleFunc("POST /v1/auth/token", a.token)
	mux.HandleFunc("POST /v1/auth/refresh", a.refresh)
	mux.HandleFunc("POST /v1/admin/businesses", a.createBusiness)
	mux.HandleFunc("GET /v1/admin/businesses", a.listBusinesses)
	mux.HandleFunc("GET /v1/admin/audit/businesses", a.auditBusinesses)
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
	// OAuth 2.0 (RFC 6749 §4.4): services send a form-encoded
	// grant_type=client_credentials. User login stays JSON.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "application/x-www-form-urlencoded" {
		a.clientCredentials(w, r)
		return
	}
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

	refresh := token.NewRefresh()
	if err := a.users.IssueRefresh(r.Context(), u.ID, token.HashRefresh(refresh), a.cfg.Now().Add(a.cfg.RefreshTTL)); err != nil {
		a.internal(w, r, err)
		return
	}
	a.issue(w, r, u, refresh)
}

// refresh is C9: it spends a refresh token and answers the next pair. Every
// refusal looks the same to the client; reuse is logged, since it may be theft.
func (a *api) refresh(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := httpx.DecodeJSON(w, r, maxBody, &in); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if !token.WellFormedRefresh(in.RefreshToken) {
		a.invalidRefresh(w, r)
		return
	}
	next := token.NextRefresh(a.keys.Signer(), in.RefreshToken)
	userID, err := a.users.SpendRefresh(r.Context(), token.HashRefresh(in.RefreshToken), token.HashRefresh(next),
		a.cfg.Now(), a.cfg.RefreshGrace, a.cfg.RefreshTTL)
	switch {
	case errors.Is(err, store.ErrRefreshReused):
		a.cfg.Logger.WarnContext(r.Context(), "refresh token reused after the grace window; family revoked")
		a.invalidRefresh(w, r)
		return
	case errors.Is(err, store.ErrRefreshInvalid):
		a.invalidRefresh(w, r)
		return
	case err != nil:
		a.internal(w, r, err)
		return
	}
	u, err := a.users.ByID(r.Context(), userID)
	if errors.Is(err, store.ErrNotFound) {
		a.invalidRefresh(w, r)
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	a.issue(w, r, u, next)
}

// issue answers an access token for the account as it is now, with a refresh token.
func (a *api) issue(w http.ResponseWriter, r *http.Request, u store.User, refresh string) {
	now := a.cfg.Now()
	signer := a.keys.Signer()
	raw, err := token.Sign(signer.Key, signer.Kid, token.Claims{
		Issuer:     a.cfg.Issuer,
		Subject:    u.ID,
		Audience:   token.Audience{a.cfg.Audience},
		IssuedAt:   now.Unix(),
		NotBefore:  now.Unix(),
		ExpiresAt:  now.Add(a.cfg.TokenTTL).Unix(),
		ID:         token.NewID(),
		Roles:      u.Roles,
		BusinessID: u.BusinessID,
		// Who acted, for the audit log (C24, F6 slice b); the sidecar forwards it.
		Email: u.Email,
	})
	if err != nil {
		a.internal(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token":       raw,
		"token_type":         "Bearer",
		"expires_in":         int(a.cfg.TokenTTL.Seconds()),
		"refresh_token":      refresh,
		"refresh_expires_in": int(a.cfg.RefreshTTL.Seconds()),
	})
}

func (a *api) invalidRefresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteError(w, r, http.StatusUnauthorized, "invalid_refresh", "refresh token is not valid")
}

// oauthError writes an RFC 6749 §5.2 error. This endpoint answers OAuth
// clients, so it uses their format instead of the ticketmesh envelope.
func oauthError(w http.ResponseWriter, status int, code, desc string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="ticketmesh"`)
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (a *api) clientCredentials(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "malformed form body")
		return
	}
	if gt := r.PostForm.Get("grant_type"); gt != "client_credentials" {
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "only client_credentials is accepted as a form")
		return
	}
	// RFC 6749 §2.3.1: HTTP Basic is the method servers must support;
	// client_secret_post (form params) is the allowed alternative.
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id == "" || secret == "" || len(secret) > password.MaxLength*4 {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}
	client, err := a.users.ClientByID(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrClientNotFound):
		_ = password.VerifyDummy(secret) // same cost as a real check
		oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	case err != nil:
		a.internal(w, r, err)
		return
	}
	if err := password.Verify(secret, client.SecretHash); err != nil {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	ttl := a.cfg.ServiceTokenTTL
	if ttl == 0 {
		ttl = 5 * time.Minute
	}
	now := a.cfg.Now()
	signer := a.keys.Signer()
	raw, err := token.Sign(signer.Key, signer.Kid, token.Claims{
		Issuer:   a.cfg.Issuer,
		Subject:  "svc:" + client.ID, // never collides with a user id
		Audience: token.Audience{a.cfg.Audience},
		IssuedAt: now.Unix(), NotBefore: now.Unix(), ExpiresAt: now.Add(ttl).Unix(),
		ID:    token.NewID(),
		Roles: client.Roles,
	})
	if err != nil {
		a.internal(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"access_token": raw, "token_type": "Bearer", "expires_in": int(ttl.Seconds())})
}

type businessInput struct {
	Name   string      `json:"name"`
	Member credentials `json:"member"`
}

// createBusiness is C8: an admin creates a business and its first member, who
// logs in with role business and a business_id claim (ADR 0010). Auth has no
// sidecar, so it checks the bearer token itself, with its own keys.
func (a *api) createBusiness(w http.ResponseWriter, r *http.Request) {
	claims, ok := a.bearer(w, r)
	if !ok {
		return
	}
	if !claims.HasRole("admin") {
		httpx.WriteError(w, r, http.StatusForbidden, "insufficient_role", "admin only")
		return
	}
	if claims.Email == "" {
		httpx.WriteError(w, r, http.StatusForbidden, "insufficient_role", "the audit log names the admin by email; the token has none")
		return
	}
	var in businessInput
	if err := httpx.DecodeJSON(w, r, maxBody, &in); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if n := len([]rune(in.Name)); n < 1 || n > 120 {
		httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", "name: must be 1 to 120 characters")
		return
	}
	if field, msg := in.Member.validate(); field != "" {
		httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", "member."+field+": "+msg)
		return
	}
	hash, err := password.Hash(in.Member.Password, a.cfg.Hashing)
	if err != nil {
		a.internal(w, r, err)
		return
	}
	b, err := a.users.CreateBusiness(r.Context(), store.Actor{ID: claims.Subject, Email: claims.Email}, in.Name, in.Member.Email, hash)
	if errors.Is(err, store.ErrEmailTaken) {
		httpx.WriteError(w, r, http.StatusConflict, "email_taken", "email already registered")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	a.cfg.Logger.InfoContext(r.Context(), "business created", "business_id", b.ID, "admin", claims.Subject)
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"id":     b.ID,
		"name":   b.Name,
		"member": map[string]string{"id": b.MemberID, "email": in.Member.Email},
	})
}

// listBusinesses is C20: every business, the newest first, a page at a time,
// each with its first member. Admins only, like C8.
func (a *api) listBusinesses(w http.ResponseWriter, r *http.Request) {
	claims, ok := a.bearer(w, r)
	if !ok {
		return
	}
	if !claims.HasRole("admin") {
		httpx.WriteError(w, r, http.StatusForbidden, "insufficient_role", "admin only")
		return
	}
	q := r.URL.Query()
	var items []store.BusinessSummary
	var more bool
	if q.Has("ids") {
		// C20's ids=: the businesses of one page of C21 (F6 slice b, decision 2).
		ids := strings.Split(q.Get("ids"), ",")
		if len(ids) > maxBusinessIDs || !allUUIDs(ids) {
			httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", "ids: 1 to 100 ids")
			return
		}
		found, err := a.users.BusinessesByIDs(r.Context(), ids)
		if err != nil {
			a.internal(w, r, err)
			return
		}
		items = found
	} else {
		var ok bool
		if items, more, ok = a.businessPage(w, r); !ok {
			return
		}
	}
	writeBusinessPage(w, items, more)
}

// maxBusinessIDs bounds C20's ids=, as C21's largest page.
const maxBusinessIDs = 100

func allUUIDs(ids []string) bool {
	for _, id := range ids {
		if !uuidRe.MatchString(id) {
			return false
		}
	}
	return true
}

// businessPage reads C20's paged form.
func (a *api) businessPage(w http.ResponseWriter, r *http.Request) ([]store.BusinessSummary, bool, bool) {
	limit, after, ok := pageParams(w, r, 20)
	if !ok {
		return nil, false, false
	}
	items, more, err := a.users.ListBusinesses(r.Context(), limit, after)
	if err != nil {
		a.internal(w, r, err)
		return nil, false, false
	}
	return items, more, true
}

// auditBusinesses is C24 for auth: the businesses admins created, the newest
// first, a page at a time. Admins only.
func (a *api) auditBusinesses(w http.ResponseWriter, r *http.Request) {
	claims, ok := a.bearer(w, r)
	if !ok {
		return
	}
	if !claims.HasRole("admin") {
		httpx.WriteError(w, r, http.StatusForbidden, "insufficient_role", "admin only")
		return
	}
	limit, after, ok := pageParams(w, r, 50)
	if !ok {
		return
	}
	rows, more, err := a.users.BusinessAudit(r.Context(), limit, after)
	if err != nil {
		a.internal(w, r, err)
		return
	}
	type actor struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	type target struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	type row struct {
		ID     string `json:"id"`
		At     string `json:"at"`
		Actor  actor  `json:"actor"`
		Action string `json:"action"`
		Target target `json:"target"`
	}
	page := struct {
		Items      []row   `json:"items"`
		NextCursor *string `json:"nextCursor"`
	}{Items: make([]row, 0, len(rows))}
	for _, c := range rows {
		page.Items = append(page.Items, row{
			ID: c.ID, At: c.At.UTC().Format(time.RFC3339Nano), Actor: actor(c.Actor),
			Action: "business.created", Target: target{Kind: "business", ID: c.BusinessID, Name: c.BusinessName},
		})
	}
	if more {
		last := rows[len(rows)-1]
		next := businessCursorOf(last.At, last.ID)
		page.NextCursor = &next
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.WriteJSON(w, http.StatusOK, page)
}

// pageParams reads limit (1 to 100) and cursor; on a bad one it has already
// answered 400.
func pageParams(w http.ResponseWriter, r *http.Request, limit int) (int, *store.BusinessCursor, bool) {
	q := r.URL.Query()
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", "limit: 1 to 100")
			return 0, nil, false
		}
		limit = n
	}
	var after *store.BusinessCursor
	if v := q.Get("cursor"); v != "" {
		c, ok := readBusinessCursor(v)
		if !ok {
			httpx.WriteError(w, r, http.StatusBadRequest, "invalid_cursor", "this cursor is not one of ours")
			return 0, nil, false
		}
		after = &c
	}
	return limit, after, true
}

func writeBusinessPage(w http.ResponseWriter, items []store.BusinessSummary, more bool) {
	type member struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	type row struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Member    member `json:"member"`
		CreatedAt string `json:"createdAt"`
	}
	page := struct {
		Items      []row   `json:"items"`
		NextCursor *string `json:"nextCursor"`
	}{Items: make([]row, 0, len(items))}
	for _, b := range items {
		page.Items = append(page.Items, row{
			ID: b.ID, Name: b.Name, Member: member{ID: b.MemberID, Email: b.MemberEmail},
			CreatedAt: b.CreatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	if more {
		last := items[len(items)-1]
		next := businessCursorOf(last.CreatedAt, last.ID)
		page.NextCursor = &next
	}
	httpx.WriteJSON(w, http.StatusOK, page)
}

// The cursor is opaque to clients: base64url of [time, id], as the mock's.
func businessCursorOf(at time.Time, id string) string {
	raw, _ := json.Marshal([2]string{at.UTC().Format(time.RFC3339Nano), id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func readBusinessCursor(s string) (store.BusinessCursor, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return store.BusinessCursor{}, false
	}
	var v [2]string
	if json.Unmarshal(raw, &v) != nil || !uuidRe.MatchString(v[1]) {
		return store.BusinessCursor{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, v[0])
	if err != nil {
		return store.BusinessCursor{}, false
	}
	return store.BusinessCursor{CreatedAt: at, ID: v[1]}, true
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// bearer verifies the request's access token, as a sidecar would; on failure it
// has already answered 401.
func (a *api) bearer(w http.ResponseWriter, r *http.Request) (token.Claims, bool) {
	raw, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found || raw == "" {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		httpx.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing bearer token")
		return token.Claims{}, false
	}
	claims, err := token.Verifier{
		Keys: a.keys.Lookup, Issuer: a.cfg.Issuer, Audience: a.cfg.Audience,
		Leeway: 30 * time.Second, Now: a.cfg.Now,
	}.Verify(raw)
	if err != nil {
		if !errors.Is(err, token.ErrExpired) {
			a.cfg.Logger.WarnContext(r.Context(), "token rejected", "err", err, "path", r.URL.Path)
		}
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		httpx.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "invalid token")
		return token.Claims{}, false
	}
	return claims, true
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
		"grant_types_supported":                 []string{"client_credentials"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		"subject_types_supported":               []string{"public"},
		"claims_supported":                      []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "roles", "business_id", "email"},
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
