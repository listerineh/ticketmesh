// Package store keeps inventory state in Postgres.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/listerineh/ticketmesh/inventory/internal/seats"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// ErrNotFound means the event has no materialised inventory (yet).
var ErrNotFound = errors.New("store: event not found")

type Store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies pending migrations once each, serialised across replicas
// by a transaction-level advisory lock.
func Migrate(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('inventory.migrations'))`); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return 0, err
	}
	applied := 0
	for _, name := range names {
		v, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return applied, fmt.Errorf("migration %s: bad version prefix", name)
		}
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, v).Scan(&done); err != nil {
			return applied, err
		}
		if done {
			continue
		}
		sql, _ := migrationFiles.ReadFile("migrations/" + name)
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return applied, fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, v); err != nil {
			return applied, err
		}
		applied++
	}
	return applied, tx.Commit(ctx)
}

// Event is what materialisation needs to know about a published event.
type Event struct {
	ID       string
	Capacity int
	Currency string
	StartsAt time.Time
	Seats    []seats.Seat
}

// Materialize records messageID in the inbox and creates the event's seats,
// in one transaction. duplicate is true when the message was already
// processed; nothing is written then and the caller should just ack.
func (s *Store) Materialize(ctx context.Context, consumer, messageID string, ev Event) (duplicate bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// If another delivery of the same message is mid-transaction, this
	// INSERT waits for it; after it commits we see the row and do nothing.
	tag, err := tx.Exec(ctx,
		`INSERT INTO inbox (consumer, message_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, consumer, messageID)
	if err != nil {
		return false, fmt.Errorf("inbox: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return true, tx.Commit(ctx)
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO event_inventory (event_id, capacity, currency, starts_at) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (event_id) DO NOTHING`, ev.ID, ev.Capacity, ev.Currency, ev.StartsAt); err != nil {
		return false, fmt.Errorf("event_inventory: %w", err)
	}

	n := len(ev.Seats)
	ids, sections, rows := make([]string, n), make([]string, n), make([]string, n)
	numbers, prices := make([]int32, n), make([]int32, n)
	for i, st := range ev.Seats {
		ids[i], sections[i], rows[i] = st.ID, st.Section, st.Row
		numbers[i], prices[i] = int32(st.Number), int32(st.PriceCents)
	}
	// One statement for every seat. ON CONFLICT keeps it idempotent even if
	// the same event ever arrived under a different message id.
	if _, err := tx.Exec(ctx,
		`INSERT INTO seats (event_id, seat_id, section_id, row_label, seat_number, price_cents)
		 SELECT $1, * FROM unnest($2::text[], $3::text[], $4::text[], $5::int[], $6::int[])
		 ON CONFLICT (event_id, seat_id) DO NOTHING`,
		ev.ID, ids, sections, rows, numbers, prices); err != nil {
		return false, fmt.Errorf("seats: %w", err)
	}
	return false, tx.Commit(ctx)
}

// SectionSummary counts seats in one section.
type SectionSummary struct {
	Section   string `json:"section"`
	Total     int    `json:"total"`
	Available int    `json:"available"`
	Held      int    `json:"held"`
	Sold      int    `json:"sold"`
}

// Summary is an event's seat availability.
type Summary struct {
	EventID   string           `json:"eventId"`
	Capacity  int              `json:"capacity"`
	Total     int              `json:"total"`
	Available int              `json:"available"`
	Held      int              `json:"held"`
	Sold      int              `json:"sold"`
	Sections  []SectionSummary `json:"sections"`
}

// Summary returns seat counts for an event, or ErrNotFound. A seat whose
// hold lapsed counts as available even if the sweeper has not run yet.
func (s *Store) Summary(ctx context.Context, eventID string, now time.Time) (Summary, error) {
	out := Summary{EventID: eventID, Sections: []SectionSummary{}}
	err := s.pool.QueryRow(ctx, `SELECT capacity FROM event_inventory WHERE event_id = $1`, eventID).Scan(&out.Capacity)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT section_id, count(*),
		        count(*) FILTER (WHERE status = 'available' OR (status = 'held' AND held_until <= $2)),
		        count(*) FILTER (WHERE status = 'held' AND held_until > $2),
		        count(*) FILTER (WHERE status = 'sold')
		 FROM seats WHERE event_id = $1 GROUP BY section_id ORDER BY section_id`, eventID, now)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var ss SectionSummary
		if err := rows.Scan(&ss.Section, &ss.Total, &ss.Available, &ss.Held, &ss.Sold); err != nil {
			return out, err
		}
		out.Total += ss.Total
		out.Available += ss.Available
		out.Held += ss.Held
		out.Sold += ss.Sold
		out.Sections = append(out.Sections, ss)
	}
	return out, rows.Err()
}
