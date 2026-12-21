// Package pubsub delivers Pub/Sub push messages to the consumer's Processor,
// for Cloud Run, where inventory runs without NATS (ADR 0009).
//
// Pub/Sub POSTs each message to /internal/pubsub/{subscription}; the
// sidecar's "google" rule admits only the push service account and sets
// X-User-Id. The answer tells Pub/Sub what to do:
//
//	204 processed   503 transient (retry with backoff)   422 poison (retried,
//	then parked by the subscription's dead-letter policy)
//
// Cloud Scheduler calls /internal/tick for what used to be a background loop.
package pubsub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/listerineh/ticketmesh/inventory/internal/consumer"
)

// Pushed is one delivered message.
type Pushed struct {
	Subject    string
	Data       []byte
	Attempt    int
	MessageID  string
	Attributes map[string]string
}

// ErrBadPush: the body is not a Pub/Sub push envelope.
var ErrBadPush = errors.New("pubsub: not a push envelope")

// Parse reads {"message": {"data", "attributes", "messageId"}, "deliveryAttempt"}.
func Parse(body []byte) (Pushed, error) {
	var env struct {
		Message *struct {
			Data       string            `json:"data"`
			Attributes map[string]string `json:"attributes"`
			MessageID  string            `json:"messageId"`
		} `json:"message"`
		DeliveryAttempt int `json:"deliveryAttempt"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Message == nil {
		return Pushed{}, ErrBadPush
	}
	subject := env.Message.Attributes["subject"]
	if subject == "" {
		return Pushed{}, ErrBadPush
	}
	data, err := base64.StdEncoding.DecodeString(env.Message.Data)
	if err != nil {
		return Pushed{}, ErrBadPush
	}
	attempt := env.DeliveryAttempt
	if attempt < 1 {
		attempt = 1
	}
	return Pushed{Subject: subject, Data: data, Attempt: attempt, MessageID: env.Message.MessageID, Attributes: env.Message.Attributes}, nil
}

// Status maps a processing outcome to what Pub/Sub understands.
func Status(o consumer.Outcome) int {
	switch o {
	case consumer.Ack:
		return http.StatusNoContent
	case consumer.Poison:
		return http.StatusUnprocessableEntity
	default:
		return http.StatusServiceUnavailable
	}
}

func fromGoogle(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("X-User-Id"), "google:")
}

var tracer = otel.Tracer("inventory-pubsub")

// Process is consumer.Processor.Process.
type Process func(ctx context.Context, body []byte) consumer.Result

// PushHandler serves POST /internal/pubsub/{subscription} for messages on
// one of subjects (anything else is poison: a misrouted subscription).
func PushHandler(subjects []string, process Process, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromGoogle(r) {
			http.Error(w, `{"error":{"code":"unauthorized","message":"push only"}}`, http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		p, err := Parse(body)
		if err != nil || !slices.Contains(subjects, p.Subject) {
			logger.ErrorContext(r.Context(), "bad push", "subscription", r.PathValue("subscription"), "err", err, "subject", p.Subject)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.MapCarrier(p.Attributes))
		ctx, span := tracer.Start(ctx, p.Subject+" process", trace.WithSpanKind(trace.SpanKindConsumer),
			trace.WithAttributes(attribute.String("messaging.system", "gcp_pubsub"), attribute.String("messaging.destination.name", p.Subject),
				attribute.Int("messaging.gcp_pubsub.delivery_attempt", p.Attempt)))
		defer span.End()

		res := process(ctx, p.Data)
		log := logger.With("subscription", r.PathValue("subscription"), "message_id", res.MessageID, "attempt", p.Attempt)
		switch res.Outcome {
		case consumer.Ack:
			if res.Duplicate {
				log.InfoContext(ctx, "duplicate delivery ignored")
			} else {
				log.InfoContext(ctx, "message applied")
			}
		case consumer.Retry:
			span.RecordError(res.Err)
			log.WarnContext(ctx, "transient failure, Pub/Sub will retry", "err", res.Err)
		default:
			span.RecordError(res.Err)
			log.ErrorContext(ctx, "poison message, the dead-letter policy will park it", "err", res.Err)
		}
		w.WriteHeader(Status(res.Outcome))
	}
}

// TickHandler serves POST /internal/tick.
func TickHandler(tick func(ctx context.Context) (map[string]int, error), logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !fromGoogle(r) {
			http.Error(w, `{"error":{"code":"unauthorized","message":"scheduler only"}}`, http.StatusUnauthorized)
			return
		}
		done, err := tick(r.Context())
		if err != nil {
			logger.WarnContext(r.Context(), "tick failed", "err", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		logger.InfoContext(r.Context(), "tick", "done", done)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(done)
	}
}
