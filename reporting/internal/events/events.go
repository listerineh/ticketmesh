// Package events decodes the messages reporting keeps and counts (ADR 0015).
//
// It is a tolerant reader: it checks the envelope and the fields the numbers need, and ignores
// the rest, so a producer may add a field without stopping the reports. What it keeps for the log
// is the message's data as it came, minus the buyer's id.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	PublishedSubject       = "catalog.event.published"
	PaidSubject            = "orders.order.paid"
	RefundedSubject        = "orders.order.refunded"
	RefundRequestedSubject = "orders.refund.requested"
	PaymentFailedSubject   = "payments.payment.failed"
	PaymentRefundedSubject = "payments.payment.refunded"
	RefundFailedSubject    = "payments.payment.refund_failed"
	AttemptRefusedSubject  = "payments.payment.attempt_refused"
)

// The types reporting reads, as the envelopes write them.
const (
	PublishedV1     = "ticketmesh." + PublishedSubject + ".v1"
	PublishedV2     = "ticketmesh." + PublishedSubject + ".v2"
	Paid            = "ticketmesh." + PaidSubject + ".v1"
	Refunded        = "ticketmesh." + RefundedSubject + ".v1"
	RefundRequested = "ticketmesh." + RefundRequestedSubject + ".v1"
	PaymentFailed   = "ticketmesh." + PaymentFailedSubject + ".v1"
	PaymentRefunded = "ticketmesh." + PaymentRefundedSubject + ".v1"
	RefundFailed    = "ticketmesh." + RefundFailedSubject + ".v1"
	AttemptRefused  = "ticketmesh." + AttemptRefusedSubject + ".v1"
)

// sources names who may send each type.
var sources = map[string]string{
	PublishedV1: "/catalog", PublishedV2: "/catalog",
	Paid: "/orders", Refunded: "/orders", RefundRequested: "/orders",
	PaymentFailed: "/payments", PaymentRefunded: "/payments", RefundFailed: "/payments", AttemptRefused: "/payments",
}

// ErrInvalid marks a message that can never be processed: retrying will not help.
var ErrInvalid = errors.New("invalid message")

