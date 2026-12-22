// Package consumer turns catalog events into inventory.
package consumer

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	CloseEvent(ctx context.Context, eventID string, at time.Time) error
	ReleaseEventHolds(ctx context.Context, consumer, messageID, eventID string, now time.Time) (duplicate bool, released int, err error)
}

// Subjects are the catalog subjects inventory consumes.
var Subjects = []string{events.EventPublishedSubject, events.EventUnpublishedSubject, events.EventCancelledSubject}

// Processor handles catalog.event.published, .unpublished and .cancelled.
// It knows nothing about NATS or Pub/Sub, so every branch is testable with
// plain bytes.
type Processor struct {
	Store    Materializer
	Consumer string           // inbox namespace, e.g. "inventory"
	Now      func() time.Time // nil: time.Now
}

// Result is what happened to one message.
type Result struct {
	Outcome   Outcome
	MessageID string
	Duplicate bool
	Err       error
}

// Process routes a message by its CloudEvents type.
func (p Processor) Process(ctx context.Context, body []byte) Result {
	typ, err := events.TypeOf(body)
	if err != nil {
		return Result{Outcome: Poison, Err: err}
	}
	switch typ {
	case events.EventUnpublishedType, events.EventCancelledType:
		return p.closed(ctx, body)
	default:
		return p.published(ctx, body)
	}
}

// closed, for an unpublish or a cancel, closes the event, then releases its
// open holds (store.CloseEvent).
func (p Processor) closed(ctx context.Context, body []byte) Result {
	ev, err := events.DecodeEventClosed(body)
	if err != nil {
		return Result{Outcome: Poison, MessageID: ev.ID, Err: err}
	}
	if err := p.Store.CloseEvent(ctx, ev.Data.EventID, ev.Time); err != nil {
		// Unknown event included: its publish is still on the way, so wait for it.
		return Result{Outcome: Retry, MessageID: ev.ID, Err: fmt.Errorf("close event: %w", err)}
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	dup, _, err := p.Store.ReleaseEventHolds(ctx, p.Consumer, ev.ID, ev.Data.EventID, now())
	if err != nil {
		return Result{Outcome: Retry, MessageID: ev.ID, Err: fmt.Errorf("release holds: %w", err)}
	}
	return Result{Outcome: Ack, MessageID: ev.ID, Duplicate: dup}
}

func (p Processor) published(ctx context.Context, body []byte) Result {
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
		At:       ev.Time,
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
