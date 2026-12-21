// Package sidecar is the auth sidecar that runs next to every service.
//
// It is the only way into the service it guards (the service binds to
// loopback). For each request it:
//  1. removes any identity headers the caller sent;
//  2. finds the route's rule (no rule = deny);
//  3. verifies the bearer token and the required role;
//  4. forwards with X-User-Id and X-User-Roles set from the verified claims.
package sidecar

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/listerineh/ticketmesh/identity/internal/httpx"
	"github.com/listerineh/ticketmesh/identity/internal/token"
)

// IdentityHeaders are trusted by services only because the sidecar sets them.
var IdentityHeaders = []string{"X-User-Id", "X-User-Roles", "X-User-Scopes", "X-Business-Id", "X-User-Email"}

// Verifier is what the sidecar needs from token.Verifier.
type Verifier interface {
	Verify(raw string) (token.Claims, error)
}

// Config of the sidecar.
type Config struct {
	Upstream  *url.URL
	Policy    Policy
	Verifier  Verifier
	Ready     func() bool // JWKS loaded
	Lifecycle *httpx.Lifecycle
	Timeout   time.Duration
	Logger    *slog.Logger
	// GRPC makes this a gRPC sidecar: it talks h2c (HTTP/2 without TLS) to
	// the upstream and answers rejections with gRPC status codes, because a
	// gRPC client cannot read an HTTP 401.
	GRPC bool
	// Google verifies routes whose rule is "google"; nil disables them.
	Google Verifier
}

// H2COnly is the protocol set for gRPC listeners and transports: HTTP/2 with
// prior knowledge over plain TCP, which is what gRPC without TLS speaks.
func H2COnly() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return p
}

// New returns the sidecar handler.
func New(cfg Config) http.Handler {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: time.Second}).DialContext,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
	}
	if cfg.GRPC {
		transport.Protocols = H2COnly()
	}
	rp := &httputil.ReverseProxy{
		// Keep the gateway's X-Forwarded-* as they are: the sidecar is an
		// internal hop and must not overwrite the client's address.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(cfg.Upstream)
			// Rewrite strips X-Forwarded-* by default; restore the gateway's.
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v := pr.In.Header.Values(h); len(v) > 0 {
					pr.Out.Header[h] = v
				}
			}
		},
		Transport: otelhttp.NewTransport(transport),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			cfg.Logger.WarnContext(r.Context(), "upstream error", "err", err)
			deny(w, r, http.StatusBadGateway, grpcUnavailable, "upstream_unavailable", "service unavailable")
		},
	}
	if cfg.GRPC {
		// gRPC frames must not sit in a buffer: flush every write.
		rp.FlushInterval = -1
	}
	s := &sidecar{cfg: cfg, proxy: rp, client: &http.Client{Timeout: time.Second}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("/", s.serve)

	return otelhttp.NewHandler(mux, "sidecar",
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" }),
		otelhttp.WithMetricAttributesFn(upgradeAttributes),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if rule, ok := cfg.Policy.Match(r.Method, r.URL.Path); ok {
				return "authz " + r.Method + " " + rule.Prefix
			}
			return "authz " + r.Method + " unmatched"
		}),
	)
}

// upgradeAttributes labels a WebSocket session's duration metric http.upgrade=websocket: its
// "duration" is how long the socket stayed open, so latency panels leave it out.
func upgradeAttributes(r *http.Request) []attribute.KeyValue {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return []attribute.KeyValue{attribute.String("http.upgrade", "websocket")}
	}
	return nil
}

type sidecar struct {
	cfg    Config
	proxy  *httputil.ReverseProxy
	client *http.Client
}

