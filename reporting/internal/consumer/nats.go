package consumer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
)

const (
	CatalogStream  = "CATALOG"  // owned by the catalog (producer)
	OrdersStream   = "ORDERS"   // owned by orders (producer)
	PaymentsStream = "PAYMENTS" // owned by payments (producer)
	DLQStream      = "DLQ"      // owned by consumers
	MaxDeliver     = 5
)

// Source is one durable on one stream: what a Runner reads, from the stream's start. A stream
// holds a message for 7 days, so a first start counts those (ADR 0015, decision 3).
type Source struct {
	Stream   string
	Durable  string
	Subjects []string
}

// Sources is every message the reports count.
var Sources = []Source{
	{CatalogStream, "reporting-catalog", []string{events.PublishedSubject}},
	{OrdersStream, "reporting-orders", []string{events.PaidSubject, events.RefundedSubject, events.RefundRequestedSubject}},
	{PaymentsStream, "reporting-payments", []string{events.PaymentFailedSubject, events.PaymentRefundedSubject, events.RefundFailedSubject, events.AttemptRefusedSubject}},
}

// Handler processes one message's bytes.
type Handler interface {
	Process(ctx context.Context, body []byte) Result
}

// Backoff between redeliveries after a transient failure. The fifth failed
// attempt goes to the dead-letter subject.
var Backoff = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}

// Runner connects a Handler to a JetStream durable pull consumer.
type Runner struct {
	JS        jetstream.JetStream
	Source    Source
	Processor Handler
	Logger    *slog.Logger

	running  atomic.Bool
	messages metric.Int64Counter
}

// Running reports whether the consumer is attached (for readiness).
func (r *Runner) Running() bool { return r.running.Load() }

// Run blocks until ctx ends, then drains in-flight messages and returns.
func (r *Runner) Run(ctx context.Context) error {
	src := r.Source
	r.messages, _ = otel.Meter("reporting-consumer").Int64Counter("reporting.messages",
		metric.WithDescription("messages handled, by stream and outcome"))

	if err := ensureDLQ(ctx, r.JS); err != nil {
		return err
	}

	// The producer creates the stream; wait for it instead of racing it.
	for {
		if _, err := r.JS.Stream(ctx, src.Stream); err == nil {
			break
		} else if !errors.Is(err, jetstream.ErrStreamNotFound) {
			r.Logger.Warn("waiting for stream", "stream", src.Stream, "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}

	cons, err := r.JS.CreateOrUpdateConsumer(ctx, src.Stream, jetstream.ConsumerConfig{
		Durable:        src.Durable,
		FilterSubjects: src.Subjects,
		AckPolicy:      jetstream.AckExplicitPolicy,
		AckWait:        30 * time.Second,
		MaxDeliver:     MaxDeliver,
		MaxAckPending:  64,
		DeliverPolicy:  jetstream.DeliverAllPolicy,
	})
	if err != nil {
		return fmt.Errorf("consumer: %w", err)
	}

	cc, err := cons.Consume(func(msg jetstream.Msg) { r.handle(ctx, msg) }, jetstream.PullMaxMessages(16))
	if err != nil {
		return fmt.Errorf("consume: %w", err)
	}
	r.running.Store(true)
	r.Logger.Info("consuming", "stream", src.Stream, "durable", src.Durable, "subjects", src.Subjects)

	<-ctx.Done()
	r.running.Store(false)
	cc.Drain() // stop pulling, let in-flight handlers finish
	select {
	case <-cc.Closed():
	case <-time.After(10 * time.Second):
		r.Logger.Warn("consumer drain timed out")
	}
	r.Logger.Info("consumer stopped")
	return nil
}

// ensureDLQ creates the dead-letter stream, which every consumer declares alike.
func ensureDLQ(ctx context.Context, js jetstream.JetStream) error {
	if _, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: DLQStream, Subjects: []string{dlqPrefix + ">"}, Storage: jetstream.FileStorage, MaxAge: store.LetterAge,
	}); err != nil {
		return fmt.Errorf("dlq stream: %w", err)
	}
	return nil
}

var tracer = otel.Tracer("reporting-consumer")

func (r *Runner) handle(parent context.Context, msg jetstream.Msg) {
	// Continue the producer's trace: request -> relay -> here.
	ctx := otel.GetTextMapPropagator().Extract(context.WithoutCancel(parent), headerCarrier(msg.Headers()))
	ctx, span := tracer.Start(ctx, msg.Subject()+" process", trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(attribute.String("messaging.system", "nats"), attribute.String("messaging.destination.name", msg.Subject())))
	defer span.End()

	md, _ := msg.Metadata()
	delivered := uint64(1)
	if md != nil {
		delivered = md.NumDelivered
	}
	span.SetAttributes(attribute.Int64("messaging.nats.delivered", int64(delivered)))

	res := r.Processor.Process(ctx, msg.Data())
	span.SetAttributes(attribute.String("messaging.message.id", res.MessageID), attribute.String("ticketmesh.outcome", res.Outcome.String()), attribute.Bool("ticketmesh.duplicate", res.Duplicate))
	log := r.Logger.With("message_id", res.MessageID, "delivered", delivered)

	outcome := res.Outcome
	if outcome == Retry && delivered >= MaxDeliver {
		outcome = Poison // retries exhausted
	}
	if r.messages != nil {
		r.messages.Add(ctx, 1, metric.WithAttributes(attribute.String("stream", r.Source.Stream), attribute.String("outcome", outcome.String()), attribute.Bool("duplicate", res.Duplicate)))
	}

	switch outcome {
	case Ack:
		if res.Duplicate {
			log.InfoContext(ctx, "duplicate delivery ignored")
		} else {
			log.InfoContext(ctx, "message handled")
		}
		_ = msg.Ack()
	case Retry:
		span.RecordError(res.Err)
		d := Backoff[min(int(delivered)-1, len(Backoff)-1)]
		log.WarnContext(ctx, "transient failure, will retry", "err", res.Err, "in", d.String())
		_ = msg.NakWithDelay(d)
	case Poison:
		span.RecordError(res.Err)
		span.SetStatus(codes.Error, "dead-lettered")
		if err := r.deadLetter(ctx, msg, res); err != nil {
			// Could not park it: leave it for redelivery rather than lose it.
			log.ErrorContext(ctx, "dead-letter publish failed", "err", err)
			_ = msg.NakWithDelay(Backoff[len(Backoff)-1])
			return
		}
		log.ErrorContext(ctx, "message dead-lettered", "err", res.Err)
		_ = msg.Term()
	}
}

func (r *Runner) deadLetter(ctx context.Context, msg jetstream.Msg, res Result) error {
	h := nats.Header{}
	for k, v := range msg.Headers() {
		h[k] = v
	}
	h.Set(errorHeader, truncate(fmt.Sprint(res.Err), 512))
	h.Set(originalHeader, msg.Subject())
	h.Del(nats.MsgIdHdr)
	_, err := r.JS.PublishMsg(ctx, &nats.Msg{Subject: dlqPrefix + r.Source.Durable + "." + msg.Subject(), Data: msg.Data(), Header: h})
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// headerCarrier adapts NATS headers to OpenTelemetry. NATS header names are
// case-sensitive, unlike HTTP, and the Node producer writes "traceparent"
// lowercase, so lookups ignore case.
type headerCarrier nats.Header

func (c headerCarrier) Get(key string) string {
	for k, v := range c {
		if strings.EqualFold(k, key) && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

func (c headerCarrier) Set(key, value string) { nats.Header(c).Set(key, value) }

func (c headerCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}
