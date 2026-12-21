package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Hold errors. The API maps them to status codes.
var (
	ErrSeatsUnavailable = errors.New("store: seats unavailable")
	ErrIdempotencyReuse = errors.New("store: idempotency key reused for a different request")
	ErrHoldNotFound     = errors.New("store: hold not found")
	ErrHoldNotActive    = errors.New("store: hold is not active")
	ErrHoldExpired      = errors.New("store: hold expired")
	ErrZoneUnavailable  = errors.New("store: not enough places in a zone")
	ErrLimitExceeded    = errors.New("store: over the event's purchase limit")
	ErrOnePerAccount    = errors.New("store: the buyer already holds or bought this event's one ticket")
)

// LimitExceededError says which limit a hold went over.
type LimitExceededError struct{ Limit Limits }

func (e *LimitExceededError) Error() string { return ErrLimitExceeded.Error() }

func (e *LimitExceededError) Unwrap() error { return ErrLimitExceeded }

// checkLimit refuses a hold of more tickets than the event allows.
func checkLimit(r HoldRequest, maxPerOrder *int, onePerAccount bool) error {
	tickets := len(r.SeatIDs)
	for _, z := range r.Zones {
		tickets += z.Quantity
	}
	switch {
	case onePerAccount && tickets > 1:
		yes := true
		return &LimitExceededError{Limit: Limits{OnePerAccount: &yes}}
	case maxPerOrder != nil && tickets > *maxPerOrder:
		return &LimitExceededError{Limit: Limits{MaxPerOrder: maxPerOrder}}
	}
	return nil
}

// ZoneShort is a standing zone that had fewer places left than asked for.
type ZoneShort struct {
	ZoneID    string `json:"zoneId"`
	Available int    `json:"available"`
}

// ZoneUnavailableError lists the zones a hold could not take its places from.
type ZoneUnavailableError struct{ Zones []ZoneShort }

func (e *ZoneUnavailableError) Error() string {
	ids := make([]string, len(e.Zones))
	for i, z := range e.Zones {
		ids[i] = z.ZoneID
	}
	return "places unavailable in zones: " + strings.Join(ids, ", ")
}

func (e *ZoneUnavailableError) Unwrap() error { return ErrZoneUnavailable }

// UnavailableError lists the seats that could not be held.
type UnavailableError struct{ Seats []string }

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("seats unavailable: %s", strings.Join(e.Seats, ", "))
}

func (e *UnavailableError) Unwrap() error { return ErrSeatsUnavailable }

// HoldRequest asks for seats, places in standing zones, or both, on one event.
type HoldRequest struct {
	EventID        string
	BuyerID        string
	SeatIDs        []string
	Zones          []ZoneRequest
	IdempotencyKey string
	TTL            time.Duration
}

// ZoneRequest is a quantity of places in one standing zone.
type ZoneRequest struct {
	ZoneID   string `json:"zoneId"`
	Quantity int    `json:"quantity"`
}

