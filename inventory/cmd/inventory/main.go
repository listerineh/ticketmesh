// Command inventory materialises seats from catalog events and serves seat
// availability.
//
//	inventory              serve (default)
//	inventory healthcheck
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	inventoryv1 "github.com/listerineh/ticketmesh/inventory/gen/ticketmesh/inventory/v1"
	"github.com/listerineh/ticketmesh/inventory/internal/api"
	"github.com/listerineh/ticketmesh/inventory/internal/consumer"
	"github.com/listerineh/ticketmesh/inventory/internal/envconf"
	"github.com/listerineh/ticketmesh/inventory/internal/grpcapi"
	"github.com/listerineh/ticketmesh/inventory/internal/httpx"
	"github.com/listerineh/ticketmesh/inventory/internal/live"
	"github.com/listerineh/ticketmesh/inventory/internal/pubsub"
	"github.com/listerineh/ticketmesh/inventory/internal/store"
	"github.com/listerineh/ticketmesh/inventory/internal/telemetry"
)

func main() {
	logger := slog.New(telemetry.WithTraceContext(slog.NewJSONHandler(os.Stdout, nil))).With("service", "inventory")
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(httpx.Healthcheck(envconf.New().String("INVENTORY_ADDR", ":8082")))
	}
	if err := run(logger); err != nil {
		logger.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	env := envconf.New()
	addr := env.String("INVENTORY_ADDR", ":8082")
	dbURL := env.Required("INVENTORY_DATABASE_URL")
	// The message bus: NATS JetStream locally, Pub/Sub push on GCP (ADR 0009).
	bus := env.String("INVENTORY_BUS", "nats")
	var natsURL, pubsubProject, pubsubBase string
	if bus == "nats" {
		natsURL = env.Required("NATS_URL")
	} else {
		pubsubProject = env.Required("PUBSUB_PROJECT")
		pubsubBase = "https://pubsub.googleapis.com"
		if h := env.String("PUBSUB_EMULATOR_HOST", ""); h != "" {
			pubsubBase = "http://" + h
		}
	}
	drain := env.Duration("INVENTORY_DRAIN_DELAY", 0)
	shutdown := env.Duration("INVENTORY_SHUTDOWN_TIMEOUT", 15*time.Second)
	holdTTL := env.Duration("INVENTORY_HOLD_TTL", 10*time.Minute)
	sweepEvery := env.Duration("INVENTORY_SWEEP_INTERVAL", 15*time.Second)
	grpcAddr := env.String("INVENTORY_GRPC_ADDR", ":9090")
	if bus != "nats" && bus != "pubsub" {
		return fmt.Errorf("config: INVENTORY_BUS: must be nats or pubsub, got %q", bus)
	}
	if err := env.Err(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	flush, err := telemetry.Setup(ctx, "inventory")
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

	processor := consumer.Processor{Store: st, Consumer: "inventory"}
	var runner *consumer.Runner
	consuming := func() bool { return true } // Pub/Sub pushes: nothing to be attached to
	var routes func(*http.ServeMux)
	if bus == "nats" {
		nc, err := nats.Connect(natsURL, nats.Name("inventory"), nats.MaxReconnects(-1))
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		defer nc.Close()
		js, err := jetstream.New(nc)
		if err != nil {
			return err
		}
		runner = &consumer.Runner{JS: js, Processor: processor, Logger: logger}
		// Each committed change to seats and zones, to the notifier's
		// public channel per event (C3), on core NATS.
		st.OnChange(live.Forward(nc, logger, time.Now))
		consuming = func() bool { return runner.Running() && nc.IsConnected() }
	} else {
		// Cloud Run scales to zero: no consumer, no sweeper loop. Pub/Sub
		// pushes catalog.event.published; Cloud Scheduler ticks the sweep.
		// Availability changes go to the "inventory" topic, which pushes
		// them to the notifier (C3).
		ps := &live.PubSub{Project: pubsubProject, Base: pubsubBase, Client: &http.Client{}, Timeout: 2 * time.Second}
		if !strings.HasPrefix(pubsubBase, "http://") {
			mt := &live.MetadataToken{URL: live.MetadataTokenURL, Client: &http.Client{Timeout: 2 * time.Second}, Now: time.Now}
			ps.Token = mt.Get
		}
		st.OnChange(live.Forward(ps, logger, time.Now))
		routes = func(mux *http.ServeMux) {
			mux.Handle("POST /internal/pubsub/{subscription}", pubsub.PushHandler("catalog.event.published", processor.Process, logger))
			mux.Handle("POST /internal/tick", pubsub.TickHandler(func(ctx context.Context) (map[string]int, error) {
				n, err := sweepOnce(ctx, st, logger)
				return map[string]int{"expired_holds": n}, err
			}, logger))
		}
	}

	lc := &httpx.Lifecycle{}
	handler := otelhttp.NewHandler(api.New(st, api.Config{
		Lifecycle: lc,
		Consuming: consuming,
		HoldTTL:   holdTTL,
		Logger:    logger,
		Routes:    routes,
	}), "inventory",
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" }),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " " + r.Pattern }),
	)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	grpcLn, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return err
	}
	grpcSrv := grpc.NewServer(grpc.UnaryInterceptor(grpcapi.Interceptor(logger)))
	inventoryv1.RegisterInventoryServiceServer(grpcSrv, &grpcapi.Server{Store: st, HoldTTL: holdTTL})
	// The standard gRPC health service, for probes and clients that use it.
	healthSrv := health.NewServer()
	healthpb.RegisterHealthServer(grpcSrv, healthSrv)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	wg.Add(2)
	go func() {
		defer wg.Done()
		logger.Info("grpc listening", "addr", grpcLn.Addr().String())
		go func() {
			<-ctx.Done()
			healthSrv.Shutdown() // NOT_SERVING first, like readyz
			stopped := make(chan struct{})
			go func() { grpcSrv.GracefulStop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(shutdown):
				grpcSrv.Stop()
			}
		}()
		if err := grpcSrv.Serve(grpcLn); err != nil {
			errs <- fmt.Errorf("grpc: %w", err)
		}
	}()
	if runner != nil {
		wg.Add(2)
		go func() {
			defer wg.Done()
			sweep(ctx, st, sweepEvery, logger)
		}()
		go func() {
			defer wg.Done()
			if err := runner.Run(ctx); err != nil {
				errs <- fmt.Errorf("consumer: %w", err)
				stop() // a dead consumer takes the process down; the orchestrator restarts it
			}
		}()
	}
	logger.Info("started", "bus", bus)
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

// sweep frees the seats of expired holds every interval. Correctness does not
// depend on it (a lapsed hold's seats are reclaimable at once); it keeps the
// holds table and the availability counts tidy.
func sweep(ctx context.Context, st *store.Store, every time.Duration, logger *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := sweepOnce(ctx, st, logger); err != nil && ctx.Err() == nil {
				logger.Warn("hold sweep failed", "err", err)
			}
		}
	}
}

// sweepOnce sweeps in batches of 500 until fewer come back.
func sweepOnce(ctx context.Context, st *store.Store, logger *slog.Logger) (int, error) {
	total := 0
	for {
		n, err := st.SweepExpired(ctx, time.Now(), 500)
		if err != nil {
			return total, err
		}
		total += n
		if n > 0 {
			logger.Info("expired holds swept", "count", n)
		}
		if n < 500 {
			return total, nil
		}
	}
}
