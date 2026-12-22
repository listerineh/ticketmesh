package consumer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/listerineh/ticketmesh/reporting/internal/events"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
)

const (
	dlqDurable = "reporting-dead-letters"
	dlqPrefix  = "dlq."

	errorHeader    = "Ticketmesh-Error"
	originalHeader = "Ticketmesh-Original-Subject"
	// retriesHeader counts how often a message was sent again. Every consumer copies a message's
	// headers to its dead letter, so a letter that fails again brings it back.
	retriesHeader = "Ticketmesh-Retries"
)

// LetterStore is what DeadLetters needs from the store.
type LetterStore interface {
	SaveDeadLetter(ctx context.Context, l store.DeadLetter) error
}

// DeadLetters reads what every consumer gave up on, from the DLQ stream, and sends one again
// when an admin asks (C26).
type DeadLetters struct {
	JS     jetstream.JetStream
	Store  LetterStore
	Logger *slog.Logger

	running atomic.Bool
}

// Running reports whether the consumer is attached (for readiness).
func (d *DeadLetters) Running() bool { return d.running.Load() }

// Run blocks until ctx ends. A letter that cannot be saved is tried again without limit: there is
// no dead-letter stream for dead letters.
func (d *DeadLetters) Run(ctx context.Context) error {
	if err := ensureDLQ(ctx, d.JS); err != nil {
		return err
	}
	cons, err := d.JS.CreateOrUpdateConsumer(ctx, DLQStream, jetstream.ConsumerConfig{
		Durable:       dlqDurable,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxDeliver:    -1,
		MaxAckPending: 64,
		DeliverPolicy: jetstream.DeliverAllPolicy,
	})
	if err != nil {
		return fmt.Errorf("consumer: %w", err)
	}
	cc, err := cons.Consume(func(msg jetstream.Msg) { d.handle(context.WithoutCancel(ctx), msg) }, jetstream.PullMaxMessages(16))
	if err != nil {
		return fmt.Errorf("consume: %w", err)
	}
	d.running.Store(true)
	d.Logger.Info("consuming", "stream", DLQStream, "durable", dlqDurable)

	<-ctx.Done()
	d.running.Store(false)
	cc.Drain()
	select {
	case <-cc.Closed():
	case <-time.After(10 * time.Second):
		d.Logger.Warn("consumer drain timed out", "durable", dlqDurable)
	}
	return nil
}

func (d *DeadLetters) handle(ctx context.Context, msg jetstream.Msg) {
	md, err := msg.Metadata()
	if err != nil {
		d.Logger.ErrorContext(ctx, "dead letter without metadata", "err", err)
		_ = msg.Nak()
		return
	}
	l, ok := letterOf(msg.Subject(), msg.Headers(), msg.Data(), md.Sequence.Stream, md.Timestamp)
	if !ok {
		d.Logger.ErrorContext(ctx, "a subject no consumer writes", "subject", msg.Subject())
		_ = msg.Term()
		return
	}
	if err := d.Store.SaveDeadLetter(ctx, l); err != nil {
		delay := Backoff[min(int(md.NumDelivered)-1, len(Backoff)-1)]
		d.Logger.WarnContext(ctx, "dead letter not saved, will retry", "err", err, "in", delay.String())
		_ = msg.NakWithDelay(delay)
		return
	}
	d.Logger.InfoContext(ctx, "dead letter kept", "letter", l.ID, "subject", l.Subject, "consumer", l.Consumer)
	_ = msg.Ack()
}

// letterOf reads a message of the DLQ stream, `dlq.<durable>.<original subject>`. Its body may be
// anything, as that may be why it is here.
func letterOf(subject string, h nats.Header, body []byte, sequence uint64, at time.Time) (store.DeadLetter, bool) {
	rest, ok := strings.CutPrefix(subject, dlqPrefix)
	consumer, original, found := strings.Cut(rest, ".")
	if !ok || !found || consumer == "" || original == "" {
		return store.DeadLetter{}, false
	}
	at = at.UTC().Truncate(time.Microsecond) // what Postgres keeps
	retries, err := strconv.Atoi(h.Get(retriesHeader))
	if err != nil || retries < 0 {
		retries = 0
	}
	l := store.DeadLetter{
		ID: letterID(sequence, at), Sequence: sequence, At: at,
		Subject: original, Consumer: consumer, Retries: retries,
		// A header cut at 512 bytes may end inside a character, and Postgres takes no NUL.
		Error: strings.ReplaceAll(strings.ToValidUTF8(h.Get(errorHeader), ""), "\x00", ""),
	}
	l.MessageID, l.OrderID, l.EventID = events.Peek(body)
	return l, true
}

// letterID is a UUID (version 8) of a message's place in the stream. The time is part of it, so a
// stream made anew does not repeat the ids of the old one.
func letterID(sequence uint64, at time.Time) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], sequence)
	binary.BigEndian.PutUint64(b[8:], uint64(at.UnixMicro()))
	id := sha256.Sum256(b[:])
	id[6], id[8] = id[6]&0x0f|0x80, id[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

// Resend publishes a dead letter to its own subject again, as it was. Every consumer of the
// subject gets it, and those that had applied it ignore it by its id. store.ErrNotFound when the
// stream no longer has it.
func (d *DeadLetters) Resend(ctx context.Context, l store.DeadLetter) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stream, err := d.JS.Stream(ctx, DLQStream)
	if err != nil {
		return fmt.Errorf("dlq stream: %w", err)
	}
	msg, err := stream.GetMsg(ctx, l.Sequence)
	if errors.Is(err, jetstream.ErrMsgNotFound) || (err == nil && letterID(msg.Sequence, msg.Time.UTC().Truncate(time.Microsecond)) != l.ID) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("dead letter %s: %w", l.ID, err)
	}
	if _, err := d.JS.PublishMsg(ctx, again(msg, l)); err != nil {
		return fmt.Errorf("resend %s: %w", l.ID, err)
	}
	return nil
}

func again(msg *jetstream.RawStreamMsg, l store.DeadLetter) *nats.Msg {
	h := nats.Header{}
	for k, v := range msg.Header {
		h[k] = v
	}
	h.Del(errorHeader)
	h.Del(originalHeader)
	h.Set(retriesHeader, strconv.Itoa(l.Retries+1))
	// If the commit after this fails and the admin tries again at once, the stream takes it once.
	h.Set(nats.MsgIdHdr, "retry-"+l.ID)
	return &nats.Msg{Subject: l.Subject, Data: msg.Data, Header: h}
}
