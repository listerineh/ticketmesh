// Package store keeps reporting's log of messages and the numbers built from it, in PostgreSQL
// (ADR 0015).
//
// The numbers are a function of the log and of nothing else: not of the order messages arrived
// in, nor of how often each did. Record and Rebuild go through the same apply, and the
// integration tests compare what they leave.
package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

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
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('reporting.migrations'))`); err != nil {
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

// Record keeps a message in the log and counts it, in one transaction. A message already in the
// log changes nothing and reports duplicate.
func (s *Store) Record(ctx context.Context, m events.Message) (duplicate bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Many messages at once, but none during a rebuild; and one at a time per event or order, so
	// two publications of an event each see the other in the log.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('reporting.rebuild', 0))`); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1, hashtext($1))`, m.Subject); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO messages (id, type, subject, at, data) VALUES ($1, $2, $3, $4, $5) ON CONFLICT (id) DO NOTHING`,
		m.ID, m.Type, m.Subject, m.At, m.Data)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return true, nil
	}
	if err := apply(ctx, tx, m); err != nil {
		return false, err
	}
	return false, tx.Commit(ctx)
}

// apply counts one message of the log. Applying the same messages in another order, or one twice,
// leaves the same rows.
func apply(ctx context.Context, tx pgx.Tx, m events.Message) error {
	p, err := m.Payload()
	if err != nil {
		return err
	}
	switch p := p.(type) {
	case events.Event:
		return deriveEvent(ctx, tx, m.Subject)
	case events.Order:
		zoneIDs, quantities := []string{}, []int32{}
		for _, z := range p.Zones {
			zoneIDs, quantities = append(zoneIDs, z.ID), append(quantities, int32(z.Quantity))
		}
		seatIDs := p.SeatIDs
		if seatIDs == nil {
			seatIDs = []string{}
		}
		var paidAt, refundedAt *time.Time
		if m.Type == events.Paid {
			paidAt = &m.At
		} else {
			refundedAt = &m.At
		}
		// LEAST ignores NULL: each message sets its own time and leaves the other's.
		_, err := tx.Exec(ctx, `
			INSERT INTO orders (order_id, event_id, currency, total_cents, tickets, seat_ids, zone_ids, zone_quantities, paid_at, refunded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (order_id) DO UPDATE SET
				event_id = EXCLUDED.event_id, currency = EXCLUDED.currency, total_cents = EXCLUDED.total_cents,
				tickets = EXCLUDED.tickets, seat_ids = EXCLUDED.seat_ids,
				zone_ids = EXCLUDED.zone_ids, zone_quantities = EXCLUDED.zone_quantities,
				paid_at = LEAST(orders.paid_at, EXCLUDED.paid_at),
				refunded_at = LEAST(orders.refunded_at, EXCLUDED.refunded_at)`,
			m.Subject, p.EventID, p.Currency, p.TotalCents, p.Tickets(), seatIDs, zoneIDs, quantities, paidAt, refundedAt)
		return err
	case events.RefundRequest:
		// The order's own messages know its event and its money; this one only adds the request.
		_, err := tx.Exec(ctx, `
			INSERT INTO orders (order_id, currency, total_cents, refund_asked_at, refund_cause) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (order_id) DO UPDATE SET
				refund_cause = CASE WHEN orders.refund_asked_at <= EXCLUDED.refund_asked_at THEN orders.refund_cause ELSE EXCLUDED.refund_cause END,
				refund_asked_at = LEAST(orders.refund_asked_at, EXCLUDED.refund_asked_at)`,
			m.Subject, p.Currency, p.AmountCents, m.At, p.Cause)
		return err
	case events.RefundNews:
		var failedAt, madeAt *time.Time
		if p.Failed {
			failedAt = &m.At
		} else {
			madeAt = &m.At
		}
		// GREATEST ignores NULL. The last of each is what counts: see Problems.
		_, err := tx.Exec(ctx, `
			INSERT INTO orders (order_id, currency, total_cents, refund_failed_at, refund_made_at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (order_id) DO UPDATE SET
				refund_failed_at = GREATEST(orders.refund_failed_at, EXCLUDED.refund_failed_at),
				refund_made_at = GREATEST(orders.refund_made_at, EXCLUDED.refund_made_at)`,
			m.Subject, p.Currency, p.AmountCents, failedAt, madeAt)
		return err
	case events.RefusedAttempt:
		_, err := tx.Exec(ctx, `INSERT INTO refused_attempts (message_id, at, reason) VALUES ($1, $2, $3) ON CONFLICT (message_id) DO NOTHING`,
			m.ID, m.At, p.Reason)
		return err
	case events.FailedPayment:
		_, err := tx.Exec(ctx, `
			INSERT INTO failed_payments (payment_id, at, reason) VALUES ($1, $2, $3)
			ON CONFLICT (payment_id) DO UPDATE SET at = LEAST(failed_payments.at, EXCLUDED.at)`,
			p.PaymentID, m.At, p.Reason)
		return err
	}
	return fmt.Errorf("no numbers for %T", p)
}

