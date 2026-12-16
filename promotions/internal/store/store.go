// Package store keeps promotions state in PostgreSQL: the published events
// and their business, and the referral codes on them (C16, ADR 0013).
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

var (
	// ErrNotFound: the event is not a published event of the caller's
	// business, or the code is not one of its codes. One error for all, so a
	// business cannot learn that another's event or code exists.
	ErrNotFound = errors.New("store: not found")
	// ErrCodeTaken: another code with these characters exists, on any event.
	ErrCodeTaken = errors.New("store: code taken")
	// ErrUsed: an order used the code, so its discount no longer changes.
	ErrUsed = errors.New("store: referral used")
	// ErrTooManyCodes: the event already holds MaxCodesPerEvent codes.
	ErrTooManyCodes = errors.New("store: too many codes")
)

// MaxCodesPerEvent is the most codes an event holds (slice d, decision 3),
// so the results (C19) are one page.
const MaxCodesPerEvent = 100

// Discount is a code's discount: a fixed amount off each ticket, or a
// percentage of the order. Exactly one of the two values is set, by Kind.
type Discount struct {
	Kind        string // "fixed" or "percent"
	AmountCents int
	Percent     int
}

// Referral is one code.
type Referral struct {
	Code       string
	EventID    string
	Label      string
	Discount   *Discount // nil: the code only attributes
	MaxTickets *int      // nil: no cap
	Active     bool
	Used       bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Opt is a field of a merge patch: Set when the body named it, even as null.
type Opt[T any] struct {
	Set   bool
	Value T
}

// Patch changes some fields of a code.
type Patch struct {
	Label      Opt[string]
	Discount   Opt[*Discount]
	MaxTickets Opt[*int]
	Active     Opt[bool]
}

// Cursor is where a page of codes continues: after this code.
type Cursor struct {
	CreatedAt time.Time
	Code      string
}

type Store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies pending migrations once each, serialised across replicas
// by a transaction-level advisory lock.
func Migrate(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('promotions.migrations'))`); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return 0, err
	}
	applied := 0
	for _, name := range names {
		v, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return applied, fmt.Errorf("migration %s: bad version prefix", name)
		}
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, v).Scan(&done); err != nil {
			return applied, err
		}
		if done {
			continue
		}
		sql, _ := migrationFiles.ReadFile("migrations/" + name)
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return applied, fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, v); err != nil {
			return applied, err
		}
		applied++
	}
	return applied, tx.Commit(ctx)
}

// RecordPublished remembers that businessID owns the published eventID, its
// slug and its currency. The owner never changes once recorded: an event is
// published once, by one business. The slug and the currency are filled in on
// a redelivery, so an event recorded before they were kept gets them when its
// message is read again.
func (s *Store) RecordPublished(ctx context.Context, eventID, businessID, slug, currency string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO published_events (event_id, business_id, slug, currency) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (event_id) DO UPDATE SET slug = EXCLUDED.slug, currency = EXCLUDED.currency`,
		eventID, businessID, slug, currency)
	return err
}

const columns = `code, event_id::text, label, discount_kind, discount_amount_cents, discount_percent,
	max_tickets, active, used, created_at, updated_at`

func scan(row pgx.Row) (Referral, error) {
	var r Referral
	var kind *string
	var amount, percent, maxTickets *int32
	if err := row.Scan(&r.Code, &r.EventID, &r.Label, &kind, &amount, &percent, &maxTickets,
		&r.Active, &r.Used, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return r, err
	}
	if kind != nil {
		d := &Discount{Kind: *kind}
		if amount != nil {
			d.AmountCents = int(*amount)
		}
		if percent != nil {
			d.Percent = int(*percent)
		}
		r.Discount = d
	}
	if maxTickets != nil {
		n := int(*maxTickets)
		r.MaxTickets = &n
	}
	r.CreatedAt, r.UpdatedAt = r.CreatedAt.UTC(), r.UpdatedAt.UTC()
	return r, nil
}

// discountColumns spreads a discount over its three nullable columns.
func discountColumns(d *Discount) (kind *string, amount, percent *int) {
	if d == nil {
		return nil, nil, nil
	}
	k := d.Kind
	if d.Kind == "fixed" {
		a := d.AmountCents
		return &k, &a, nil
	}
	p := d.Percent
	return &k, nil, &p
}

