// Command auth issues ticketmesh access tokens.
//
//	auth                       serve (default)
//	auth keygen -dir D [-if-empty]
//	auth healthcheck
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/listerineh/ticketmesh/identity/internal/authapi"
	"github.com/listerineh/ticketmesh/identity/internal/envconf"
	"github.com/listerineh/ticketmesh/identity/internal/httpx"
	"github.com/listerineh/ticketmesh/identity/internal/password"
	"github.com/listerineh/ticketmesh/identity/internal/store"
	"github.com/listerineh/ticketmesh/identity/internal/telemetry"
	"github.com/listerineh/ticketmesh/identity/internal/token"
)

func main() {
	logger := slog.New(telemetry.WithTraceContext(slog.NewJSONHandler(os.Stdout, nil))).With("service", "auth")
	var err error
	switch {
	case len(os.Args) > 1 && os.Args[1] == "healthcheck":
		os.Exit(httpx.Healthcheck(envconf.New().String("AUTH_ADDR", ":8081")))
	case len(os.Args) > 1 && os.Args[1] == "keygen":
		err = keygen(os.Args[2:], logger)
	default:
		err = serve(logger)
	}
	if err != nil {
		logger.Error("exit", "err", err)
		os.Exit(1)
	}
}

// keygen creates a signing key. With -if-empty it does nothing when the
// directory already has one, so it can run on every `docker compose up`.
func keygen(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	dir := fs.String("dir", "", "directory for key files")
	ifEmpty := fs.Bool("if-empty", false, "only create a key when the directory has none")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("keygen: -dir is required")
	}
	if *ifEmpty {
		if existing, _ := filepath.Glob(filepath.Join(*dir, "*.pem")); len(existing) > 0 {
			logger.Info("keygen: key already present", "count", len(existing))
			return nil
		}
	}
	kid, err := token.GenerateKeyFile(*dir, time.Now())
	if err != nil {
		return fmt.Errorf("keygen: %w", err)
	}
	logger.Info("keygen: created signing key", "kid", kid)
	return nil
}

func serve(logger *slog.Logger) error {
	env := envconf.New()
	addr := env.String("AUTH_ADDR", ":8081")
	dbURL := env.Required("AUTH_DATABASE_URL")
	keysDir := env.Required("AUTH_KEYS_DIR")
	issuer := env.URL("AUTH_ISSUER")
	audience := env.String("AUTH_AUDIENCE", "ticketmesh")
	ttl := env.Duration("AUTH_TOKEN_TTL", 15*time.Minute)
	reload := env.Duration("AUTH_KEYS_RELOAD", time.Minute)
	drain := env.Duration("AUTH_DRAIN_DELAY", 0)
	shutdown := env.Duration("AUTH_SHUTDOWN_TIMEOUT", 15*time.Second)
	seed := env.String("AUTH_DEV_SEED_ORGANIZER", "")
	seedAdmin := env.String("AUTH_DEV_SEED_ADMIN", "")
	seedBusiness := env.String("AUTH_DEV_SEED_BUSINESS_NAME", "Sample productions (sample data)")
	seedClients := env.String("AUTH_DEV_SEED_CLIENTS", "")
	serviceTTL := env.Duration("AUTH_SERVICE_TOKEN_TTL", 5*time.Minute)
	refreshTTL := env.Duration("AUTH_REFRESH_TTL", 30*24*time.Hour)
	refreshGrace := env.Duration("AUTH_REFRESH_GRACE", 5*time.Second)
	if err := env.Err(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	flush, err := telemetry.Setup(ctx, "auth")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = flush(fctx)
	}()

	keys, err := token.LoadKeySet(keysDir)
	if err != nil {
		return err
	}
	logger.Info("signing key loaded", "kid", keys.Signer().Kid, "published", len(keys.JWKS().Keys))
	go reloadKeys(ctx, keys, reload, logger)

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
	users := store.New(pool)

	if seed != "" {
		if err := seedBusinessMember(ctx, users, seed, seedBusiness, logger); err != nil {
			return err
		}
	}
	if seedAdmin != "" {
		if err := seedAccount(ctx, users, "AUTH_DEV_SEED_ADMIN", seedAdmin, "admin", logger); err != nil {
			return err
		}
	}
	if seedClients != "" {
		if err := seedServiceClients(ctx, users, seedClients, logger); err != nil {
			return err
		}
	}

	lc := &httpx.Lifecycle{}
	api := authapi.New(users, keys, authapi.Config{
		Issuer: strings.TrimRight(issuer.String(), "/"), Audience: audience, TokenTTL: ttl, ServiceTokenTTL: serviceTTL,
		RefreshTTL: refreshTTL, RefreshGrace: refreshGrace,
		Hashing: password.Default, Lifecycle: lc, Logger: logger,
	})
	handler := otelhttp.NewHandler(api, "auth",
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" }),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " " + r.URL.Path }),
	)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return lc.Serve(ctx, ln, handler, httpx.ServeOptions{DrainDelay: drain, ShutdownTimeout: shutdown, Logger: logger})
}