func (s *sidecar) serve(w http.ResponseWriter, r *http.Request) {
	for _, h := range IdentityHeaders {
		r.Header.Del(h)
	}
	// The gateway's deadline: refuse work nobody waits for any more, and
	// make the upstream call give up at the same instant as the client.
	if d, ok := requestDeadline(r); ok {
		if !time.Now().Before(d) {
			deny(w, r, http.StatusGatewayTimeout, grpcDeadlineExceeded, "deadline_exceeded", "the request deadline has already passed")
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), d)
		defer cancel()
		r = r.WithContext(ctx)
	}
	span := trace.SpanFromContext(r.Context())

	rule, ok := s.cfg.Policy.Match(r.Method, r.URL.Path)
	if !ok {
		span.SetAttributes(attribute.String("ticketmesh.authz.decision", "deny_no_rule"))
		deny(w, r, http.StatusForbidden, grpcPermissionDenied, "forbidden", "no access rule for this route")
		return
	}
	span.SetAttributes(attribute.String("http.route", rule.Prefix))
	if rule.Access.Public {
		span.SetAttributes(attribute.String("ticketmesh.authz.decision", "public"))
		s.forward(w, r)
		return
	}
	if rule.Access.Google {
		span.SetAttributes(attribute.String("ticketmesh.authz.decision", "google"))
		s.google(w, r)
		return
	}

	raw, found := bearer(r)
	if !found {
		s.unauthorized(w, r, "missing bearer token", nil)
		return
	}
	claims, err := s.cfg.Verifier.Verify(raw)
	if err != nil {
		s.unauthorized(w, r, "invalid token", err)
		return
	}
	if rule.Access.Role != "" && !claims.HasRole(rule.Access.Role) {
		span.SetAttributes(attribute.String("ticketmesh.authz.decision", "deny_role"))
		deny(w, r, http.StatusForbidden, grpcPermissionDenied, "insufficient_role", "requires role "+rule.Access.Role)
		return
	}

	span.SetAttributes(attribute.String("ticketmesh.authz.decision", "allow"), attribute.String("enduser.id", claims.Subject))
	r.Header.Set("X-User-Id", claims.Subject)
	r.Header.Set("X-User-Roles", strings.Join(claims.Roles, ","))
	// A business member's business (ADR 0010): services check ownership by it.
	if claims.BusinessID != "" {
		r.Header.Set("X-Business-Id", claims.BusinessID)
	}
	// Who acted, for the audit log (C24): catalog records it with an unpublish.
	if claims.Email != "" {
		r.Header.Set("X-User-Email", claims.Email)
	}
	// The token has done its job; the service never needs to parse it.
	r.Header.Del("Authorization")
	s.forward(w, r)
}

func (s *sidecar) unauthorized(w http.ResponseWriter, r *http.Request, msg string, err error) {
	trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("ticketmesh.authz.decision", "deny_token"))
	if err != nil && !errors.Is(err, token.ErrExpired) {
		// Expiry is routine; anything else may be an attack worth seeing.
		s.cfg.Logger.WarnContext(r.Context(), "token rejected", "err", err, "path", r.URL.Path)
	}
	w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	deny(w, r, http.StatusUnauthorized, grpcUnauthenticated, "unauthorized", msg)
}

// DeadlineHeader is set by the gateway: the request's absolute deadline in
// Unix milliseconds. Only the gateway reaches a sidecar, and it always
// overwrites a client's value.
const DeadlineHeader = "X-Request-Deadline"

// requestDeadline parses DeadlineHeader; a missing or malformed value means
// no deadline (internal callers such as service-to-service gRPC use their own).
func requestDeadline(r *http.Request) (time.Time, bool) {
	v := r.Header.Get(DeadlineHeader)
	if v == "" {
		return time.Time{}, false
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ms <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(ms), true
}

// gRPC status codes the sidecar can produce (google.golang.org/grpc/codes).
const (
	grpcDeadlineExceeded = 4
	grpcPermissionDenied = 7
	grpcUnavailable      = 14
	grpcUnauthenticated  = 16
)

func isGRPC(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// deny answers a rejected request in the caller's protocol. For gRPC that
// is a "trailers-only" response: HTTP 200 whose headers carry grpc-status
// and grpc-message, which is how the gRPC spec reports an error that happens
// before any response message.
func deny(w http.ResponseWriter, r *http.Request, httpStatus, grpcCode int, code, msg string) {
	if !isGRPC(r) {
		httpx.WriteError(w, r, httpStatus, code, msg)
		return
	}
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Grpc-Status", strconv.Itoa(grpcCode))
	w.Header().Set("Grpc-Message", url.PathEscape(msg))
	w.WriteHeader(http.StatusOK)
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, raw, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(raw) == "" {
		return "", false
	}
	return strings.TrimSpace(raw), true
}

// readyz is ready when not draining, the JWKS is loaded and the guarded
// service is ready.
func (s *sidecar) readyz(w http.ResponseWriter, r *http.Request) {
	switch {
	case s.cfg.Lifecycle != nil && s.cfg.Lifecycle.Draining():
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	case !s.cfg.Ready():
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "jwks not loaded"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.Upstream.JoinPath("readyz").String(), nil)
	resp, err := s.client.Do(req)
	if err != nil {
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "upstream"})
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "upstream not ready"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