// Hold is a reservation. Status is computed at read time: a "held" hold past
// its expiry is reported as "expired" even before the sweeper runs.
type Hold struct {
	ID         string     `json:"holdId"`
	EventID    string     `json:"eventId"`
	BuyerID    string     `json:"-"`
	SeatIDs    []string   `json:"seatIds"`
	Status     string     `json:"status"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	Seats      []HeldSeat `json:"seats"`
	Zones      []HeldZone `json:"zones"`
	Currency   string     `json:"currency"`
	TotalCents int64      `json:"totalCents"`
}

// HeldSeat is one seat of a hold with its price.
type HeldSeat struct {
	ID         string `json:"seatId"`
	PriceCents int64  `json:"priceCents"`
}

// HeldZone is the places a hold took in one standing zone, at the zone's price.
type HeldZone struct {
	ZoneID     string `json:"zoneId"`
	Quantity   int    `json:"quantity"`
	PriceCents int64  `json:"priceCents"`
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// fillPricing adds each seat's price, the event currency and the total.
// Seat prices never change after materialisation, so this is safe to read
// outside the hold's transaction.
func fillPricing(ctx context.Context, q querier, h *Hold) error {
	if err := q.QueryRow(ctx, `SELECT currency FROM event_inventory WHERE event_id = $1`, h.EventID).Scan(&h.Currency); err != nil {
		return err
	}
	rows, err := q.Query(ctx,
		`SELECT seat_id, price_cents FROM seats WHERE event_id = $1 AND seat_id = ANY($2) ORDER BY seat_id`, h.EventID, h.SeatIDs)
	if err != nil {
		return err
	}
	h.Seats, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (HeldSeat, error) {
		var hs HeldSeat
		err := r.Scan(&hs.ID, &hs.PriceCents)
		return hs, err
	})
	if err != nil {
		return err
	}
	zrows, err := q.Query(ctx,
		`SELECT zone_id, quantity, price_cents FROM hold_zones WHERE hold_id = $1 ORDER BY zone_id`, h.ID)
	if err != nil {
		return err
	}
	h.Zones, err = pgx.CollectRows(zrows, func(r pgx.CollectableRow) (HeldZone, error) {
		var hz HeldZone
		err := r.Scan(&hz.ZoneID, &hz.Quantity, &hz.PriceCents)
		return hz, err
	})
	if err != nil {
		return err
	}
	if h.Seats == nil {
		h.Seats = []HeldSeat{}
	}
	if h.Zones == nil {
		h.Zones = []HeldZone{}
	}
	h.TotalCents = 0
	for _, hs := range h.Seats {
		h.TotalCents += hs.PriceCents
	}
	for _, hz := range h.Zones {
		h.TotalCents += hz.PriceCents * int64(hz.Quantity)
	}
	return nil
}

func requestHash(r HoldRequest) string {
	ids := slices.Clone(r.SeatIDs)
	slices.Sort(ids)
	key := r.EventID + "|" + strings.Join(ids, ",")
	// Seat-only requests keep the hash they had before zones existed.
	if len(r.Zones) > 0 {
		zs := make([]string, len(r.Zones))
		for i, z := range sortedZones(r.Zones) {
			zs[i] = fmt.Sprintf("%s:%d", z.ZoneID, z.Quantity)
		}
		key += "|" + strings.Join(zs, ",")
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// sortedZones orders zones by id: one global lock order, so two holds on the
// same zones never deadlock.
func sortedZones(zs []ZoneRequest) []ZoneRequest {
	out := slices.Clone(zs)
	slices.SortFunc(out, func(a, b ZoneRequest) int { return strings.Compare(a.ZoneID, b.ZoneID) })
	return out
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// PlaceHold reserves every requested seat and place, or none. replayed is true when the
// same buyer already made this request with this idempotency key: the
// original hold is returned and no seat changes. The event's purchase limit
// is checked first: ErrLimitExceeded, or ErrOnePerAccount while the buyer
// has an active or confirmed hold on a one-per-account event.
func (s *Store) PlaceHold(ctx context.Context, r HoldRequest, now time.Time) (Hold, bool, error) {
	h, replayed, err := s.placeHold(ctx, r, now)
	if errors.Is(err, ErrOnePerAccount) {
		// The hold in the way may have lapsed without being swept yet: expire
		// it now and try once more, so the buyer need not wait for the sweep.
		n, xerr := s.expireLapsedOnePerAccount(ctx, r.EventID, r.BuyerID, now)
		if xerr != nil {
			return Hold{}, false, xerr
		}
		if n > 0 {
			return s.placeHold(ctx, r, now)
		}
	}
	return h, replayed, err
}

func (s *Store) placeHold(ctx context.Context, r HoldRequest, now time.Time) (h Hold, replayed bool, err error) {
	hash := requestHash(r)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Hold{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var maxPerOrder *int
	var onePerAccount, onSale bool
	err = tx.QueryRow(ctx, `SELECT max_per_order, one_per_account, on_sale FROM event_inventory WHERE event_id = $1`, r.EventID).
		Scan(&maxPerOrder, &onePerAccount, &onSale)
	// An event taken off sale (C22) answers as one without inventory: 404, as C2 does.
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !onSale) {
		return Hold{}, false, ErrNotFound
	}
	if err != nil {
		return Hold{}, false, err
	}
	if err := checkLimit(r, maxPerOrder, onePerAccount); err != nil {
		return Hold{}, false, err
	}

	seatIDs := r.SeatIDs
	if seatIDs == nil {
		seatIDs = []string{}
	}
	h = Hold{ID: newUUID(), EventID: r.EventID, BuyerID: r.BuyerID, SeatIDs: seatIDs, Status: "held", ExpiresAt: now.Add(r.TTL)}
	// Claim the idempotency key first. A concurrent retry with the same key
	// blocks here until we commit or roll back. On a one-per-account event a
	// second hold by the same buyer (another key) blocks on the
	// holds_one_per_account index the same way, then fails.
	tag, err := tx.Exec(ctx,
		`INSERT INTO holds (id, event_id, buyer_id, seat_ids, status, expires_at, created_at, idempotency_key, request_hash, one_per_account)
		 VALUES ($1, $2, $3, $4, 'held', $5, $6, $7, $8, $9)
		 ON CONFLICT (buyer_id, idempotency_key) DO NOTHING`,
		h.ID, h.EventID, h.BuyerID, h.SeatIDs, h.ExpiresAt, now, r.IdempotencyKey, hash, onePerAccount)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "holds_one_per_account" {
		return Hold{}, false, ErrOnePerAccount
	}
	if err != nil {
		return Hold{}, false, err
	}
	if tag.RowsAffected() == 0 {
		prev, prevHash, err := s.holdByKey(ctx, tx, r.BuyerID, r.IdempotencyKey, now)
		if err != nil {
			return Hold{}, false, err
		}
		if prevHash != hash {
			return Hold{}, false, ErrIdempotencyReuse
		}
		if err := fillPricing(ctx, tx, &prev); err != nil {
			return Hold{}, false, err
		}
		return prev, true, tx.Commit(ctx)
	}

	// Lock the requested seats in one global order (seat_id). Two buyers
	// asking for {1,2} and {2,1} would otherwise lock rows in opposite
	// orders and deadlock; with a fixed order the second one simply waits.
	if _, err := tx.Exec(ctx,
		`SELECT 1 FROM seats WHERE event_id = $1 AND seat_id = ANY($2) ORDER BY seat_id FOR UPDATE`,
		r.EventID, r.SeatIDs); err != nil {
		return Hold{}, false, err
	}

	// The guarantee is this statement: only seats that are available (or
	// whose hold has lapsed) are taken. Rows are already locked by us, so
	// what it sees cannot change before commit.
	rows, err := tx.Query(ctx,
		`UPDATE seats SET status = 'held', hold_id = $1, held_until = $2
		 WHERE event_id = $3 AND seat_id = ANY($4)
		   AND (status = 'available' OR (status = 'held' AND held_until < $5))
		 RETURNING seat_id`,
		h.ID, h.ExpiresAt, r.EventID, r.SeatIDs, now)
	if err != nil {
		return Hold{}, false, err
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return Hold{}, false, err
	}
	cs := newChanges()
	for _, id := range got {
		cs.seat(r.EventID, id, "held")
	}
	if len(got) != len(r.SeatIDs) {
		var missing []string
		for _, id := range r.SeatIDs {
			if !slices.Contains(got, id) {
				missing = append(missing, id)
			}
		}
		// Rollback (deferred) undoes the partial UPDATE and the key claim,
		// so the buyer may retry the same key once seats free up.
		return Hold{}, false, &UnavailableError{Seats: missing}
	}

	// Places: one conditional UPDATE per zone, in zone order. The counter
	// never goes below zero, and the row lock it takes makes concurrent holds
	// on the same zone queue rather than both pass. Places of a hold that
	// lapsed come back when it is swept (every 15 s by default), so a zone
	// may read as fuller than it is for that long, never emptier.
	var short []ZoneShort
	for _, z := range sortedZones(r.Zones) {
		var price int64
		var left int
		err := tx.QueryRow(ctx,
			`UPDATE zones SET available = available - $3
			 WHERE event_id = $1 AND zone_id = $2 AND available >= $3
			 RETURNING price_cents, available`, r.EventID, z.ZoneID, z.Quantity).Scan(&price, &left)
		if errors.Is(err, pgx.ErrNoRows) {
			left := 0 // an unknown zone has no places
			if err := tx.QueryRow(ctx,
				`SELECT available FROM zones WHERE event_id = $1 AND zone_id = $2`, r.EventID, z.ZoneID).Scan(&left); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return Hold{}, false, err
			}
			short = append(short, ZoneShort{ZoneID: z.ZoneID, Available: left})
			continue
		}
		if err != nil {
			return Hold{}, false, err
		}
		cs.zone(r.EventID, z.ZoneID, left)
		if _, err := tx.Exec(ctx,
			`INSERT INTO hold_zones (hold_id, event_id, zone_id, quantity, price_cents) VALUES ($1, $2, $3, $4, $5)`,
			h.ID, r.EventID, z.ZoneID, z.Quantity, price); err != nil {
			return Hold{}, false, err
		}
	}
	if len(short) > 0 {
		// Rollback (deferred) gives back the places already taken.
		return Hold{}, false, &ZoneUnavailableError{Zones: short}
	}
	if err := fillPricing(ctx, tx, &h); err != nil {
		return Hold{}, false, err
	}
	return h, false, s.commitOnSale(ctx, tx, cs, r.EventID)
}

// commitOnSale commits a new hold only if its event is still on sale once
// the event row is locked. An unpublish closes the event in its own
// transaction before it releases holds (CloseEvent, then ReleaseEventHolds),
// so a hold that read "on sale" at its start and commits after the close
// is refused here, and one that committed before is released by the second
// step: no hold outlives an unpublish.
//
// The lock is FOR NO KEY UPDATE, the one CloseEvent's UPDATE takes, never
// FOR UPDATE: every hold's INSERT takes FOR KEY SHARE on the event row (the
// holds.event_id foreign key), and FOR UPDATE would wait for the holds that
// wait for this one's seats, a deadlock (make e2e caught it, 2026-12-21).
func (s *Store) commitOnSale(ctx context.Context, tx pgx.Tx, c *changes, eventID string) error {
	numbered, err := c.number(ctx, tx)
	if err != nil {
		return err
	}
	var onSale bool
	if err := tx.QueryRow(ctx, `SELECT on_sale FROM event_inventory WHERE event_id = $1 FOR NO KEY UPDATE`, eventID).Scan(&onSale); err != nil {
		return err
	}
	if !onSale {
		return ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.publish(ctx, numbered)
	return nil
}

func (s *Store) holdByKey(ctx context.Context, q pgx.Tx, buyerID, key string, now time.Time) (Hold, string, error) {
	var h Hold
	var hash string
	err := q.QueryRow(ctx,
		`SELECT id::text, event_id::text, buyer_id, seat_ids, status, expires_at, request_hash
		 FROM holds WHERE buyer_id = $1 AND idempotency_key = $2`, buyerID, key).
		Scan(&h.ID, &h.EventID, &h.BuyerID, &h.SeatIDs, &h.Status, &h.ExpiresAt, &hash)
	if err != nil {
		return Hold{}, "", err
	}
	h.Status = effectiveStatus(h.Status, h.ExpiresAt, now)
	return h, hash, nil
}

func effectiveStatus(status string, expiresAt, now time.Time) string {
	if status == "held" && !now.Before(expiresAt) {
		return "expired"
	}
	return status
}

// GetHold returns a hold owned by buyerID. Someone else's hold is reported
// as not found, so hold ids cannot be probed.
func (s *Store) GetHold(ctx context.Context, id, buyerID string, now time.Time) (Hold, error) {
	var h Hold
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, event_id::text, buyer_id, seat_ids, status, expires_at FROM holds WHERE id = $1 AND buyer_id = $2`, id, buyerID).
		Scan(&h.ID, &h.EventID, &h.BuyerID, &h.SeatIDs, &h.Status, &h.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, ErrHoldNotFound
	}
	if err != nil {
		return Hold{}, err
	}
	h.Status = effectiveStatus(h.Status, h.ExpiresAt, now)
	return h, fillPricing(ctx, s.pool, &h)
}

