package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// TimeZone is whose days the reports count: Ecuador's.
const TimeZone = "America/Guayaquil"

// ErrNotFound: the event is not a published event of the caller's business. One error for every
// case, so a business cannot learn that another's event exists.
var ErrNotFound = errors.New("store: not found")

// Amounts is what a set of sales and refunds adds up to.
type Amounts struct {
	Orders         int64 `json:"orders"`
	Tickets        int64 `json:"tickets"`
	PaidCents      int64 `json:"paidCents"`
	RefundedOrders int64 `json:"refundedOrders"`
	RefundedCents  int64 `json:"refundedCents"`
	RevenueCents   int64 `json:"revenueCents"`
}

func (a *Amounts) add(b Amounts) {
	a.Orders += b.Orders
	a.Tickets += b.Tickets
	a.PaidCents += b.PaidCents
	a.RefundedOrders += b.RefundedOrders
	a.RefundedCents += b.RefundedCents
	a.RevenueCents += b.RevenueCents
}

// RevenueRow is a day (YYYY-MM-DD) or a business ("" when its event was never read).
type RevenueRow struct {
	Key string
	Amounts
}

// CurrencyRevenue is one currency's rows and their total: currencies are never added.
type CurrencyRevenue struct {
	Currency string
	Total    Amounts
	Rows     []RevenueRow
}

// Revenue is a range's money. CountedSince is the oldest message's time, nil before any.
type Revenue struct {
	CountedSince *time.Time
	Currencies   []CurrencyRevenue
}

// facts is each sale on the day it was paid and each refund on the day it was made, from $1 to $2
// (dates, both included). A refund counts only when its sale does.
const facts = `
	WITH span AS (
		SELECT $1::date::timestamp AT TIME ZONE '` + TimeZone + `' AS lo, ($2::date + 1)::timestamp AT TIME ZONE '` + TimeZone + `' AS hi
	), facts AS (
		SELECT currency, event_id, paid_at AS moment, 1 AS orders, tickets, total_cents AS paid, 0 AS refunded_orders, 0::bigint AS refunded
		FROM orders, span WHERE paid_at >= lo AND paid_at < hi
		UNION ALL
		SELECT currency, event_id, refunded_at, 0, 0, 0, 1, total_cents
		FROM orders, span WHERE paid_at IS NOT NULL AND refunded_at >= lo AND refunded_at < hi
	)`

const sums = `sum(orders), sum(tickets), sum(paid)::bigint, sum(refunded_orders), sum(refunded)::bigint, sum(paid - refunded)::bigint`

const revenueByDay = facts + `
	SELECT currency, to_char(moment AT TIME ZONE '` + TimeZone + `', 'YYYY-MM-DD') AS key, ` + sums + `
	FROM facts GROUP BY 1, 2 ORDER BY 1, 2`

const revenueByBusiness = facts + `
	SELECT facts.currency, coalesce(business_id, '') AS key, ` + sums + `
	FROM facts LEFT JOIN events USING (event_id) GROUP BY facts.currency, business_id
	ORDER BY facts.currency, sum(paid - refunded) DESC, coalesce(business_id, '') COLLATE "C"`

// snapshot runs read on one unchanging view of the numbers, so a report never mixes two moments.
func (s *Store) snapshot(ctx context.Context, read func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, read)
}

func countedSince(ctx context.Context, tx pgx.Tx) (*time.Time, error) {
	var at *time.Time
	if err := tx.QueryRow(ctx, `SELECT min(at) FROM messages`).Scan(&at); err != nil || at == nil {
		return nil, err
	}
	utc := at.UTC()
	return &utc, nil
}

// Revenue adds up the days from and to and those between, by day (the first first) or by business
// (the highest revenue first).
func (s *Store) Revenue(ctx context.Context, from, to time.Time, byBusiness bool) (Revenue, error) {
	out := Revenue{Currencies: []CurrencyRevenue{}}
	query := revenueByDay
	if byBusiness {
		query = revenueByBusiness
	}
	err := s.snapshot(ctx, func(tx pgx.Tx) error {
		var err error
		if out.CountedSince, err = countedSince(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, query, from, to)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var currency string
			var r RevenueRow
			if err := rows.Scan(&currency, &r.Key, &r.Orders, &r.Tickets, &r.PaidCents, &r.RefundedOrders, &r.RefundedCents, &r.RevenueCents); err != nil {
				return err
			}
			if n := len(out.Currencies); n == 0 || out.Currencies[n-1].Currency != currency {
				out.Currencies = append(out.Currencies, CurrencyRevenue{Currency: currency})
			}
			c := &out.Currencies[len(out.Currencies)-1]
			c.Rows = append(c.Rows, r)
			c.Total.add(r.Amounts)
		}
		return rows.Err()
	})
	return out, err
}

// BlockSales is one block's sold tickets, at its price.
type BlockSales struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	PriceCents   int64  `json:"priceCents"`
	Capacity     int64  `json:"capacity"`
	Sold         int64  `json:"sold"`
	RevenueCents int64  `json:"revenueCents"`
}

// EventSales is how one event sells. A refunded order is only in Refunded.
type EventSales struct {
	Currency        string
	CountedSince    *time.Time
	Blocks          []BlockSales
	RevenueCents    int64
	RefundedTickets int64
	RefundedCents   int64
}

// EventSales reads one of the business's events, or answers ErrNotFound.
func (s *Store) EventSales(ctx context.Context, businessID, eventID string) (EventSales, error) {
	var out EventSales
	err := s.snapshot(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT currency FROM events WHERE event_id = $1 AND business_id = $2`, eventID, businessID).Scan(&out.Currency)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if out.CountedSince, err = countedSince(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(total_cents) FILTER (WHERE refunded_at IS NULL), 0)::bigint,
			       coalesce(sum(tickets) FILTER (WHERE refunded_at IS NOT NULL), 0),
			       coalesce(sum(total_cents) FILTER (WHERE refunded_at IS NOT NULL), 0)::bigint
			FROM orders WHERE event_id = $1 AND paid_at IS NOT NULL`, eventID).
			Scan(&out.RevenueCents, &out.RefundedTickets, &out.RefundedCents); err != nil {
			return err
		}
		// A seat's block is the one that lists it: its id alone does not say, as a block's id may
		// hold dashes too.
		rows, err := tx.Query(ctx, `
			WITH kept AS (
				SELECT seat_ids, zone_ids, zone_quantities FROM orders
				WHERE event_id = $1 AND paid_at IS NOT NULL AND refunded_at IS NULL
			), sold AS (
				SELECT s.block_id, count(*) AS n
				FROM (SELECT block_id, unnest(seats) AS seat FROM event_blocks WHERE event_id = $1) s
				JOIN (SELECT unnest(seat_ids) AS seat FROM kept) k USING (seat) GROUP BY 1
				UNION ALL
				SELECT z.id, sum(z.quantity) FROM kept, unnest(zone_ids, zone_quantities) AS z (id, quantity) GROUP BY 1
			)
			SELECT block_id, kind, price_cents, capacity, coalesce(n, 0), coalesce(n, 0) * price_cents
			FROM event_blocks LEFT JOIN sold USING (block_id) WHERE event_id = $1 ORDER BY position`, eventID)
		if err != nil {
			return err
		}
		out.Blocks, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (BlockSales, error) {
			var b BlockSales
			err := row.Scan(&b.ID, &b.Kind, &b.PriceCents, &b.Capacity, &b.Sold, &b.RevenueCents)
			return b, err
		})
		return err
	})
	return out, err
}
