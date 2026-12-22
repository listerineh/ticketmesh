// Package consumer keeps and counts the messages of catalog, orders and payments (ADR 0015).
// Copied in shape from promotions'.
package consumer

import (
	"context"
	"fmt"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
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
	Record(ctx context.Context, m events.Message) (duplicate bool, err error)
}

// Processor keeps a message in the log and counts it. It knows nothing about NATS, so every
// branch is testable with plain bytes.
type Processor struct{ Store Recorder }

// Result is what happened to one message.
type Result struct {
	Outcome   Outcome
	MessageID string
	Duplicate bool
	Err       error
}

func (p Processor) Process(ctx context.Context, body []byte) Result {
	m, err := events.Decode(body)
	if err != nil {
		return Result{Outcome: Poison, MessageID: m.ID, Err: err}
	}
	duplicate, err := p.Store.Record(ctx, m)
	if err != nil {
		return Result{Outcome: Retry, MessageID: m.ID, Err: fmt.Errorf("record: %w", err)}
	}
	return Result{Outcome: Ack, MessageID: m.ID, Duplicate: duplicate}
}
