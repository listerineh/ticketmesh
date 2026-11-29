// Command sidecar guards one service: it verifies tokens and enforces the
// route policy, then forwards to the service on loopback.
//
//	sidecar              serve (default)
//	sidecar healthcheck
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/envconf"
	"github.com/listerineh/ticketmesh/identity/internal/httpx"
	"github.com/listerineh/ticketmesh/identity/internal/sidecar"
	"github.com/listerineh/ticketmesh/identity/internal/telemetry"
	"github.com/listerineh/ticketmesh/identity/internal/token"
)

func main() {
	logger := slog.New(telemetry.WithTraceContext(slog.NewJSONHandler(os.Stdout, nil))).With("service", "sidecar")
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(httpx.Healthcheck(envconf.New().String("SIDECAR_ADDR", ":4000")))
	}
	if err := run(logger); err != nil {
		logger.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	env := envconf.New()
	addr := env.String("SIDECAR_ADDR", ":4000")
	upstream := env.URL("SIDECAR_UPSTREAM")
	jwksURL := env.URL("SIDECAR_JWKS_URL")
	issuer := env.Required("SIDECAR_ISSUER")
	audience := env.String("SIDECAR_AUDIENCE", "ticketmesh")
	rawPolicy := env.Required("SIDECAR_POLICY")
	refresh := env.Duration("SIDECAR_JWKS_REFRESH", 5*time.Minute)
	timeout := env.Duration("SIDECAR_UPSTREAM_TIMEOUT", 5*time.Second)
	drain := env.Duration("SIDECAR_DRAIN_DELAY", 0)
	shutdown := env.Duration("SIDECAR_SHUTDOWN_TIMEOUT", 15*time.Second)
	// Optional second listener for gRPC (h2c), guarding a gRPC upstream with
	// the same policy and token checks.
	grpcAddr := env.String("SIDECAR_GRPC_ADDR", "")
	var grpcUpstream *url.URL
	if grpcAddr != "" {
		grpcUpstream = env.URL("SIDECAR_GRPC_UPSTREAM")
	}
	if err := env.Err(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	policy, err := sidecar.ParsePolicy(rawPolicy)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	flush, err := telemetry.Setup(ctx, "sidecar")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = flush(fctx)
	}()

	jwks := &sidecar.JWKSCache{
		URL: jwksURL.String(), Client: &http.Client{Timeout: 3 * time.Second},
		Interval: refresh, MinInterval: 30 * time.Second, Logger: logger,
	}
	// Auth may start after us: keep trying until the first fetch works.
	// Until then /readyz fails and the gateway sends no traffic here.
	go func() {
		for ctx.Err() == nil && !jwks.Ready() {
			if err := jwks.Refresh(ctx); err != nil {
				logger.Warn("waiting for jwks", "err", err)
				time.Sleep(2 * time.Second)
			}
		}
		logger.Info("jwks loaded")
		jwks.Run(ctx)
	}()

	lc := &httpx.Lifecycle{}
	verifier := token.Verifier{Keys: jwks.Lookup, Issuer: issuer, Audience: audience, Leeway: 30 * time.Second}
	base := sidecar.Config{Policy: policy, Verifier: verifier, Ready: jwks.Ready, Lifecycle: lc, Timeout: timeout, Logger: logger}
	opts := httpx.ServeOptions{DrainDelay: drain, ShutdownTimeout: shutdown, Logger: logger}

	httpCfg := base
	httpCfg.Upstream = upstream
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if grpcAddr == "" {
		return lc.Serve(ctx, ln, sidecar.New(httpCfg), opts)
	}

	grpcCfg := base
	grpcCfg.Upstream, grpcCfg.GRPC = grpcUpstream, true
	gln, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return err
	}
	grpcOpts := opts
	grpcOpts.Protocols = sidecar.H2COnly()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, srv := range []struct {
		ln   net.Listener
		h    http.Handler
		opts httpx.ServeOptions
	}{{ln, sidecar.New(httpCfg), opts}, {gln, sidecar.New(grpcCfg), grpcOpts}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := lc.Serve(ctx, srv.ln, srv.h, srv.opts); err != nil {
				errs <- err
				stop()
			}
		}()
	}
	wg.Wait()
	close(errs)
	return <-errs
}
