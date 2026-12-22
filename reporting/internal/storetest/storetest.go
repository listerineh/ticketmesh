// Package storetest gives integration tests a real Postgres.
package storetest

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/listerineh/ticketmesh/reporting/internal/store"
)

// Pool is a migrated, empty database in a schema of its own, so packages tested at the same time
// do not touch each other's tables. The test skips without REPORTING_TEST_DATABASE_URL; CI sets it
// and fails the job if anything skips.
func Pool(t *testing.T, schema string) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("REPORTING_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("REPORTING_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	name := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+name+" CASCADE; CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}
