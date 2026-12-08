// Package consumer turns catalog events into inventory.
package consumer

import (
	"context"
	"errors"
	"fmt"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
	"github.com/listerineh/ticketmesh/inventory/internal/seats"
	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

// Outcome tells the transport what to do with a message.
type Outcome int

const (
	// Ack: the effect is committed (or was already, for a duplicate).
	Ack Outcome = iota
	// Retry: a transient failure; redeliver later.
	Retry
	// Poison: the message can never succeed; dead-letter it, never retry.
	Poison
)

func (o Outcome) String() string {
	return [...]string{"ack", "retry", "poison"}[o]
}

// Materializer is what Process needs from the store.
type Materializer interface {
	Materialize(ctx context.Context, consumer, messageID string, ev store.Event) (duplicate bool, err error)
}

// Processor handles catalog.event.published. It knows nothing about NATS,
// so every branch is testable with plain bytes.
type Processor struct {
	Store    Materializer
	Consumer string // inbox namespace, e.g. "inventory"
}

// Result is what happened to one message.
type Result struct {
	Outcome   Outcome
	MessageID string
	Duplicate bool
	Err       error
}

func (p Processor) Process(ctx context.Context, body []byte) Result {
	ev, err := events.DecodeEventPublished(body)
	if err != nil {
		return Result{Outcome: Poison, MessageID: ev.ID, Err: err}
	}
	dup, err := p.Store.Materialize(ctx, p.Consumer, ev.ID, store.Event{
		ID:       ev.Data.EventID,
		Capacity: ev.Data.Capacity,
		Currency: ev.Data.Currency,
		StartsAt: ev.Data.StartsAt,
		Seats:    seats.Expand(ev.Data.SeatMap),
		Zones:    seats.Zones(ev.Data.SeatMap),
		Limits:   limits(ev.Data.Limits),
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return Result{Outcome: Retry, MessageID: ev.ID, Err: err}
		}
		return Result{Outcome: Retry, MessageID: ev.ID, Err: fmt.Errorf("materialize: %w", err)}
	}
	return Result{Outcome: Ack, MessageID: ev.ID, Duplicate: dup}
}

// limits carries the event's purchase limit into the store (nil: none).
func limits(l *events.Limits) *store.Limits {
	if l == nil {
		return nil
	}
	return &store.Limits{MaxPerOrder: l.MaxPerOrder, OnePerAccount: l.OnePerAccount}
}