var (
	uuidRe     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	blockRe    = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	seatRe     = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

// Message is one message as the log keeps it.
type Message struct {
	ID   string
	Type string
	// Subject is the event's id for a published event, the order's for the others.
	Subject string
	At      time.Time
	// Data is the message's data without the buyer's id.
	Data json.RawMessage
}

// Decode checks a message and strips the buyer's id. Every error wraps ErrInvalid. What it could
// read is returned with the error too, for the log line.
func Decode(body []byte) (Message, error) {
	var e struct {
		SpecVersion string                     `json:"specversion"`
		ID          string                     `json:"id"`
		Type        string                     `json:"type"`
		Source      string                     `json:"source"`
		Subject     string                     `json:"subject"`
		Time        time.Time                  `json:"time"`
		Data        map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		return Message{ID: e.ID}, invalid("%v", err)
	}
	m := Message{ID: e.ID, Type: e.Type, Subject: e.Subject, At: e.Time.UTC()}
	source, known := sources[e.Type]
	switch {
	case e.SpecVersion != "1.0" || !known || e.Source != source:
		return m, invalid("unexpected envelope %s %s %s", e.SpecVersion, e.Type, e.Source)
	case !uuidRe.MatchString(e.ID) || !uuidRe.MatchString(e.Subject):
		return m, invalid("bad ids")
	case e.Time.IsZero():
		return m, invalid("no time")
	}
	delete(e.Data, "buyerId")
	data, err := json.Marshal(e.Data)
	if err != nil {
		return m, invalid("%v", err)
	}
	m.Data = data
	_, err = m.Payload()
	return m, err
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

// Payload reads the message's data: an Event, Order, RefundRequest, RefundNews, FailedPayment or
// RefusedAttempt. The live consumer and the rebuild both read a message through it, so they cannot disagree.
func (m Message) Payload() (any, error) {
	switch m.Type {
	case PublishedV1, PublishedV2:
		return m.event()
	case Paid, Refunded:
		return m.order()
	case RefundRequested:
		return m.refundRequest()
	case PaymentFailed:
		return m.failedPayment()
	case PaymentRefunded, RefundFailed:
		return m.refundNews()
	case AttemptRefused:
		return m.refusedAttempt()
	}
	return nil, invalid("unknown type %s", m.Type)
}

// Event is what the reports need of a published event.
type Event struct {
	// BusinessID is empty for an event made before businesses (ADR 0010).
	BusinessID string
	Currency   string
	Blocks     []Block
}

// Block is a priced part of the layout. A v1 section reads as a seated block.
type Block struct {
	ID         string
	Kind       string // "seated" or "standing"
	PriceCents int64
	// Capacity is a standing block's places; a seated one counts its Seats.
	Capacity int
	Seats    []string
}

type rowJSON struct {
	Label   string `json:"label"`
	Seats   int    `json:"seats"`
	Removed []int  `json:"removed"`
}

type blockJSON struct {
	Kind       string    `json:"kind"`
	ID         string    `json:"id"`
	PriceCents int64     `json:"priceCents"`
	Capacity   int       `json:"capacity"`
	Rows       []rowJSON `json:"rows"`
}

func (m Message) event() (Event, error) {
	var d struct {
		EventID    string `json:"eventId"`
		BusinessID string `json:"businessId"`
		Currency   string `json:"currency"`
		SeatMap    struct {
			Sections []blockJSON `json:"sections"`
			Blocks   []blockJSON `json:"blocks"`
		} `json:"seatMap"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return Event{}, invalid("%v", err)
	}
	blocks := d.SeatMap.Blocks
	if m.Type == PublishedV1 {
		blocks = d.SeatMap.Sections
	}
	switch {
	case d.EventID != m.Subject:
		return Event{}, invalid("subject is not the event")
	case !currencyRe.MatchString(d.Currency):
		return Event{}, invalid("bad currency")
	case len(d.BusinessID) > 128:
		return Event{}, invalid("bad businessId")
	case len(blocks) == 0:
		return Event{}, invalid("no blocks")
	}
	ev := Event{BusinessID: d.BusinessID, Currency: d.Currency}
	for _, b := range blocks {
		if m.Type == PublishedV1 {
			b.Kind = "seated"
		}
		block := Block{ID: b.ID, Kind: b.Kind, PriceCents: b.PriceCents}
		if !blockRe.MatchString(b.ID) || b.PriceCents < 0 {
			return Event{}, invalid("bad block %q", b.ID)
		}
		switch b.Kind {
		case "seated":
			seats, err := seatsOf(b)
			if err != nil {
				return Event{}, err
			}
			block.Seats = seats
		case "standing":
			if b.Capacity < 1 {
				return Event{}, invalid("bad capacity in %q", b.ID)
			}
			block.Capacity = b.Capacity
		default:
			return Event{}, invalid("bad kind %q", b.Kind)
		}
		ev.Blocks = append(ev.Blocks, block)
	}
	return ev, nil
}

// seatsOf names a seated block's seats as inventory does: block-row-number.
func seatsOf(b blockJSON) ([]string, error) {
	var seats []string
	for _, row := range b.Rows {
		if row.Seats < 1 || row.Seats > 10_000 {
			return nil, invalid("bad row in %q", b.ID)
		}
		for n := 1; n <= row.Seats; n++ {
			if !slices.Contains(row.Removed, n) {
				seats = append(seats, fmt.Sprintf("%s-%s-%d", b.ID, row.Label, n))
			}
		}
	}
	if len(seats) == 0 {
		return nil, invalid("no seats in %q", b.ID)
	}
	return seats, nil
}

// Order is a paid or refunded order.
type Order struct {
	EventID    string
	SeatIDs    []string
	Zones      []Zone
	TotalCents int64
	Currency   string
}

// Zone is an order's places in one standing block.
type Zone struct {
	ID       string `json:"zoneId"`
	Quantity int    `json:"quantity"`
}

// Tickets counts seats and places.
func (o Order) Tickets() int {
	n := len(o.SeatIDs)
	for _, z := range o.Zones {
		n += z.Quantity
	}
	return n
}

func (m Message) order() (Order, error) {
	var d struct {
		OrderID    string   `json:"orderId"`
		EventID    string   `json:"eventId"`
		SeatIDs    []string `json:"seatIds"`
		Zones      []Zone   `json:"zones"`
		TotalCents *int64   `json:"totalCents"`
		Currency   string   `json:"currency"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return Order{}, invalid("%v", err)
	}
	switch {
	case d.OrderID != m.Subject:
		return Order{}, invalid("subject is not the order")
	case !uuidRe.MatchString(d.EventID):
		return Order{}, invalid("bad eventId")
	case d.TotalCents == nil || *d.TotalCents < 0:
		return Order{}, invalid("bad totalCents")
	case !currencyRe.MatchString(d.Currency):
		return Order{}, invalid("bad currency")
	case slices.ContainsFunc(d.SeatIDs, func(s string) bool { return !seatRe.MatchString(s) }):
		return Order{}, invalid("bad seat id")
	case slices.ContainsFunc(d.Zones, func(z Zone) bool { return !blockRe.MatchString(z.ID) || z.Quantity < 1 }):
		return Order{}, invalid("bad zone")
	}
	o := Order{EventID: d.EventID, SeatIDs: d.SeatIDs, Zones: d.Zones, TotalCents: *d.TotalCents, Currency: d.Currency}
	if o.Tickets() == 0 {
		return Order{}, invalid("no tickets")
	}
	return o, nil
}

// RefundRequest is a refund orders asked payments for. It does not name the event.
type RefundRequest struct {
	AmountCents int64
	Currency    string
	// Cause is "hold_lapsed" or "event_cancelled".
	Cause string
}

func (m Message) refundRequest() (RefundRequest, error) {
	var d struct {
		OrderID     string `json:"orderId"`
		AmountCents int64  `json:"amountCents"`
		Currency    string `json:"currency"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return RefundRequest{}, invalid("%v", err)
	}
	if d.OrderID != m.Subject || d.AmountCents < 0 || !currencyRe.MatchString(d.Currency) ||
		(d.Reason != "hold_lapsed" && d.Reason != "event_cancelled") {
		return RefundRequest{}, invalid("bad refund request")
	}
	return RefundRequest{AmountCents: d.AmountCents, Currency: d.Currency, Cause: d.Reason}, nil
}

// RefundNews is how a refund went at the provider: the money went back, or it did not, even after
// it had.
type RefundNews struct {
	AmountCents int64
	Currency    string
	Failed      bool
}

func (m Message) refundNews() (RefundNews, error) {
	var d struct {
		OrderID     string `json:"orderId"`
		AmountCents *int64 `json:"amountCents"`
		Currency    string `json:"currency"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return RefundNews{}, invalid("%v", err)
	}
	if d.OrderID != m.Subject || d.AmountCents == nil || *d.AmountCents < 0 || !currencyRe.MatchString(d.Currency) {
		return RefundNews{}, invalid("bad refund news")
	}
	return RefundNews{AmountCents: *d.AmountCents, Currency: d.Currency, Failed: m.Type == RefundFailed}, nil
}

// RefusedAttempt is one card refused on the provider's page, where the buyer may try another.
type RefusedAttempt struct {
	// Reason is "declined".
	Reason string
}

func (m Message) refusedAttempt() (RefusedAttempt, error) {
	var d struct {
		OrderID string `json:"orderId"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return RefusedAttempt{}, invalid("%v", err)
	}
	if d.OrderID != m.Subject || d.Reason != "declined" {
		return RefusedAttempt{}, invalid("bad refused attempt")
	}
	return RefusedAttempt{Reason: d.Reason}, nil
}

// FailedPayment is a payment that ended refused.
type FailedPayment struct {
	PaymentID string
	// Reason is "declined" or "invalid_token".
	Reason string
}

func (m Message) failedPayment() (FailedPayment, error) {
	var d struct {
		OrderID   string `json:"orderId"`
		PaymentID string `json:"paymentId"`
		Reason    string `json:"reason"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return FailedPayment{}, invalid("%v", err)
	}
	if d.OrderID != m.Subject || !uuidRe.MatchString(d.PaymentID) || (d.Reason != "declined" && d.Reason != "invalid_token") {
		return FailedPayment{}, invalid("bad failed payment")
	}
	return FailedPayment{PaymentID: d.PaymentID, Reason: d.Reason}, nil
}

// Merge is an event as all its publications leave it, the oldest first: inventory's rule, which
// adds the seats and blocks it has not seen and changes none it has.
func Merge(publications []Event) Event {
	var out Event
	at := map[string]int{}
	for _, p := range publications {
		if p.BusinessID != "" {
			out.BusinessID = p.BusinessID
		}
		out.Currency = p.Currency
		for _, b := range p.Blocks {
			i, seen := at[b.ID]
			if !seen {
				at[b.ID] = len(out.Blocks)
				b.Seats = slices.Clone(b.Seats)
				out.Blocks = append(out.Blocks, b)
				continue
			}
			known := &out.Blocks[i]
			if known.Kind != "seated" || b.Kind != "seated" {
				continue
			}
			have := make(map[string]bool, len(known.Seats))
			for _, s := range known.Seats {
				have[s] = true
			}
			for _, s := range b.Seats {
				if !have[s] {
					known.Seats = append(known.Seats, s)
				}
			}
		}
	}
	for i := range out.Blocks {
		if out.Blocks[i].Kind == "seated" {
			out.Blocks[i].Capacity = len(out.Blocks[i].Seats)
		}
	}
	return out
}

// IsPublication reports whether the type is a published event, whatever its version.
func IsPublication(t string) bool { return strings.HasPrefix(t, "ticketmesh."+PublishedSubject+".") }

// Peek reads what it can of a message that may be broken: its own id, its order and its event,
// each "" when missing or not an id.
func Peek(body []byte) (messageID, orderID, eventID string) {
	var e struct {
		ID   any `json:"id"`
		Data any `json:"data"`
	}
	_ = json.Unmarshal(body, &e)
	id := func(v any) string {
		if s, ok := v.(string); ok && uuidRe.MatchString(s) {
			return s
		}
		return ""
	}
	data, _ := e.Data.(map[string]any)
	return id(e.ID), id(data["orderId"]), id(data["eventId"])
}