// Create adds an active code to one of the business's published events.
// The event check comes first, so a taken code on an event that is not the
// caller's is still ErrNotFound. The event's row is locked while its codes
// are counted, so two creates racing for the last place cannot both pass
// MaxCodesPerEvent.
func (s *Store) Create(ctx context.Context, businessID string, r Referral, now time.Time) (Referral, error) {
	now = now.UTC().Truncate(time.Microsecond)
	kind, amount, percent := discountColumns(r.Discount)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Referral{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked string
	err = tx.QueryRow(ctx, `SELECT event_id::text FROM published_events WHERE event_id = $1 AND business_id = $2 FOR UPDATE`,
		r.EventID, businessID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return Referral{}, ErrNotFound
	}
	if err != nil {
		return Referral{}, err
	}
	var codes int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM referrals WHERE event_id = $1`, r.EventID).Scan(&codes); err != nil {
		return Referral{}, err
	}
	if codes >= MaxCodesPerEvent {
		return Referral{}, ErrTooManyCodes
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO referrals (code, event_id, label, discount_kind, discount_amount_cents, discount_percent,
			max_tickets, active, used, created_at, updated_at)
		SELECT $1, p.event_id, $3, $4, $5, $6, $7, true, false, $8, $8
		FROM published_events p WHERE p.event_id = $2 AND p.business_id = $9
		RETURNING `+columns,
		r.Code, r.EventID, r.Label, kind, amount, percent, r.MaxTickets, now, businessID)
	created, err := scan(row)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Referral{}, ErrNotFound
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		return Referral{}, ErrCodeTaken
	case err != nil:
		return Referral{}, err
	}
	return created, tx.Commit(ctx)
}

// Update applies a patch to one of the event's codes. A different discount
// on a used code is ErrUsed; the label, the cap and on or off always change.
func (s *Store) Update(ctx context.Context, businessID, eventID, code string, p Patch, now time.Time) (Referral, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Referral{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	r, err := scan(tx.QueryRow(ctx, `
		SELECT `+columns+` FROM referrals r
		WHERE r.code = $1 AND r.event_id = $2
		  AND EXISTS (SELECT 1 FROM published_events p WHERE p.event_id = r.event_id AND p.business_id = $3)
		FOR UPDATE`, code, eventID, businessID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Referral{}, ErrNotFound
	}
	if err != nil {
		return Referral{}, err
	}
	if p.Discount.Set && r.Used && !sameDiscount(p.Discount.Value, r.Discount) {
		return Referral{}, ErrUsed
	}
	if p.Label.Set {
		r.Label = p.Label.Value
	}
	if p.Discount.Set {
		r.Discount = p.Discount.Value
	}
	if p.MaxTickets.Set {
		r.MaxTickets = p.MaxTickets.Value
	}
	if p.Active.Set {
		r.Active = p.Active.Value
	}
	kind, amount, percent := discountColumns(r.Discount)
	updated, err := scan(tx.QueryRow(ctx, `
		UPDATE referrals SET label = $2, discount_kind = $3, discount_amount_cents = $4, discount_percent = $5,
			max_tickets = $6, active = $7, updated_at = $8
		WHERE code = $1
		RETURNING `+columns,
		code, r.Label, kind, amount, percent, r.MaxTickets, r.Active, now.UTC().Truncate(time.Microsecond)))
	if err != nil {
		return Referral{}, err
	}
	return updated, tx.Commit(ctx)
}

func sameDiscount(a, b *Discount) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// List returns up to limit of the event's codes after the cursor, the newest
// first, and whether more follow.
func (s *Store) List(ctx context.Context, businessID, eventID string, limit int, after *Cursor) ([]Referral, bool, error) {
	var owned bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM published_events WHERE event_id = $1 AND business_id = $2)`,
		eventID, businessID).Scan(&owned); err != nil {
		return nil, false, err
	}
	if !owned {
		return nil, false, ErrNotFound
	}
	var at *time.Time
	var code *string
	if after != nil {
		at, code = &after.CreatedAt, &after.Code
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+columns+` FROM referrals
		WHERE event_id = $1 AND ($2::timestamptz IS NULL OR (created_at, code) < ($2, $3::text))
		ORDER BY created_at DESC, code DESC
		LIMIT $4`, eventID, at, code, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]Referral, 0, limit)
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// Visit is where a code leads (C17), and whether this visit counted.
type Visit struct {
	Code      string
	Label     string
	Active    bool
	EventID   string
	EventSlug string
	Counted   bool
}

// Visit records a visit to code by visitorHash on now's UTC day, once per
// code, visitor and day, and never for a code that is off. ErrNotFound for
// an unknown code, or one whose event has no slug yet.
func (s *Store) Visit(ctx context.Context, code, visitorHash string, now time.Time) (Visit, error) {
	var v Visit
	var slug *string
	err := s.pool.QueryRow(ctx, `
		SELECT r.code, r.label, r.active, r.event_id::text, p.slug
		FROM referrals r JOIN published_events p USING (event_id)
		WHERE r.code = $1`, code).Scan(&v.Code, &v.Label, &v.Active, &v.EventID, &slug)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && slug == nil) {
		return Visit{}, ErrNotFound
	}
	if err != nil {
		return Visit{}, err
	}
	v.EventSlug = *slug
	if !v.Active {
		return v, nil
	}
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO referral_visits (code, day, visitor_hash) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		v.Code, now.UTC().Format(time.DateOnly), visitorHash)
	if err != nil {
		return Visit{}, err
	}
	v.Counted = tag.RowsAffected() == 1
	return v, nil
}

// Visits counts a code's visits so far (slice d's results read this).
func (s *Store) Visits(ctx context.Context, code string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM referral_visits WHERE code = $1`, code).Scan(&n)
	return n, err
}

