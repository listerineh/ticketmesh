package store

import (
	"context"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Change is one numbered change to an event's seats and standing zones, as
// absolute states: a seat's state, a zone's free places (C3).
type Change struct {
	EventID string
	Seq     int64
	Seats   map[string]string
	Zones   map[string]int
}

// OnChange sets what hears each change once its transaction has committed.
// It runs on the caller's goroutine and must not block; a change it fails to
// pass on is a gap the client fills by reading C2 again.
func (s *Store) OnChange(f func(context.Context, Change)) { s.onChange = f }

// changes collects, inside one transaction, what it changed per event.
type changes struct {
	seats map[string]map[string]string
	zones map[string]map[string]int
}

func newChanges() *changes {
	return &changes{seats: map[string]map[string]string{}, zones: map[string]map[string]int{}}
}

func (c *changes) seat(eventID, seatID, state string) {
	if c.seats[eventID] == nil {
		c.seats[eventID] = map[string]string{}
	}
	c.seats[eventID][seatID] = state
}

func (c *changes) zone(eventID, zoneID string, available int) {
	if c.zones[eventID] == nil {
		c.zones[eventID] = map[string]int{}
	}
	c.zones[eventID][zoneID] = available
}

// seatRows records rows of (event_id, seat_id) that now have state.
func (c *changes) seatRows(rows pgx.Rows, state string) error {
	for rows.Next() {
		var eventID, seatID string
		if err := rows.Scan(&eventID, &seatID); err != nil {
			rows.Close()
			return err
		}
		c.seat(eventID, seatID, state)
	}
	return rows.Err()
}

// number gives each changed event its next seq, in event order so that two
// transactions over several events (sweeps) never wait on each other in a
// circle. Call it as the transaction's last statement: the event row stays
// locked until commit, so numbers follow commit order.
func (c *changes) number(ctx context.Context, tx pgx.Tx) ([]Change, error) {
	events := slices.Sorted(maps.Keys(c.seats))
	for id := range c.zones {
		if _, ok := c.seats[id]; !ok {
			events = append(events, id)
		}
	}
	slices.Sort(events)
	out := make([]Change, 0, len(events))
	for _, id := range events {
		ch := Change{EventID: id, Seats: c.seats[id], Zones: c.zones[id]}
		if err := tx.QueryRow(ctx,
			`UPDATE event_inventory SET availability_seq = availability_seq + 1 WHERE event_id = $1 RETURNING availability_seq`,
			id).Scan(&ch.Seq); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, nil
}

// commit numbers the changes, commits, then passes them on.
func (s *Store) commit(ctx context.Context, tx pgx.Tx, c *changes) error {
	numbered, err := c.number(ctx, tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.publish(ctx, numbered)
	return nil
}

// publish passes committed changes on to the live channel.
func (s *Store) publish(ctx context.Context, numbered []Change) {
	if s.onChange != nil {
		for _, ch := range numbered {
			s.onChange(ctx, ch)
		}
	}
}
