// Package proxy routes requests by path prefix to upstream services.
package proxy

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/listerineh/ticketmesh/gateway/internal/apierr"
	"github.com/listerineh/ticketmesh/gateway/internal/breaker"
	"github.com/listerineh/ticketmesh/gateway/internal/config"
)

// untrustedHeaders never pass from a client to an upstream:
//   - identity headers are set only by the auth sidecar after it validates a token;
//   - trace context is the gateway's to start (it is a public endpoint); the
//     instrumented transport injects the gateway's own traceparent instead;
//   - X-Client-Ip is the gateway's answer to "who is this client", set below.
var untrustedHeaders = []string{"X-User-Id", "X-User-Roles", "X-User-Scopes", "Traceparent", "Tracestate", "Baggage", "X-Client-Ip"}

type route struct {
	prefix string
	segs   []string // prefix split on "/"; a "*" segment matches any one segment
	wild   int      // how many "*" segments
	name   string
	proxy  *httputil.ReverseProxy
}

// Router is an http.Handler that forwards to the upstream with the most
// specific matching prefix: the one with the most segments, and among those
// the one with the fewest "*" wildcards. A "*" matches exactly one non-empty
// segment, so /v1/business/events/*/referrals (promotions, C16) takes those
// paths from /v1/business (catalog) and nothing else.
type Router struct {
	routes []route
}

// Options for NewWithOptions.
type Options struct {
	UpstreamTimeout time.Duration
	// Breaker applies to each upstream separately; zero MinRequests disables it.
	Breaker breaker.Config
	// OnBreakerChange is called on every state change of an upstream's breaker.
	OnBreakerChange func(upstream string, from, to breaker.State)
	Logger          *slog.Logger
	// ClientIP, when set, names the client in X-Client-Ip for upstreams that
	// limit per client (the notifier's public sockets): the same address the
	// rate limit uses, which behind a load balancer is not the TCP peer.
	ClientIP func(*http.Request) string
}

// New builds a Router without circuit breakers.
func New(routes []config.Route, upstreamTimeout time.Duration, logger *slog.Logger) *Router {
	return NewWithOptions(routes, Options{UpstreamTimeout: upstreamTimeout, Logger: logger})
}

// NewWithOptions builds a Router. Each upstream gets its own transport (one
// slow service cannot exhaust connections meant for another) and its own
// circuit breaker (one failing service does not trip the others).
func NewWithOptions(routes []config.Route, opts Options) *Router {
	logger, upstreamTimeout := opts.Logger, opts.UpstreamTimeout
	r := &Router{}
	for _, cr := range routes {
		target := cr.Upstream
		name := target.Host
		cb := breaker.New(opts.Breaker, nil, func(from, to breaker.State) {
			logger.Warn("circuit breaker", "upstream", name, "from", from.String(), "to", to.String())
			if opts.OnBreakerChange != nil {
				opts.OnBreakerChange(name, from, to)
			}
		})
		transport := &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: upstreamTimeout,
		}
		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.SetXForwarded()
				for _, h := range untrustedHeaders {
					pr.Out.Header.Del(h)
				}
				if opts.ClientIP != nil {
					pr.Out.Header.Set("X-Client-Ip", opts.ClientIP(pr.In))
				}
			},
			// The breaker sits outside the instrumented transport: when the
			// circuit is open no call is made, so no client span either.
			Transport: &breakerTransport{cb: cb, next: otelhttp.NewTransport(transport)},
			ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
				if errors.Is(err, breaker.ErrOpen) {
					w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(cb.RetryAfter().Seconds())))))
					apierr.Write(w, req, http.StatusServiceUnavailable, "upstream_circuit_open", "upstream "+name+" is failing; try again shortly")
					return
				}
				status, code := http.StatusBadGateway, "upstream_unavailable"
				if isTimeout(err) {
					status, code = http.StatusGatewayTimeout, "upstream_timeout"
				}
				if errors.Is(err, context.Canceled) && req.Context().Err() != nil {
					// The client went away; nobody is left to read a response.
					status, code = 499, "client_closed_request"
				}
				logger.WarnContext(req.Context(), "upstream error", "upstream", name, "path", req.URL.Path, "err", err, "request_id", req.Header.Get("X-Request-Id"))
				apierr.Write(w, req, status, code, "upstream "+name+" failed")
			},
		}
		segs := strings.Split(cr.Prefix, "/")
		if cr.Prefix == "/" {
			segs = []string{""}
		}
		r.routes = append(r.routes, route{prefix: cr.Prefix, segs: segs, wild: wildcards(segs), name: name, proxy: rp})
	}
	sort.SliceStable(r.routes, func(i, j int) bool {
		a, b := r.routes[i], r.routes[j]
		if len(a.segs) != len(b.segs) {
			return len(a.segs) > len(b.segs)
		}
		return a.wild < b.wild
	})
	return r
}

// Match returns the upstream name for a path, or "" when no route matches.
func (r *Router) Match(path string) string {
	if rt := r.match(path); rt != nil {
		return rt.name
	}
	return ""
}

// Prefix returns the matching route prefix, or "" when no route matches. It
// is the low-cardinality name used for spans and metrics: never the full path.
func (r *Router) Prefix(path string) string {
	if rt := r.match(path); rt != nil {
		return rt.prefix
	}
	return ""
}

func (r *Router) match(path string) *route {
	parts := strings.Split(path, "/")
	for i := range r.routes {
		if r.routes[i].prefix == "/" || matches(r.routes[i].segs, parts) {
			return &r.routes[i]
		}
	}
	return nil
}

// matches reports whether the path's segments start with the prefix's, on
// segment boundaries ("/v1/events" does not match "/v1/eventsx").
func matches(prefix, path []string) bool {
	if len(path) < len(prefix) {
		return false
	}
	for i, seg := range prefix {
		if seg == "*" {
			if path[i] == "" {
				return false
			}
			continue
		}
		if path[i] != seg {
			return false
		}
	}
	return true
}

func wildcards(segs []string) int {
	n := 0
	for _, s := range segs {
		if s == "*" {
			n++
		}
	}
	return n
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	rt := r.match(req.URL.Path)
	if rt == nil {
		apierr.Write(w, req, http.StatusNotFound, "route_not_found", "no route for "+req.URL.Path)
		return
	}
	route := attribute.String("http.route", rt.prefix)
	upstream := attribute.String("ticketmesh.upstream", rt.name)
	trace.SpanFromContext(req.Context()).SetAttributes(route, upstream)
	if l, ok := otelhttp.LabelerFromContext(req.Context()); ok {
		l.Add(route, upstream) // becomes labels on http.server.request.duration
	}
	rt.proxy.ServeHTTP(w, req)
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// breakerTransport asks the upstream's breaker before each call and reports
// what happened. 5xx, timeouts and connection errors count against the
// upstream; a client that hung up says nothing about it.
type breakerTransport struct {
	cb   *breaker.Breaker
	next http.RoundTripper
}

func (t *breakerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	done, err := t.cb.Allow()
	if err != nil {
		return nil, err
	}
	resp, err := t.next.RoundTrip(req)
	switch {
	case err != nil && errors.Is(req.Context().Err(), context.Canceled):
		done(breaker.Ignored)
	case err != nil, resp.StatusCode >= http.StatusInternalServerError:
		done(breaker.Failure)
	default:
		done(breaker.Success)
	}
	return resp, err
}
