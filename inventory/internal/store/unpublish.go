package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// An unpublish (catalog.event.unpublished, C22) or a cancel
// (catalog.event.cancelled, C23) runs in two transactions,
// in this order, so that no hold outlives it without either one locking the
// event row for long (holds of a flash sale take that lock only at their end):
//
//  1. CloseEvent marks the event off sale. From its commit on, a new hold is
//     refused, at its start or, if it started before, at commitOnSale.
//  2. ReleaseEventHolds records the message in the inbox and releases every
//     active hold, now all of them committed before step 1 ended.
//
// A redelivery after step 1 alone finds the event closed (CloseEvent is a
// no-op) and does step 2, whose inbox row makes it run once.

// ErrUnknownEvent: the unpublish or cancel arrived before the event was materialised.
// The caller retries it; the publish comes first from the same stream.
var ErrUnknownEvent = errors.New("store: close of an event not materialised yet")

// CloseEvent takes the event off sale unless a newer message
// (by catalog time) was applied already.
func (s *Store) CloseEvent(ctx context.Context, eventID string, at time.Time) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE event_inventory SET on_sale = false, state_at = $2
		 WHERE event_id = $1 AND (state_at IS NULL OR state_at < $2)`, eventID, at)
	if err != nil {
		return fmt.Errorf("close event: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM event_inventory WHERE event_id = $1)`, eventID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrUnknownEvent
	}
	return nil // already closed by this message, or a newer message won
}

// ReleaseEventHolds releases the event's active holds and frees their seats
// and places, if the event is still off sale (a newer publish may have
// reopened it). Sold seats stay sold. duplicate: the message was handled.
func (s *Store) ReleaseEventHolds(ctx context.Context, consumer, messageID, eventID string, now time.Time) (duplicate bool, released int, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`INSERT INTO inbox (consumer, message_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, consumer, messageID)
	if err != nil {
		return false, 0, fmt.Errorf("inbox: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return true, 0, tx.Commit(ctx)
	}
	var onSale bool
	if err := tx.QueryRow(ctx, `SELECT on_sale FROM event_inventory WHERE event_id = $1`, eventID).Scan(&onSale); err != nil {
		return false, 0, err
	}
	if onSale {
		return false, 0, tx.Commit(ctx)
	}
	// Holds, then seats, then zones, then the event row (in commit): the
	// order every other transaction locks them in. A lapsed hold is left to
	// the sweeper, which frees it the same way.
	rows, err := tx.Query(ctx,
		`UPDATE holds SET status = 'released'
		 WHERE event_id = $1 AND status = 'held' AND expires_at > $2
		 RETURNING id`, eventID, now)
	if err != nil {
		return false, 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, 0, err
	}
	cs := newChanges()
	if err := freeExpired(ctx, tx, ids, cs); err != nil {
		return false, 0, err
	}
	return false, len(ids), s.commit(ctx, tx, cs)
}