// Terms is what a code gives an order (C18, phase 15 slice c).
type Terms struct {
	Code  string
	Label string
	// Discount is nil when the code gives none, or when CapReached.
	Discount *Discount
	// CapReached: the order's tickets do not all fit under what is left of
	// the code's cap, so it gets no discount (all or nothing, decision 4).
	CapReached bool
}

// termsFor applies the cap to a code's discount for an order of tickets,
// given the tickets already reserved on the code.
func termsFor(r Referral, reserved, tickets int) Terms {
	t := Terms{Code: r.Code, Label: r.Label, Discount: r.Discount}
	if r.Discount != nil && r.MaxTickets != nil && reserved+tickets > *r.MaxTickets {
		t.Discount, t.CapReached = nil, true
	}
	return t
}

// usable reads a code for an order on eventID: ErrNotFound when it is
// unknown, off, or another event's, so the order ignores it.
func usable(ctx context.Context, q pgx.Tx, code, eventID string, lock bool) (Referral, error) {
	sql := `SELECT ` + columns + ` FROM referrals WHERE code = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	r, err := scan(q.QueryRow(ctx, sql, code))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!r.Active || r.EventID != eventID)) {
		return Referral{}, ErrNotFound
	}
	return r, err
}

func reservedOn(ctx context.Context, q pgx.Tx, code string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT coalesce(sum(tickets), 0) FROM referral_redemptions WHERE code = $1`, code).Scan(&n)
	return n, err
}

