// Package events decodes the integration events inventory consumes.
// The shapes mirror contracts/events/*.schema.json; the contract tests in
// this package validate the shared examples and our fixtures against them.
package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
)

const (
	EventPublishedSubject = "catalog.event.published"
	EventPublishedType    = "ticketmesh.catalog.event.published.v1"
)

// ErrInvalid marks a message that can never be processed (poison): it goes
// to the dead-letter subject instead of being retried.
var ErrInvalid = errors.New("invalid event")

// EventPublished is catalog.event.published v1.
type EventPublished struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	Source          string    `json:"source"`
	Time            time.Time `json:"time"`
	Subject         string    `json:"subject"`
	DataContentType string    `json:"datacontenttype"`
	Data            struct {
		EventID  string    `json:"eventId"`
		Slug     string    `json:"slug"`
		StartsAt time.Time `json:"startsAt"`
		Currency string    `json:"currency"`
		Capacity int       `json:"capacity"`
		SeatMap  SeatMap   `json:"seatMap"`
	} `json:"data"`
}

// SeatMap is the layout of an event's seats.
type SeatMap struct {
	Sections []Section `json:"sections"`
}

type Section struct {
	ID         string `json:"id"`
	PriceCents int    `json:"priceCents"`
	Rows       []Row  `json:"rows"`
}

type Row struct {
	Label string `json:"label"`
	Seats int    `json:"seats"`
}

var (
	uuidRe     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	sectionRe  = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	slugRe     = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
)

// DecodeEventPublished parses and validates a message body. Every error
// wraps ErrInvalid: a message that fails here will fail the same way on
// every redelivery.
func DecodeEventPublished(body []byte) (EventPublished, error) {
	var e EventPublished
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return e, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return e, fmt.Errorf("%w: trailing data", ErrInvalid)
	}
	switch {
	case e.SpecVersion != "1.0" || e.Type != EventPublishedType || e.Source != "/catalog":
		return e, fmt.Errorf("%w: unexpected envelope %s %s %s", ErrInvalid, e.SpecVersion, e.Type, e.Source)
	case !uuidRe.MatchString(e.ID) || !uuidRe.MatchString(e.Data.EventID) || e.Subject != e.Data.EventID:
		return e, fmt.Errorf("%w: bad ids", ErrInvalid)
	case e.DataContentType != "application/json" || e.Time.IsZero() || e.Data.StartsAt.IsZero():
		return e, fmt.Errorf("%w: bad envelope metadata", ErrInvalid)
	case !slugRe.MatchString(e.Data.Slug) || len(e.Data.Slug) > 80:
		return e, fmt.Errorf("%w: bad slug %q", ErrInvalid, e.Data.Slug)
	case !currencyRe.MatchString(e.Data.Currency):
		return e, fmt.Errorf("%w: bad currency %q", ErrInvalid, e.Data.Currency)
	case len(e.Data.SeatMap.Sections) == 0 || len(e.Data.SeatMap.Sections) > 50:
		return e, fmt.Errorf("%w: 1-50 sections required", ErrInvalid)
	}
	total := 0
	seen := map[string]bool{}
	for _, s := range e.Data.SeatMap.Sections {
		if !sectionRe.MatchString(s.ID) || seen[s.ID] || s.PriceCents < 0 || len(s.Rows) == 0 || len(s.Rows) > 100 {
			return e, fmt.Errorf("%w: bad section %q", ErrInvalid, s.ID)
		}
		seen[s.ID] = true
		rows := map[string]bool{}
		for _, r := range s.Rows {
			if r.Label == "" || len(r.Label) > 8 || rows[r.Label] || r.Seats < 1 || r.Seats > 200 {
				return e, fmt.Errorf("%w: bad row %q in section %q", ErrInvalid, r.Label, s.ID)
			}
			rows[r.Label] = true
			total += r.Seats
		}
	}
	// A rule the JSON Schema cannot express: the declared capacity must match
	// the seat map. A mismatch means a producer bug, so trust neither number.
	if total != e.Data.Capacity {
		return e, fmt.Errorf("%w: capacity %d but seat map has %d seats", ErrInvalid, e.Data.Capacity, total)
	}
	return e, nil
}
