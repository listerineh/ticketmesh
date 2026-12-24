package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// RefundLate is how long a refund may take before it is a problem (C26). One that failed is a
	// problem at once: nobody tries it again but a person.
	RefundLate = 10 * time.Minute
	// LetterAge is how long the DLQ stream keeps a message. A letter goes with it, as nothing is
	// left to send again.
	LetterAge = 14 * 24 * time.Hour
	// failedPaymentDays is how many days of refused payments the problems count, today included.
	failedPaymentDays = 7
)

// Kinds of problem.
const (
	RefundUnfinished = "refund_unfinished"
	DeadLetterKind   = "dead_letter"
)

var (
	// ErrAlreadyRetried: the dead letter was sent again before, or failed again since.
	ErrAlreadyRetried = errors.New("store: already retried")
	// ErrNotRetryable: the id is an unfinished refund's, which has no message to send.
	ErrNotRetryable = errors.New("store: not retryable")
)

// DeadLetter is a message a consumer gave up on.
type DeadLetter struct {
	ID string
	// Sequence and At are where and when the DLQ stream has it.
	Sequence uint64
	At       time.Time
	// MessageID, OrderID and EventID are "" when the message did not say.
	MessageID string
	Subject   string
	Consumer  string
	Error     string
	OrderID   string
	EventID   string
	// Retries is how many times it had been sent again before it failed this time.
	Retries int
}

// Cursor is where a page ends: the last item's time and id.
type Cursor struct {
	At time.Time
	ID string
}

func (c *Cursor) args() (at *time.Time, id *string) {
	if c == nil {
		return nil, nil
	}
	return &c.At, &c.ID
}

// Problem is a refund not finished or a dead letter; each kind leaves the other's fields empty.
type Problem struct {
	Kind    string
	ID      string
	At      time.Time
	OrderID *string
	EventID *string

	AmountCents int64
	Currency    string
	Cause       string

	Subject  string
	Consumer string
	Error    string
	Retries  int
}

// FailedPayments counts a day's refused payments by reason.
type FailedPayments struct {
	Day    string `json:"day"`
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// Problems is one page of what went wrong, and the refused payments of the last days.
type Problems struct {
	From, To string
	Failed   []FailedPayments
	Items    []Problem
	More     bool
}

// SaveDeadLetter keeps a dead letter, once however often it is read, and forgets those the
// stream has dropped.
func (s *Store) SaveDeadLetter(ctx context.Context, l DeadLetter) error {
	batch := &pgx.Batch{}
	batch.Queue(`
		INSERT INTO dead_letters (id, sequence, at, message_id, subject, consumer, error, order_id, event_id, retries)
		VALUES ($1, $2, $3, nullif($4, ''), $5, $6, $7, nullif($8, '')::uuid, nullif($9, '')::uuid, $10)
		ON CONFLICT (id) DO NOTHING`,
		l.ID, int64(l.Sequence), l.At, l.MessageID, l.Subject, l.Consumer, l.Error, l.OrderID, l.EventID, l.Retries)
	batch.Queue(`DELETE FROM dead_letters WHERE at <= $1`, l.At.Add(-LetterAge))
	return s.pool.SendBatch(ctx, batch).Close()
}

// Problems lists what an admin can act on at now, the newest first. A retry goes to every
// consumer of its subject, so one message may fail again for several: only the last letter of a
// message and consumer is listed.
func (s *Store) Problems(ctx context.Context, now time.Time, limit int, after *Cursor) (Problems, error) {
	out := Problems{Failed: []FailedPayments{}}
	err := s.snapshot(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT to_char(today - $2::int, 'YYYY-MM-DD'), to_char(today, 'YYYY-MM-DD')
			FROM (SELECT ($1::timestamptz AT TIME ZONE '`+TimeZone+`')::date AS today) t`,
			now, failedPaymentDays-1).Scan(&out.From, &out.To); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT to_char(refused.at AT TIME ZONE '`+TimeZone+`', 'YYYY-MM-DD') AS day, reason, count(*)
			FROM (SELECT at, reason FROM failed_payments UNION ALL SELECT at, reason FROM refused_attempts) refused
			WHERE at >= $1::date::timestamp AT TIME ZONE '`+TimeZone+`'
			  AND at < ($2::date + 1)::timestamp AT TIME ZONE '`+TimeZone+`'
			GROUP BY 1, 2 ORDER BY 1 DESC, 2`, day(out.From), day(out.To))
		if err != nil {
			return err
		}
		out.Failed, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (FailedPayments, error) {
			var f FailedPayments
			err := row.Scan(&f.Day, &f.Reason, &f.Count)
			return f, err
		})
		if err != nil {
			return err
		}

		at, id := after.args()
		rows, err = tx.Query(ctx, `
			SELECT p.kind, p.id::text, p.at, p.order_id::text, p.event_id::text, p.amount, p.currency, p.cause, p.subject, p.consumer, p.error, p.retries
			FROM (
				SELECT '`+RefundUnfinished+`' AS kind, order_id AS id, refund_asked_at AS at, order_id, event_id, total_cents AS amount, currency,
				       refund_cause AS cause, '' AS subject, '' AS consumer, '' AS error, 0 AS retries
				FROM orders WHERE (refunded_at IS NULL AND refund_asked_at <= $1)
				   OR (refund_asked_at IS NOT NULL AND refund_failed_at > coalesce(refund_made_at, '-infinity'))
				UNION ALL
				SELECT '`+DeadLetterKind+`', d.id, d.at, d.order_id, coalesce(d.event_id, o.event_id), 0, '', '', d.subject, d.consumer, d.error, d.retries
				FROM dead_letters d LEFT JOIN orders o ON o.order_id = d.order_id
				WHERE d.retried_at IS NULL AND d.at > $2 AND NOT EXISTS (
					SELECT 1 FROM dead_letters n
					WHERE n.message_id = d.message_id AND n.consumer = d.consumer AND n.sequence > d.sequence)
			) p
			WHERE $3::timestamptz IS NULL OR (p.at, p.id) < ($3, $4::uuid)
			ORDER BY p.at DESC, p.id DESC LIMIT $5`,
			now.Add(-RefundLate), now.Add(-LetterAge), at, id, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Problem, error) {
			var p Problem
			err := row.Scan(&p.Kind, &p.ID, &p.At, &p.OrderID, &p.EventID, &p.AmountCents, &p.Currency, &p.Cause, &p.Subject, &p.Consumer, &p.Error, &p.Retries)
			p.At = p.At.UTC()
			return p, err
		})
		return err
	})
	if len(out.Items) > limit {
		out.Items, out.More = out.Items[:limit], true
	}
	return out, err
}