// Quote is what code would give an order of tickets on eventID now,
// reserving nothing. ErrNotFound when the code does not apply.
func (s *Store) Quote(ctx context.Context, code, eventID string, tickets int) (Terms, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return Terms{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := usable(ctx, tx, code, eventID, false)
	if err != nil {
		return Terms{}, err
	}
	reserved, err := reservedOn(ctx, tx, code)
	if err != nil {
		return Terms{}, err
	}
	return termsFor(r, reserved, tickets), nil
}

// Redeem reserves an order's tickets against code's cap and returns what the
// code gives it, once per order: a repeat answers what the first reserved,
// even if the code was turned off since. The code's row is locked, so two
// orders racing for the last discounted tickets cannot both get them. A code
// with no discount reserves nothing; one whose cap cannot take the order
// answers CapReached and reserves nothing. The first reservation marks the
// code used, which freezes its discount (C16).
func (s *Store) Redeem(ctx context.Context, orderID, code, eventID string, tickets int, now time.Time) (Terms, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Terms{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var before int
	err = tx.QueryRow(ctx, `SELECT tickets FROM referral_redemptions WHERE order_id = $1 AND code = $2`, orderID, code).Scan(&before)
	if err == nil {
		r, err := scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM referrals WHERE code = $1`, code))
		if err != nil {
			return Terms{}, err
		}
		return Terms{Code: r.Code, Label: r.Label, Discount: r.Discount}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Terms{}, err
	}

	r, err := usable(ctx, tx, code, eventID, true)
	if err != nil {
		return Terms{}, err
	}
	reserved, err := reservedOn(ctx, tx, code)
	if err != nil {
		return Terms{}, err
	}
	t := termsFor(r, reserved, tickets)
	if t.Discount == nil {
		return t, nil
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO referral_redemptions (order_id, code, tickets, created_at) VALUES ($1, $2, $3, $4)`,
		orderID, code, tickets, now); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			// The order reserved on another code: one code per order.
			return Terms{}, ErrNotFound
		}
		return Terms{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE referrals SET used = true WHERE code = $1 AND NOT used`, code); err != nil {
		return Terms{}, err
	}
	return t, tx.Commit(ctx)
}

// Release gives an order's reserved tickets back to its code's cap, when the
// order is cancelled or expires. Releasing twice, or an order that reserved
// nothing, is harmless.
func (s *Store) Release(ctx context.Context, orderID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM referral_redemptions WHERE order_id = $1`, orderID)
	return err
}

// Redeemed counts the tickets reserved on a code (tests and slice d read this).
func (s *Store) Redeemed(ctx context.Context, code string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT coalesce(sum(tickets), 0) FROM referral_redemptions WHERE code = $1`, code).Scan(&n)
	return n, err
}

// CountPaid records a paid order that carried code (C19, decision 1): its
// tickets and the discount it was given. Once per order: a redelivered
// orders.order.paid changes nothing. A code promotions does not know (it
// cannot happen: orders only takes codes promotions answered) is ErrNotFound.
func (s *Store) CountPaid(ctx context.Context, orderID, code string, tickets int, discountCents int64, paidAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO referral_orders (order_id, code, tickets, discount_cents, paid_at)
		 VALUES ($1, $2, $3, $4, $5) ON CONFLICT (order_id) DO NOTHING`,
		orderID, code, tickets, discountCents, paidAt.UTC())
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return ErrNotFound
	}
	return err
}

// Counts are a code's results, or their total.
type Counts struct {
	Visits        int
	PaidOrders    int
	Tickets       int
	DiscountCents int64
}

// Result is one code's results.
type Result struct {
	Code   string
	Label  string
	Active bool
	Counts
}

// Results are an event's results per code (C19).
type Results struct {
	EventID  string
	Currency string
	Items    []Result
	Total    Counts
}

// Results reads every code of one of the business's published events, on and
// off, the newest first, with its visits, paid orders, tickets and discount,
// and their total. ErrNotFound for another business's event, an event that is
// not published, or one recorded before currencies were kept.
func (s *Store) Results(ctx context.Context, businessID, eventID string) (Results, error) {
	out := Results{EventID: eventID, Items: []Result{}}
	var currency *string
	err := s.pool.QueryRow(ctx,
		`SELECT currency FROM published_events WHERE event_id = $1 AND business_id = $2`,
		eventID, businessID).Scan(&currency)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && currency == nil) {
		return Results{}, ErrNotFound
	}
	if err != nil {
		return Results{}, err
	}
	out.Currency = *currency
	rows, err := s.pool.Query(ctx, `
		SELECT r.code, r.label, r.active,
			(SELECT count(*) FROM referral_visits v WHERE v.code = r.code),
			count(o.order_id), coalesce(sum(o.tickets), 0), coalesce(sum(o.discount_cents), 0)
		FROM referrals r LEFT JOIN referral_orders o ON o.code = r.code
		WHERE r.event_id = $1
		GROUP BY r.code
		ORDER BY r.created_at DESC, r.code DESC`, eventID)
	if err != nil {
		return Results{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var it Result
		if err := rows.Scan(&it.Code, &it.Label, &it.Active, &it.Visits, &it.PaidOrders, &it.Tickets, &it.DiscountCents); err != nil {
			return Results{}, err
		}
		out.Items = append(out.Items, it)
		out.Total.Visits += it.Visits
		out.Total.PaidOrders += it.PaidOrders
		out.Total.Tickets += it.Tickets
		out.Total.DiscountCents += it.DiscountCents
	}
	return out, rows.Err()
}