// seedBusinessMember ensures the local "organizer": since ADR 0010 a member of
// a sample business, so it creates and publishes events as any business does.
// The variable keeps its name, so existing stacks and secrets still work.
func seedBusinessMember(ctx context.Context, users *store.Store, seed, business string, logger *slog.Logger) error {
	email, pw, ok := strings.Cut(seed, ":")
	if !ok || email == "" || len(pw) < password.MinLength {
		return errors.New("AUTH_DEV_SEED_ORGANIZER: want email:password with a 12+ character password")
	}
	hash, err := password.Hash(pw, password.Default)
	if err != nil {
		return err
	}
	b, err := users.EnsureBusinessMember(ctx, email, hash, business)
	if err != nil {
		return fmt.Errorf("seed business member: %w", err)
	}
	logger.Warn("dev seed: business member ensured; never set AUTH_DEV_SEED_ORGANIZER outside local/e2e",
		"email", email, "business_id", b.ID)
	return nil
}

// seedAccount ensures a local account with one role (the admin).
func seedAccount(ctx context.Context, users *store.Store, envName, seed, role string, logger *slog.Logger) error {
	email, pw, ok := strings.Cut(seed, ":")
	if !ok || email == "" || len(pw) < password.MinLength {
		return errors.New(envName + ": want email:password with a 12+ character password")
	}
	hash, err := password.Hash(pw, password.Default)
	if err != nil {
		return err
	}
	if err := users.Upsert(ctx, email, hash, []string{role}); err != nil {
		return fmt.Errorf("seed %s: %w", role, err)
	}
	logger.Warn("dev seed: "+role+" account ensured; never set "+envName+" outside local/e2e", "email", email)
	return nil
}

// seedServiceClients creates or rotates OAuth clients from
// "id:secret;id:secret", all with the "service" role. Local/e2e only; a real
// deployment provisions clients from Secret Manager instead.
func seedServiceClients(ctx context.Context, users *store.Store, seed string, logger *slog.Logger) error {
	for _, entry := range strings.Split(seed, ";") {
		id, secret, ok := strings.Cut(strings.TrimSpace(entry), ":")
		if !ok || id == "" || len(secret) < 24 {
			return errors.New("AUTH_DEV_SEED_CLIENTS: want id:secret;… with 24+ character secrets")
		}
		hash, err := password.Hash(secret, password.Default)
		if err != nil {
			return err
		}
		if err := users.UpsertClient(ctx, id, hash, []string{"service"}); err != nil {
			return fmt.Errorf("seed client %s: %w", id, err)
		}
		logger.Warn("dev seed: service client ensured; never set AUTH_DEV_SEED_CLIENTS outside local/e2e", "client_id", id)
	}
	return nil
}

func reloadKeys(ctx context.Context, keys *token.KeySet, every time.Duration, logger *slog.Logger) {
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	last := keys.Signer().Kid
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := keys.Reload(); err != nil {
				logger.Error("key reload failed; keeping previous keys", "err", err)
				continue
			}
			if kid := keys.Signer().Kid; kid != last {
				logger.Info("signing key rotated", "kid", kid, "previous", last)
				last = kid
			}
		}
	}
}
