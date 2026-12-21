// Package store keeps inventory state in Postgres.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"hash/fnv"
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

type Store struct {
	pool     *pgxpool.Pool
	onChange func(context.Context, Change)
}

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
	Zones    []seats.Zone
	Limits   *Limits // nil: no limit beyond the hold's cap of 10
	// At is the catalog's time of the publish (the message's time). A
	// republish reopens an event closed by an older unpublish; zero: unknown.
	At time.Time
}

// Limits is an event's purchase limit: one of the two is set.
type Limits struct {
	MaxPerOrder   *int  `json:"maxPerOrder,omitempty"`
	OnePerAccount *bool `json:"onePerAccount,omitempty"`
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

	var maxPerOrder *int
	onePerAccount := false
	if l := ev.Limits; l != nil {
		maxPerOrder = l.MaxPerOrder
		onePerAccount = l.OnePerAccount != nil && *l.OnePerAccount
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO event_inventory (event_id, capacity, currency, starts_at, max_per_order, one_per_account, state_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (event_id) DO UPDATE SET on_sale = true, state_at = EXCLUDED.state_at
		 WHERE event_inventory.state_at IS NULL OR event_inventory.state_at < EXCLUDED.state_at`,
		ev.ID, ev.Capacity, ev.Currency, ev.StartsAt, maxPerOrder, onePerAccount, nullTime(ev.At)); err != nil {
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
	// the same event ever arrived under a different message id, and a
	// republish (after an unpublish, C22) keeps every sold and held seat as
	// it is: only seats it has never seen are added.
	if _, err := tx.Exec(ctx,
		`INSERT INTO seats (event_id, seat_id, section_id, row_label, seat_number, price_cents)
		 SELECT $1, * FROM unnest($2::text[], $3::text[], $4::text[], $5::int[], $6::int[])
		 ON CONFLICT (event_id, seat_id) DO NOTHING`,
		ev.ID, ids, sections, rows, numbers, prices); err != nil {
		return false, fmt.Errorf("seats: %w", err)
	}
	if len(ev.Zones) > 0 {
		m := len(ev.Zones)
		zids, zprices, zcaps := make([]string, m), make([]int32, m), make([]int32, m)
		for i, z := range ev.Zones {
			zids[i], zprices[i], zcaps[i] = z.ID, int32(z.PriceCents), int32(z.Capacity)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO zones (event_id, zone_id, price_cents, capacity, available)
			 SELECT $1, z.id, z.price, z.cap, z.cap FROM unnest($2::text[], $3::int[], $4::int[]) AS z(id, price, cap)
			 ON CONFLICT (event_id, zone_id) DO NOTHING`,
			ev.ID, zids, zprices, zcaps); err != nil {
			return false, fmt.Errorf("zones: %w", err)
		}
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

// ZoneAvailability is the free places left in a standing zone.
type ZoneAvailability struct {
	Available int `json:"available"`
}

// Availability is every seat's state and every zone's free places: what a
// seat map paints. Version is a checksum of that state, so it changes
// whenever any seat or zone does (a lapsed hold included) and clients can
// skip repainting when it has not. Seq is the last numbered change this
// state includes (C3): a client applies the changes after it.
type Availability struct {
	EventID string                      `json:"eventId"`
	Version uint32                      `json:"version"`
	Seq     int64                       `json:"seq"`
	Seats   map[string]string           `json:"seats"`
	Zones   map[string]ZoneAvailability `json:"zones"`
}

// Availability returns the event's per-seat state, or ErrNotFound. Like
// Summary, a seat whose hold lapsed is available before the sweeper runs.
func (s *Store) Availability(ctx context.Context, eventID string, now time.Time) (Availability, error) {
	out := Availability{EventID: eventID, Seats: map[string]string{}, Zones: map[string]ZoneAvailability{}}
	// Seq first, then the state: every change numbered up to it has
	// committed, so the state read next includes it (and maybe later ones,
	// which a client applying absolute states again does no harm with).
	err := s.pool.QueryRow(ctx, `SELECT availability_seq FROM event_inventory WHERE event_id = $1`, eventID).Scan(&out.Seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	h := fnv.New32a()
	rows, err := s.pool.Query(ctx,
		`SELECT seat_id,
		        CASE WHEN status = 'held' AND held_until <= $2 THEN 'available' ELSE status END
		 FROM seats WHERE event_id = $1 ORDER BY seat_id`, eventID, now)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			rows.Close()
			return out, err
		}
		out.Seats[id] = state
		_, _ = fmt.Fprintf(h, "%s=%s;", id, state)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	zrows, err := s.pool.Query(ctx, `SELECT zone_id, available FROM zones WHERE event_id = $1 ORDER BY zone_id`, eventID)
	if err != nil {
		return out, err
	}
	defer zrows.Close()
	for zrows.Next() {
		var id string
		var available int
		if err := zrows.Scan(&id, &available); err != nil {
			return out, err
		}
		out.Zones[id] = ZoneAvailability{Available: available}
		_, _ = fmt.Fprintf(h, "%s:%d;", id, available)
	}
	out.Version = h.Sum32()
	return out, zrows.Err()
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