// deriveEvent writes an event's rows from every publication of it in the log, the oldest first,
// so a late or repeated message cannot leave them different.
func deriveEvent(ctx context.Context, tx pgx.Tx, eventID string) error {
	rows, err := tx.Query(ctx, `
		SELECT id::text, type, at, data FROM messages
		WHERE subject = $1 AND type = ANY($2) ORDER BY at, id`,
		eventID, []string{events.PublishedV1, events.PublishedV2})
	if err != nil {
		return err
	}
	logged, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (events.Message, error) {
		m := events.Message{Subject: eventID}
		err := row.Scan(&m.ID, &m.Type, &m.At, &m.Data)
		return m, err
	})
	if err != nil {
		return err
	}
	publications := make([]events.Event, 0, len(logged))
	for _, m := range logged {
		p, err := m.Payload()
		if err != nil {
			return fmt.Errorf("logged message %s: %w", m.ID, err)
		}
		publications = append(publications, p.(events.Event))
	}
	ev := events.Merge(publications)
	var business *string
	if ev.BusinessID != "" {
		business = &ev.BusinessID
	}
	batch := &pgx.Batch{}
	batch.Queue(`
		INSERT INTO events (event_id, business_id, currency, published_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (event_id) DO UPDATE SET business_id = EXCLUDED.business_id, currency = EXCLUDED.currency, published_at = EXCLUDED.published_at`,
		eventID, business, ev.Currency, logged[0].At)
	batch.Queue(`DELETE FROM event_blocks WHERE event_id = $1`, eventID)
	for i, b := range ev.Blocks {
		seats := b.Seats
		if seats == nil {
			seats = []string{}
		}
		batch.Queue(`INSERT INTO event_blocks (event_id, block_id, position, kind, price_cents, capacity, seats) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			eventID, b.ID, i, b.Kind, b.PriceCents, b.Capacity, seats)
	}
	return tx.SendBatch(ctx, batch).Close()
}

// rebuildPage is how many messages Rebuild reads at a time.
const rebuildPage = 500

// Rebuild deletes the numbers and counts the whole log again, in one transaction: readers see the
// old numbers until it commits, and new messages wait for it. It answers how many messages it
// counted.
func (s *Store) Rebuild(ctx context.Context) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('reporting.rebuild', 0))`); err != nil {
		return 0, err
	}
	// DELETE and not TRUNCATE, which would lock readers out.
	for _, table := range []string{"events", "event_blocks", "orders", "failed_payments", "refused_attempts"} {
		if _, err := tx.Exec(ctx, "DELETE FROM "+table); err != nil {
			return 0, err
		}
	}
	counted := 0
	derived := map[string]bool{}
	after := "00000000-0000-0000-0000-000000000000"
	for {
		rows, err := tx.Query(ctx, `SELECT id::text, type, subject::text, at, data FROM messages WHERE id > $1 ORDER BY id LIMIT $2`, after, rebuildPage)
		if err != nil {
			return 0, err
		}
		page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (events.Message, error) {
			var m events.Message
			err := row.Scan(&m.ID, &m.Type, &m.Subject, &m.At, &m.Data)
			return m, err
		})
		if err != nil {
			return 0, err
		}
		for _, m := range page {
			counted++
			// An event's rows come from all its publications at once.
			if events.IsPublication(m.Type) {
				if derived[m.Subject] {
					continue
				}
				derived[m.Subject] = true
			}
			if err := apply(ctx, tx, m); err != nil {
				return 0, fmt.Errorf("message %s: %w", m.ID, err)
			}
		}
		if len(page) < rebuildPage {
			return counted, tx.Commit(ctx)
		}
		after = page[len(page)-1].ID
	}
}
