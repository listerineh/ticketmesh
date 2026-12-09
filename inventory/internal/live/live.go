// Package live passes each committed change to an event's seats and zones on
// to the notifier (C3) as inventory.availability.changed v1: on core NATS
// locally, fire and forget; on GCP to Pub/Sub (pubsub.go), synchronously with
// a short deadline. A change that does not get out is a gap in the event's
// sequence, and the page that misses it reads the availability again; a hold
// never fails because of it.
package live

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

// Conn is the part of *nats.Conn this needs; *PubSub has it too.
type Conn interface {
	PublishMsg(m *nats.Msg) error
}

// Forward returns the store's change hook: one message per change, with the
// request's trace context in the headers.
func Forward(conn Conn, logger *slog.Logger, now func() time.Time) func(context.Context, store.Change) {
	return func(ctx context.Context, c store.Change) {
		zones := make(map[string]events.ZoneAvailable, len(c.Zones))
		for id, n := range c.Zones {
			zones[id] = events.ZoneAvailable{Available: n}
		}
		body, err := events.EncodeAvailabilityChanged(events.AvailabilityChange{
			EventID: c.EventID, Seq: c.Seq, Seats: c.Seats, Zones: zones,
		}, newID(), now())
		if err == nil {
			msg := &nats.Msg{Subject: events.AvailabilityChangedSubject, Data: body, Header: nats.Header{}}
			// Lowercase, as the Node producers write it: NATS header names are case-sensitive.
			carrier := propagation.MapCarrier{}
			otel.GetTextMapPropagator().Inject(ctx, carrier)
			for k, v := range carrier {
				msg.Header[k] = []string{v}
			}
			err = conn.PublishMsg(msg)
		}
		if err != nil {
			logger.WarnContext(ctx, "availability change not published; pages will read it again",
				"event_id", c.EventID, "seq", c.Seq, "err", err)
		}
	}
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