func day(s string) time.Time {
	d, _ := time.Parse(time.DateOnly, s)
	return d
}

// Actor is the admin who acted.
type Actor struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// Retry is a row of the audit log: a dead letter an admin sent again.
type Retry struct {
	ID       string
	At       time.Time
	Actor    Actor
	LetterID string
	Subject  string
	Consumer string
	OrderID  *string
	EventID  *string
	Reason   string
}

const retryColumns = `id::text, at, actor_id, actor_email, letter_id::text, subject, consumer, order_id::text, event_id::text, reason`

func scanRetry(row pgx.CollectableRow) (Retry, error) {
	var r Retry
	err := row.Scan(&r.ID, &r.At, &r.Actor.ID, &r.Actor.Email, &r.LetterID, &r.Subject, &r.Consumer, &r.OrderID, &r.EventID, &r.Reason)
	r.At = r.At.UTC()
	return r, err
}

// Retry sends a dead letter again and writes its audit row, in one transaction. send runs last,
// before the commit: if it fails nothing is written, and if the commit fails the letter stays
// and may be sent twice, which is harmless, as each consumer applies a message once. Two retries
// at once take turns, and the second gets ErrAlreadyRetried.
func (s *Store) Retry(ctx context.Context, now time.Time, letterID string, by Actor, reason string, send func(context.Context, DeadLetter) error) (Retry, error) {
	var out Retry
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		l := DeadLetter{ID: letterID}
		var sequence int64
		var retried bool
		err := tx.QueryRow(ctx, `
			SELECT d.sequence, d.at, d.subject, d.consumer, d.retries, d.retried_at IS NOT NULL OR EXISTS (
				SELECT 1 FROM dead_letters n WHERE n.message_id = d.message_id AND n.consumer = d.consumer AND n.sequence > d.sequence)
			FROM dead_letters d WHERE d.id = $1 AND d.at > $2 FOR UPDATE OF d`, letterID, now.Add(-LetterAge)).
			Scan(&sequence, &l.At, &l.Subject, &l.Consumer, &l.Retries, &retried)
		if errors.Is(err, pgx.ErrNoRows) {
			var refund bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM orders WHERE order_id = $1 AND refund_asked_at IS NOT NULL)`, letterID).Scan(&refund); err != nil {
				return err
			}
			if refund {
				return ErrNotRetryable
			}
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if retried {
			return ErrAlreadyRetried
		}
		l.Sequence = uint64(sequence)
		if _, err := tx.Exec(ctx, `UPDATE dead_letters SET retried_at = now() WHERE id = $1`, letterID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			INSERT INTO retries (actor_id, actor_email, letter_id, subject, consumer, order_id, event_id, reason)
			SELECT $2::text, $3::text, d.id, d.subject, d.consumer, d.order_id, coalesce(d.event_id, o.event_id), $4::text
			FROM dead_letters d LEFT JOIN orders o ON o.order_id = d.order_id WHERE d.id = $1
			RETURNING `+retryColumns, letterID, by.ID, by.Email, reason)
		if err != nil {
			return err
		}
		if out, err = pgx.CollectExactlyOneRow(rows, scanRetry); err != nil {
			return err
		}
		return send(ctx, l)
	})
	return out, err
}

// Retries lists the audit log of retries, the newest first, and whether more follow.
func (s *Store) Retries(ctx context.Context, limit int, after *Cursor) ([]Retry, bool, error) {
	at, id := after.args()
	rows, err := s.pool.Query(ctx, `
		SELECT `+retryColumns+` FROM retries
		WHERE $1::timestamptz IS NULL OR (at, id) < ($1, $2::uuid)
		ORDER BY at DESC, id DESC LIMIT $3`, at, id, limit+1)
	if err != nil {
		return nil, false, err
	}
	out, err := pgx.CollectRows(rows, scanRetry)
	if len(out) > limit {
		return out[:limit], true, err
	}
	return out, false, err
}
