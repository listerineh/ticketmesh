// Package server wires the gateway's handlers and owns its lifecycle:
// health, readiness and graceful shutdown.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/listerineh/ticketmesh/gateway/internal/breaker"
	"github.com/listerineh/ticketmesh/gateway/internal/config"
	"github.com/listerineh/ticketmesh/gateway/internal/middleware"
	"github.com/listerineh/ticketmesh/gateway/internal/proxy"
	"github.com/listerineh/ticketmesh/gateway/internal/ratelimit"
)

// Server is the gateway.
type Server struct {
	cfg      config.Config
	logger   *slog.Logger
	router   *proxy.Router
	draining atomic.Bool
	client   *http.Client
	limits   middleware.Limits
	limited  metric.Int64Counter
}

// New builds a Server from validated configuration.
func New(cfg config.Config, logger *slog.Logger) *Server {
	meter := otel.Meter("gateway")
	limited, _ := meter.Int64Counter("gateway.ratelimit.rejected",
		metric.WithDescription("requests refused with 429, by class"))
	transitions, _ := meter.Int64Counter("gateway.breaker.transitions",
		metric.WithDescription("circuit breaker state changes, by upstream and new state"))
	const maxKeys = 100_000 // bounds memory: about 100 bytes per tracked IP
	return &Server{
		cfg:    cfg,
		logger: logger,
		router: proxy.NewWithOptions(cfg.Routes, proxy.Options{
			UpstreamTimeout: cfg.UpstreamTimeout,
			Logger:          logger,
			ClientIP:        middleware.ClientIP(cfg.TrustedProxies),
			Breaker: breaker.Config{
				Window: cfg.BreakerWindow, MinRequests: cfg.BreakerMinRequests,
				FailureRatio: cfg.BreakerFailureRatio, OpenFor: cfg.BreakerOpenFor,
			},
			OnBreakerChange: func(upstream string, _, to breaker.State) {
				transitions.Add(context.Background(), 1, metric.WithAttributes(
					attribute.String("ticketmesh.upstream", upstream), attribute.String("state", to.String())))
			},
		}),
		client: &http.Client{Timeout: time.Second},
		limits: middleware.Limits{
			Writes:   ratelimit.New(cfg.WriteRate, cfg.WriteBurst, maxKeys, nil),
			Reads:    ratelimit.New(cfg.ReadRate, cfg.ReadBurst, maxKeys, nil),
			Visits:   ratelimit.New(cfg.VisitRate, cfg.VisitBurst, maxKeys, nil),
			Webhooks: ratelimit.New(cfg.WebhookRate, cfg.WebhookBurst, maxKeys, nil),
		},
		limited: limited,
	}
}

// Handler returns the full handler chain.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.Handle("/", s.router)

	local := func(path string) string {
		if isProbe(path) {
			return ""
		}
		return s.router.Match(path)
	}
	inner := middleware.Chain(mux,
		middleware.RequestID(),
		middleware.TraceID(),
		middleware.AccessLog(s.logger, local),
		// Cheapest refusal first: an over-budget client costs no upstream work.
		middleware.RateLimit(s.limits, middleware.ClientIP(s.cfg.TrustedProxies), func(class string) {
			s.limited.Add(context.Background(), 1, metric.WithAttributes(attribute.String("class", class)))
		}),
		middleware.Deadline(s.cfg.RequestTimeout, nil),
		middleware.BodyLimit(s.cfg.MaxBodyBytes),
	)
	// The server span wraps everything below it, so the access log and the
	// proxy see it in the request context.
	traced := otelhttp.NewHandler(inner, "gateway",
		// Public endpoint: a client's traceparent becomes a link, never the
		// parent. Outsiders cannot choose our trace IDs or force sampling.
		otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }),
		otelhttp.WithFilter(func(r *http.Request) bool { return !isProbe(r.URL.Path) }),
		otelhttp.WithMetricAttributesFn(upgradeAttributes),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if p := s.router.Prefix(r.URL.Path); p != "" {
				return r.Method + " " + p
			}
			return r.Method + " unmatched"
		}),
	)
	return middleware.Recover(s.logger)(traced)
}

func isProbe(path string) bool { return path == "/healthz" || path == "/readyz" }

// upgradeAttributes labels a WebSocket session's duration metric http.upgrade=websocket: its
// "duration" is how long the socket stayed open, not how long a request took, so latency
// panels leave it out ({http_upgrade=""}).
func upgradeAttributes(r *http.Request) []attribute.KeyValue {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return []attribute.KeyValue{attribute.String("http.upgrade", "websocket")}
	}
	return nil
}

type check struct {
	Upstream string `json:"upstream"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
}

// readyz is ready only when not draining and every upstream reports ready.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	}
	checks := make([]check, len(s.cfg.Routes))
	var wg sync.WaitGroup
	for i, rt := range s.cfg.Routes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			checks[i] = s.probe(r.Context(), rt)
		}()
	}
	wg.Wait()
	status := http.StatusOK
	for _, c := range checks {
		if !c.OK {
			status = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, status, map[string]any{"status": http.StatusText(status), "checks": checks})
}

func (s *Server) probe(ctx context.Context, rt config.Route) check {
	c := check{Upstream: rt.Upstream.Host}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.Upstream.JoinPath("readyz").String(), nil)
	if err != nil {
		c.Error = err.Error()
		return c
	}
	resp, err := s.client.Do(req)
	if err != nil {
		c.Error = err.Error()
		return c
	}
	_ = resp.Body.Close()
	c.OK = resp.StatusCode == http.StatusOK
	if !c.OK {
		c.Error = fmt.Sprintf("status %d", resp.StatusCode)
	}
	return c
}

// Serve runs until ctx is cancelled, then drains: readiness fails first,
// the server keeps serving for DrainDelay, then Shutdown waits for in-flight
// requests up to ShutdownTimeout.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
	}
	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("listening", "addr", ln.Addr().String(), "routes", len(s.cfg.Routes))
		errCh <- srv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	s.draining.Store(true)
	s.logger.Info("draining", "delay", s.cfg.DrainDelay.String())
	time.Sleep(s.cfg.DrainDelay)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	s.logger.Info("stopped")
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
