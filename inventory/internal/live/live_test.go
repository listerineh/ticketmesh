package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

type fakeConn struct {
	sent []*nats.Msg
	err  error
}

func (f *fakeConn) PublishMsg(m *nats.Msg) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, m)
	return nil
}

const event = "e0000000-0000-4000-8000-000000000002"

var at = time.Date(2027, 1, 10, 15, 4, 7, 0, time.UTC)

func TestForwardPublishesTheChangeWithTraceContext(t *testing.T) {
	otel.SetTextMapPropagator(propagation.TraceContext{})
	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("t").Start(context.Background(), "hold")
	defer span.End()

	conn := &fakeConn{}
	Forward(conn, slog.New(slog.DiscardHandler), func() time.Time { return at })(ctx, store.Change{
		EventID: event, Seq: 3, Seats: map[string]string{"platea-A-1": "held"}, Zones: map[string]int{"pista": 88},
	})
	if len(conn.sent) != 1 {
		t.Fatalf("sent %d messages", len(conn.sent))
	}
	m := conn.sent[0]
	if m.Subject != "inventory.availability.changed" {
		t.Errorf("subject %q", m.Subject)
	}
	if !strings.Contains(m.Header.Get("traceparent"), span.SpanContext().TraceID().String()) {
		t.Errorf("traceparent %q does not carry the request's trace", m.Header.Get("traceparent"))
	}
	var got struct {
		Type    string `json:"type"`
		Subject string `json:"subject"`
		Time    string `json:"time"`
		Data    struct {
			EventID string                    `json:"eventId"`
			Seq     int64                     `json:"seq"`
			Seats   map[string]string         `json:"seats"`
			Zones   map[string]map[string]int `json:"zones"`
		} `json:"data"`
	}
	if err := json.Unmarshal(m.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != "ticketmesh.inventory.availability.changed.v1" || got.Subject != event || got.Time != "2027-01-10T15:04:07Z" {
		t.Errorf("envelope %+v", got)
	}
	if got.Data.Seq != 3 || got.Data.Seats["platea-A-1"] != "held" || got.Data.Zones["pista"]["available"] != 88 {
		t.Errorf("data %+v", got.Data)
	}
}

func TestForwardLogsAFailedPublishAndCarriesOn(t *testing.T) {
	var logs bytes.Buffer
	conn := &fakeConn{err: errors.New("nats: connection closed")}
	Forward(conn, slog.New(slog.NewJSONHandler(&logs, nil)), time.Now)(context.Background(), store.Change{EventID: event, Seq: 9})
	if !strings.Contains(logs.String(), `"seq":9`) || !strings.Contains(logs.String(), "connection closed") {
		t.Errorf("log: %s", logs.String())
	}
}

func TestNewIDIsAVersion4UUID(t *testing.T) {
	id := newID()
	if len(id) != 36 || id[14] != '4' || !strings.ContainsAny(id[19:20], "89ab") {
		t.Errorf("id %q", id)
	}
}
