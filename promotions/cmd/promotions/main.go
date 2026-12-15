// Command promotions serves a business's referral codes (C16) and learns
// which business owns each published event from catalog.event.published
// (ADR 0013).
//
//	promotions              serve (default)
//	promotions healthcheck
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/listerineh/ticketmesh/promotions/internal/api"
	"github.com/listerineh/ticketmesh/promotions/internal/consumer"
	"github.com/listerineh/ticketmesh/promotions/internal/envconf"
	"github.com/listerineh/ticketmesh/promotions/internal/httpx"
	"github.com/listerineh/ticketmesh/promotions/internal/store"
	"github.com/listerineh/ticketmesh/promotions/internal/telemetry"
)

func main() {
	logger := slog.New(telemetry.WithTraceContext(slog.NewJSONHandler(os.Stdout, nil))).With("service", "promotions")
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(httpx.Healthcheck(envconf.New().String("PROMOTIONS_ADDR", ":8085")))
	}
	if err := run(logger); err != nil {
		logger.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	env := envconf.New()
	addr := env.String("PROMOTIONS_ADDR", ":8085")
	dbURL := env.Required("PROMOTIONS_DATABASE_URL")
	// NATS JetStream only for now; the Pub/Sub push route for GCP, as
	// inventory has, comes when the service is deployed (docs/plan.md).
	natsURL := env.Required("NATS_URL")
	drain := env.Duration("PROMOTIONS_DRAIN_DELAY", 0)
	shutdown := env.Duration("PROMOTIONS_SHUTDOWN_TIMEOUT", 15*time.Second)
	if err := env.Err(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	flush, err := telemetry.Setup(ctx, "promotions")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = flush(fctx)
	}()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer pool.Close()
	applied, err := store.Migrate(ctx, pool)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	logger.Info("migrations", "applied", applied)
	st := store.New(pool)

	nc, err := nats.Connect(natsURL, nats.Name("promotions"), nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	catalog := &consumer.Runner{JS: js, Source: consumer.CatalogSource, Processor: consumer.Processor{Store: st}, Logger: logger}
	orders := &consumer.Runner{JS: js, Source: consumer.OrdersSource, Processor: consumer.OrderProcessor{Store: st}, Logger: logger}

	lc := &httpx.Lifecycle{}
	handler := otelhttp.NewHandler(api.New(st, api.Config{
		Lifecycle: lc,
		Consuming: func() bool { return catalog.Running() && orders.Running() && nc.IsConnected() },
		Logger:    logger,
	}), "promotions",
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" }),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " " + r.Pattern }),
	)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	wg.Add(3)
	for _, runner := range []*consumer.Runner{catalog, orders} {
		go func() {
			defer wg.Done()
			if err := runner.Run(ctx); err != nil {
				errs <- fmt.Errorf("consumer %s: %w", runner.Source.Durable, err)
				stop() // a dead consumer takes the process down; the orchestrator restarts it
			}
		}()
	}
	logger.Info("started")
	go func() {
		defer wg.Done()
		if err := lc.Serve(ctx, ln, handler, httpx.ServeOptions{DrainDelay: drain, ShutdownTimeout: shutdown, Logger: logger}); err != nil {
			errs <- err
		}
	}()
	wg.Wait()
	close(errs)
	return <-errs // nil when the channel is empty
}
