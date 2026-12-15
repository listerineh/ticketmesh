// Package consumer records, from catalog.event.published, which business
// owns each published event and its slug (ADR 0013), and, from the orders
// that end unpaid, gives their reserved tickets back to their code's cap
// (C18, phase 15 slice c). Copied in shape from inventory's.
package consumer

import (
	"context"
	"fmt"

	"github.com/listerineh/ticketmesh/promotions/internal/events"
)

// Outcome tells the transport what to do with a message.
type Outcome int

const (
	// Ack: the effect is committed (or there is none to make).
	Ack Outcome = iota
	// Retry: a transient failure; redeliver later.
	Retry
	// Poison: the message can never succeed; dead-letter it, never retry.
	Poison
)

func (o Outcome) String() string {
	return [...]string{"ack", "retry", "poison"}[o]
}

// Recorder is what Process needs from the store.
type Recorder interface {
	RecordPublished(ctx context.Context, eventID, businessID, slug string) error
}

// Processor handles catalog.event.published. It knows nothing about NATS,
// so every branch is testable with plain bytes.
type Processor struct{ Store Recorder }

// Result is what happened to one message. Duplicate stays false: recording
// an owner twice is harmless, so promotions keeps no inbox.
type Result struct {
	Outcome   Outcome
	MessageID string
	Duplicate bool
	Err       error
}

func (p Processor) Process(ctx context.Context, body []byte) Result {
	ev, err := events.DecodeEventPublished(body)
	if err != nil {
		return Result{Outcome: Poison, MessageID: ev.MessageID, Err: err}
	}
	if ev.BusinessID == "" {
		// An event from before businesses: nobody can make codes for it.
		return Result{Outcome: Ack, MessageID: ev.MessageID}
	}
	if err := p.Store.RecordPublished(ctx, ev.EventID, ev.BusinessID, ev.Slug); err != nil {
		return Result{Outcome: Retry, MessageID: ev.MessageID, Err: fmt.Errorf("record: %w", err)}
	}
	return Result{Outcome: Ack, MessageID: ev.MessageID}
}

// Releaser is what OrderProcessor needs from the store.
type Releaser interface {
	Release(ctx context.Context, orderID string) error
}

// OrderProcessor handles orders.order.cancelled and orders.order.expired:
// the order's reserved tickets go back to its code's cap. Releasing twice is
// harmless, so a redelivery needs no inbox.
type OrderProcessor struct{ Store Releaser }

func (p OrderProcessor) Process(ctx context.Context, body []byte) Result {
	ev, err := events.DecodeOrderEnded(body)
	if err != nil {
		return Result{Outcome: Poison, MessageID: ev.MessageID, Err: err}
	}
	if err := p.Store.Release(ctx, ev.OrderID); err != nil {
		return Result{Outcome: Retry, MessageID: ev.MessageID, Err: fmt.Errorf("release: %w", err)}
	}
	return Result{Outcome: Ack, MessageID: ev.MessageID}
}
