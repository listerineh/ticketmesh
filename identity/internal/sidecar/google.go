package sidecar

import (
	"errors"
	"net/http"

	"github.com/listerineh/ticketmesh/identity/internal/token"
)

// GoogleJWKSURL publishes the keys Google signs OIDC ID tokens with.
const GoogleJWKSURL = "https://www.googleapis.com/oauth2/v3/certs"

// googleIssuers are the two spellings Google uses for "iss".
var googleIssuers = []string{"https://accounts.google.com", "accounts.google.com"}

// ErrNotInvoker: a valid Google token, but from an identity that may not
// call this route.
var ErrNotInvoker = errors.New("google token: caller is not an allowed invoker")

// GoogleAuth verifies the OIDC ID tokens Google attaches when one of its
// services calls ours: a Pub/Sub push subscription delivering a message, or
// Cloud Scheduler firing a job. Both sign as a service account we choose,
// for an audience we choose, so a route can say "only Pub/Sub's account, for
// this service" (policy rule "google").
//
// Verification is the same as for our own tokens (RS256 only, kid, then
// signature, then claims); Google's issuer and keys replace ours, and the
// caller must be a verified email in Invokers.
type GoogleAuth struct {
	Verifier token.Verifier // Keys, Audience, Leeway; Issuer is set per attempt
	Invokers map[string]bool
}

// Verify implements Verifier.
func (g *GoogleAuth) Verify(raw string) (token.Claims, error) {
	var err error
	for _, iss := range googleIssuers {
		v := g.Verifier
		v.Issuer = iss
		var c token.Claims
		if c, err = v.Verify(raw); err == nil {
			if !c.EmailVerified || !g.Invokers[c.Email] {
				return token.Claims{}, ErrNotInvoker
			}
			return c, nil
		}
		if !errors.Is(err, token.ErrIssuer) {
			return token.Claims{}, err
		}
	}
	return token.Claims{}, err
}

// google handles a route whose rule is "google".
func (s *sidecar) google(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Google == nil {
		s.cfg.Logger.ErrorContext(r.Context(), "route requires Google auth but SIDECAR_GOOGLE_AUDIENCE is not set", "path", r.URL.Path)
		deny(w, r, http.StatusForbidden, grpcPermissionDenied, "forbidden", "route not available")
		return
	}
	raw, found := bearer(r)
	if !found {
		s.unauthorized(w, r, "missing bearer token", nil)
		return
	}
	claims, err := s.cfg.Google.Verify(raw)
	if errors.Is(err, ErrNotInvoker) {
		s.cfg.Logger.WarnContext(r.Context(), "google caller not allowed", "path", r.URL.Path)
		deny(w, r, http.StatusForbidden, grpcPermissionDenied, "not_an_invoker", "this identity may not call this route")
		return
	}
	if err != nil {
		s.unauthorized(w, r, "invalid token", err)
		return
	}
	r.Header.Set("X-User-Id", "google:"+claims.Email)
	r.Header.Set("X-User-Roles", "google")
	r.Header.Del("Authorization")
	s.proxy.ServeHTTP(w, r)
}

// ByProtocol serves HTTP and gRPC on one listener (Cloud Run gives a service
// a single ingress port): gRPC requests go to grpcHandler, the rest to
// httpHandler. The listener must speak HTTP/1.1 and h2c.
func ByProtocol(httpHandler, grpcHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isGRPC(r) {
			grpcHandler.ServeHTTP(w, r)
			return
		}
		httpHandler.ServeHTTP(w, r)
	})
}

// HTTPAndH2C is the protocol set for a listener that serves both.
func HTTPAndH2C() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return p
}