// ActiveHolds returns the buyer's holds that are still active, newest first:
// what a client resumes after a reload. Expired holds are left out even before
// the sweeper marks them. The (buyer_id, idempotency_key) index serves the
// buyer filter.
func (s *Store) ActiveHolds(ctx context.Context, buyerID string, now time.Time) ([]Hold, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id::text, event_id::text, buyer_id, seat_ids, status, expires_at FROM holds
		 WHERE buyer_id = $1 AND status = 'held' AND expires_at > $2
		 ORDER BY created_at DESC, id`, buyerID, now)
	if err != nil {
		return nil, err
	}
	var out []Hold
	for rows.Next() {
		var h Hold
		if err := rows.Scan(&h.ID, &h.EventID, &h.BuyerID, &h.SeatIDs, &h.Status, &h.ExpiresAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := fillPricing(ctx, s.pool, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReleaseHold gives an active hold's seats back. Releasing twice, or after
// expiry, returns ErrHoldNotActive.
func (s *Store) ReleaseHold(ctx context.Context, id, buyerID string, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var eventID string
	err = tx.QueryRow(ctx,
		`UPDATE holds SET status = 'released' WHERE id = $1 AND buyer_id = $2 AND status = 'held' AND expires_at > $3
		 RETURNING event_id`, id, buyerID, now).Scan(&eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.notActive(ctx, tx, id, buyerID)
	}
	if err != nil {
		return err
	}
	cs := newChanges()
	rows, err := tx.Query(ctx,
		`UPDATE seats SET status = 'available', hold_id = NULL, held_until = NULL WHERE hold_id = $1 AND status = 'held'
		 RETURNING event_id, seat_id`, id)
	if err != nil {
		return err
	}
	if err := cs.seatRows(rows, "available"); err != nil {
		return err
	}
	if err := givePlacesBack(ctx, tx, []string{id}, cs); err != nil {
		return err
	}
	return s.commit(ctx, tx, cs)
}

// givePlacesBack returns the places of holds that just stopped being active
// (released or expired) to their zones' counters. Call it only in the
// transaction that moved those holds out of "held", so places go back once.
func givePlacesBack(ctx context.Context, tx pgx.Tx, holdIDs []string, cs *changes) error {
	rows, err := tx.Query(ctx,
		`UPDATE zones z SET available = z.available + hz.total
		 FROM (SELECT event_id, zone_id, sum(quantity) AS total FROM hold_zones
		       WHERE hold_id = ANY($1::uuid[]) GROUP BY event_id, zone_id) hz
		 WHERE z.event_id = hz.event_id AND z.zone_id = hz.zone_id
		 RETURNING z.event_id, z.zone_id, z.available`, holdIDs)
	if err != nil {
		return err
	}
	for rows.Next() {
		var eventID, zoneID string
		var available int
		if err := rows.Scan(&eventID, &zoneID, &available); err != nil {
			rows.Close()
			return err
		}
		cs.zone(eventID, zoneID, available)
	}
	return rows.Err()
}

// ConfirmHold sells a hold's seats. It succeeds only while the hold is
// active AND still owns every seat: an expired hold may have lost seats to
// another buyer, and then it must fail rather than sell them twice.
func (s *Store) ConfirmHold(ctx context.Context, id string, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var seatIDs []string
	var expiresAt time.Time
	err = tx.QueryRow(ctx, `SELECT seat_ids, expires_at FROM holds WHERE id = $1 AND status = 'held' FOR UPDATE`, id).Scan(&seatIDs, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.notActive(ctx, tx, id, "")
	}
	if err != nil {
		return err
	}
	// A lapsed hold is never sold, even if it still has its seats: a hold of
	// places only would otherwise pass the seat count below.
	if !now.Before(expiresAt) {
		return s.expire(ctx, tx, id)
	}
	rows, err := tx.Query(ctx,
		`UPDATE seats SET status = 'sold' WHERE hold_id = $1 AND status = 'held' AND held_until > $2
		 RETURNING event_id, seat_id`, id, now)
	if err != nil {
		return err
	}
	cs := newChanges()
	if err := cs.seatRows(rows, "sold"); err != nil {
		return err
	}
	sold := 0
	for _, seats := range cs.seats {
		sold += len(seats)
	}
	if sold != len(seatIDs) {
		// Roll back the partial sale, then record the expiry on its own.
		_ = tx.Rollback(ctx)
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		return s.expire(ctx, tx, id)
	}
	if _, err := tx.Exec(ctx, `UPDATE holds SET status = 'confirmed' WHERE id = $1`, id); err != nil {
		return err
	}
	return s.commit(ctx, tx, cs)
}

// expire marks a lapsed hold expired and gives its places back, in tx, and
// reports ErrHoldExpired. Seats are left to the sweeper, as before: a lapsed
// seat is free to anyone already, and may belong to another hold by now.
func (s *Store) expire(ctx context.Context, tx pgx.Tx, id string) error {
	tag, err := tx.Exec(ctx, `UPDATE holds SET status = 'expired' WHERE id = $1 AND status = 'held'`, id)
	if err != nil {
		return err
	}
	cs := newChanges()
	if tag.RowsAffected() > 0 {
		if err := givePlacesBack(ctx, tx, []string{id}, cs); err != nil {
			return err
		}
	}
	if err := s.commit(ctx, tx, cs); err != nil {
		return err
	}
	return ErrHoldExpired
}

func (s *Store) notActive(ctx context.Context, tx pgx.Tx, id, buyerID string) error {
	q := `SELECT EXISTS (SELECT 1 FROM holds WHERE id = $1)`
	args := []any{id}
	if buyerID != "" {
		q = `SELECT EXISTS (SELECT 1 FROM holds WHERE id = $1 AND buyer_id = $2)`
		args = append(args, buyerID)
	}
	var exists bool
	if err := tx.QueryRow(ctx, q, args...).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrHoldNotFound
	}
	return ErrHoldNotActive
}

// SweepExpired marks up to limit expired holds as expired and frees their
// seats. SKIP LOCKED lets several replicas sweep at once without blocking
// each other or a buyer confirming at the last second.
func (s *Store) SweepExpired(ctx context.Context, now time.Time, limit int) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx,
		`UPDATE holds SET status = 'expired'
		 WHERE id IN (SELECT id FROM holds WHERE status = 'held' AND expires_at <= $1
		              ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED)
		 RETURNING id`, now, limit)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	cs := newChanges()
	if err := freeExpired(ctx, tx, ids, cs); err != nil {
		return 0, err
	}
	return len(ids), s.commit(ctx, tx, cs)
}

// freeExpired gives back the seats and places of holds this transaction just
// marked expired (or released, for an unpublish). A seat already re-held by someone else has a different
// hold_id and is left alone.
func freeExpired(ctx context.Context, tx pgx.Tx, ids []string, cs *changes) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx,
		`UPDATE seats SET status = 'available', hold_id = NULL, held_until = NULL
		 WHERE hold_id = ANY($1::uuid[]) AND status = 'held'
		 RETURNING event_id, seat_id`, ids)
	if err != nil {
		return err
	}
	if err := cs.seatRows(rows, "available"); err != nil {
		return err
	}
	return givePlacesBack(ctx, tx, ids, cs)
}

// expireLapsedOnePerAccount sweeps one buyer's lapsed holds on a
// one-per-account event, in its own transaction, and says how many it found.
// It locks holds, then seats, then zones, the sweeper's order.
func (s *Store) expireLapsedOnePerAccount(ctx context.Context, eventID, buyerID string, now time.Time) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx,
		`UPDATE holds SET status = 'expired'
		 WHERE event_id = $1 AND buyer_id = $2 AND one_per_account AND status = 'held' AND expires_at <= $3
		 RETURNING id`, eventID, buyerID, now)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	cs := newChanges()
	if err := freeExpired(ctx, tx, ids, cs); err != nil {
		return 0, err
	}
	return len(ids), s.commit(ctx, tx, cs)
}
