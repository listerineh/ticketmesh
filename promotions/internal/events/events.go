// Package events decodes the integration events promotions consumes.
//
// promotions reads catalog.event.published only to learn which business owns
// a published event and its slug (ADR 0013). It is a tolerant reader: it
// checks the envelope and the three fields it uses, and ignores the seat map, the limits
// and anything a later version adds, so a change there cannot stop codes.
// inventory, which materialises the seat map, is the strict consumer.
//
// From slice c it also reads orders.order.cancelled and orders.order.expired,
// for the order's id only, the same tolerant way.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

const (
	EventPublishedSubject = "catalog.event.published"
	EventPublishedType    = "ticketmesh.catalog.event.published.v1"
	EventPublishedV2Type  = "ticketmesh.catalog.event.published.v2"
)

// ErrInvalid marks a message that can never be processed: retrying will not help.
var ErrInvalid = errors.New("invalid message")

var (
	uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	slugRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// Published is what promotions keeps from catalog.event.published.
type Published struct {
	MessageID string
	EventID   string
	// BusinessID is empty for an event created before businesses
	// (ADR 0010); such an event gets no codes.
	BusinessID string
	// Slug is the event's address (/events/{slug}), where a referral link
	// sends its visitor (C17).
	Slug string
}

type envelope struct {
	SpecVersion string `json:"specversion"`
	ID          string `json:"id"`
	Type        string `json:"type"`
	Source      string `json:"source"`
	Subject     string `json:"subject"`
	Data        struct {
		EventID    string  `json:"eventId"`
		BusinessID *string `json:"businessId"`
		Slug       string  `json:"slug"`
	} `json:"data"`
}

// DecodeEventPublished reads the envelope and the event's owner. Every error
// wraps ErrInvalid.
func DecodeEventPublished(body []byte) (Published, error) {
	var e envelope
	if err := json.Unmarshal(body, &e); err != nil {
		return Published{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	p := Published{MessageID: e.ID, EventID: e.Data.EventID, Slug: e.Data.Slug}
	switch {
	case e.SpecVersion != "1.0" || (e.Type != EventPublishedType && e.Type != EventPublishedV2Type) || e.Source != "/catalog":
		return p, fmt.Errorf("%w: unexpected envelope %s %s %s", ErrInvalid, e.SpecVersion, e.Type, e.Source)
	case !uuidRe.MatchString(e.ID) || !uuidRe.MatchString(e.Data.EventID) || e.Subject != e.Data.EventID:
		return p, fmt.Errorf("%w: bad ids", ErrInvalid)
	case !slugRe.MatchString(e.Data.Slug) || len(e.Data.Slug) > 80:
		return p, fmt.Errorf("%w: bad slug", ErrInvalid)
	}
	if b := e.Data.BusinessID; b != nil {
		if *b == "" || len(*b) > 128 {
			return p, fmt.Errorf("%w: bad businessId", ErrInvalid)
		}
		p.BusinessID = *b
	}
	return p, nil
}

const (
	OrderCancelledSubject = "orders.order.cancelled"
	OrderExpiredSubject   = "orders.order.expired"
)

// OrderEnded is what promotions keeps from an order that ended unpaid.
type OrderEnded struct {
	MessageID string
	OrderID   string
}

type orderEnvelope struct {
	SpecVersion string `json:"specversion"`
	ID          string `json:"id"`
	Type        string `json:"type"`
	Source      string `json:"source"`
	Subject     string `json:"subject"`
	Data        struct {
		OrderID string `json:"orderId"`
	} `json:"data"`
}

// DecodeOrderEnded reads orders.order.cancelled or orders.order.expired, v1.
// Every error wraps ErrInvalid.
func DecodeOrderEnded(body []byte) (OrderEnded, error) {
	var e orderEnvelope
	if err := json.Unmarshal(body, &e); err != nil {
		return OrderEnded{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	o := OrderEnded{MessageID: e.ID, OrderID: e.Data.OrderID}
	switch {
	case e.SpecVersion != "1.0" || e.Source != "/orders" ||
		(e.Type != "ticketmesh."+OrderCancelledSubject+".v1" && e.Type != "ticketmesh."+OrderExpiredSubject+".v1"):
		return o, fmt.Errorf("%w: unexpected envelope %s %s %s", ErrInvalid, e.SpecVersion, e.Type, e.Source)
	case !uuidRe.MatchString(e.ID) || !uuidRe.MatchString(e.Data.OrderID) || e.Subject != e.Data.OrderID:
		return o, fmt.Errorf("%w: bad ids", ErrInvalid)
	}
	return o, nil
}
