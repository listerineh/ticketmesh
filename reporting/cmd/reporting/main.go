// Command reporting counts what the platform sells, from the messages of catalog, orders and
// payments (ADR 0015). It only listens: no service calls it or waits for it.
//
//	reporting              serve (default)
//	reporting rebuild      drop the numbers and count its log again
//	reporting healthcheck
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/listerineh/ticketmesh/reporting/internal/api"
	"github.com/listerineh/ticketmesh/reporting/internal/consumer"
	"github.com/listerineh/ticketmesh/reporting/internal/envconf"
	"github.com/listerineh/ticketmesh/reporting/internal/httpx"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
	"github.com/listerineh/ticketmesh/reporting/internal/telemetry"
)

func main() {
	logger := slog.New(telemetry.WithTraceContext(slog.NewJSONHandler(os.Stdout, nil))).With("service", "reporting")
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(httpx.Healthcheck(envconf.New().String("REPORTING_ADDR", ":8086")))
	}
	command := run
	if len(os.Args) > 1 && os.Args[1] == "rebuild" {
		command = rebuild
	}
	if err := command(logger); err != nil {
		logger.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	env := envconf.New()
	addr := env.String("REPORTING_ADDR", ":8086")
	dbURL := env.Required("REPORTING_DATABASE_URL")
	// NATS JetStream only for now; the Pub/Sub push route for GCP, as
	// inventory has, comes when the service is deployed (docs/plan.md).
	natsURL := env.Required("NATS_URL")
	drain := env.Duration("REPORTING_DRAIN_DELAY", 0)
	shutdown := env.Duration("REPORTING_SHUTDOWN_TIMEOUT", 15*time.Second)
	if err := env.Err(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	flush, err := telemetry.Setup(ctx, "reporting")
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

	nc, err := nats.Connect(natsURL, nats.Name("reporting"), nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	runners := make([]*consumer.Runner, 0, len(consumer.Sources))
	for _, src := range consumer.Sources {
		runners = append(runners, &consumer.Runner{JS: js, Source: src, Processor: consumer.Processor{Store: st}, Logger: logger})
	}
	letters := &consumer.DeadLetters{JS: js, Store: st, Logger: logger}
	consuming := func() bool {
		return nc.IsConnected() && letters.Running() && !slices.ContainsFunc(runners, func(r *consumer.Runner) bool { return !r.Running() })
	}

	lc := &httpx.Lifecycle{}
	handler := otelhttp.NewHandler(api.New(st, api.Config{
		Lifecycle: lc,
		Consuming: consuming,
		Logger:    logger,
		Resend:    letters.Resend,
	}), "reporting",
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" }),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " " + r.Pattern }),
	)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(runners)+2)
	wg.Add(len(runners) + 2)
	for _, runner := range runners {
		go func() {
			defer wg.Done()
			if err := runner.Run(ctx); err != nil {
				errs <- fmt.Errorf("consumer %s: %w", runner.Source.Durable, err)
				stop() // a dead consumer takes the process down; the orchestrator restarts it
			}
		}()
	}
	go func() {
		defer wg.Done()
		if err := letters.Run(ctx); err != nil {
			errs <- fmt.Errorf("dead letters: %w", err)
			stop()
		}
	}()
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

// rebuild counts the log again and exits. It may run beside the service, whose new messages wait
// for it.
func rebuild(logger *slog.Logger) error {
	env := envconf.New()
	dbURL := env.Required("REPORTING_DATABASE_URL")
	if err := env.Err(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer pool.Close()
	if _, err := store.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	start := time.Now()
	counted, err := store.New(pool).Rebuild(ctx)
	if err != nil {
		return fmt.Errorf("rebuild: %w", err)
	}
	logger.Info("rebuilt", "messages", counted, "took", time.Since(start).String())
	return nil
}
