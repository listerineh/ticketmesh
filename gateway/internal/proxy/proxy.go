// Package proxy routes requests by path prefix to upstream services.
package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"sort"
	"strings"
	"time"

	"github.com/listerineh/ticketmesh/gateway/internal/apierr"
	"github.com/listerineh/ticketmesh/gateway/internal/config"
)

// identityHeaders are set only by the auth sidecar after it validates a token.
// A client must never be able to send them through the gateway.
var identityHeaders = []string{"X-User-Id", "X-User-Roles", "X-User-Scopes"}

type route struct {
	prefix string
	name   string
	proxy  *httputil.ReverseProxy
}

// Router is an http.Handler that forwards to the upstream with the longest
// matching prefix.
type Router struct {
	routes []route
}

// New builds a Router. Each upstream gets its own transport so one slow
// service cannot exhaust connections meant for another.
func New(routes []config.Route, upstreamTimeout time.Duration, logger *slog.Logger) *Router {
	r := &Router{}
	for _, cr := range routes {
		target := cr.Upstream
		name := target.Host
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
				for _, h := range identityHeaders {
					pr.Out.Header.Del(h)
				}
			},
			Transport: transport,
			ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
				status, code := http.StatusBadGateway, "upstream_unavailable"
				if isTimeout(err) {
					status, code = http.StatusGatewayTimeout, "upstream_timeout"
				}
				if errors.Is(err, context.Canceled) && req.Context().Err() != nil {
					// The client went away; nobody is left to read a response.
					status, code = 499, "client_closed_request"
				}
				logger.Warn("upstream error", "upstream", name, "path", req.URL.Path, "err", err, "request_id", req.Header.Get("X-Request-Id"))
				apierr.Write(w, req, status, code, "upstream "+name+" failed")
			},
		}
		r.routes = append(r.routes, route{prefix: cr.Prefix, name: name, proxy: rp})
	}
	sort.SliceStable(r.routes, func(i, j int) bool { return len(r.routes[i].prefix) > len(r.routes[j].prefix) })
	return r
}

// Match returns the upstream name for a path, or "" when no route matches.
func (r *Router) Match(path string) string {
	if rt := r.match(path); rt != nil {
		return rt.name
	}
	return ""
}

func (r *Router) match(path string) *route {
	for i := range r.routes {
		p := r.routes[i].prefix
		if p == "/" || path == p || strings.HasPrefix(path, p+"/") {
			return &r.routes[i]
		}
	}
	return nil
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	rt := r.match(req.URL.Path)
	if rt == nil {
		apierr.Write(w, req, http.StatusNotFound, "route_not_found", "no route for "+req.URL.Path)
		return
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
