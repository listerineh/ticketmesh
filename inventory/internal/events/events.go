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
	// EventPublishedV2Type carries a layout of blocks (phase 12): seated
	// blocks with aisles and removed seats, and standing zones.
	EventPublishedV2Type = "ticketmesh.catalog.event.published.v2"
)

// ErrInvalid marks a message that can never be processed (poison): it goes
// to the dead-letter subject instead of being retried.
var ErrInvalid = errors.New("invalid event")

// EventPublished is catalog.event.published, v1 or v2. Both decode into this
// one shape; Type says which, and validation enforces each version's rules.
type EventPublished struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	Source          string    `json:"source"`
	Time            time.Time `json:"time"`
	Subject         string    `json:"subject"`
	DataContentType string    `json:"datacontenttype"`
	Data            struct {
		EventID string `json:"eventId"`
		// BusinessID is read by promotions, not inventory; it is declared so
		// the strict decoder accepts the optional field (phase 15). Nil when
		// the event predates businesses.
		BusinessID *string   `json:"businessId,omitempty"`
		Slug       string    `json:"slug"`
		StartsAt   time.Time `json:"startsAt"`
		Currency   string    `json:"currency"`
		Capacity   int       `json:"capacity"`
		SeatMap    SeatMap   `json:"seatMap"`
		Limits     *Limits   `json:"limits,omitempty"`
	} `json:"data"`
}

// Limits is an event's purchase limit (v2 only). Inventory enforces it at the hold.
type Limits struct {
	MaxPerOrder   *int  `json:"maxPerOrder,omitempty"`
	OnePerAccount *bool `json:"onePerAccount,omitempty"`
}

// SeatMap is the layout of an event: v1 sections, or v2 blocks.
type SeatMap struct {
	Sections []Section `json:"sections,omitempty"`
	Blocks   []Block   `json:"blocks,omitempty"`
}

// Block is a v2 layout block: "seated" (rows of seats) or "standing" (a
// zone with a capacity).
type Block struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	PriceCents int    `json:"priceCents"`
	Rows       []Row  `json:"rows,omitempty"`
	Capacity   int    `json:"capacity,omitempty"`
}

type Section struct {
	ID         string `json:"id"`
	PriceCents int    `json:"priceCents"`
	Rows       []Row  `json:"rows"`
}

type Row struct {
	Label string `json:"label"`
	Seats int    `json:"seats"`
	// v2 only. Gaps are aisles after a seat (layout, ignored here); Removed
	// seats do not exist, and the other seats keep their numbers.
	Gaps    []int `json:"gaps,omitempty"`
	Removed []int `json:"removed,omitempty"`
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
	v2 := e.Type == EventPublishedV2Type
	switch {
	case e.SpecVersion != "1.0" || (e.Type != EventPublishedType && !v2) || e.Source != "/catalog":
		return e, fmt.Errorf("%w: unexpected envelope %s %s %s", ErrInvalid, e.SpecVersion, e.Type, e.Source)
	case !uuidRe.MatchString(e.ID) || !uuidRe.MatchString(e.Data.EventID) || e.Subject != e.Data.EventID:
		return e, fmt.Errorf("%w: bad ids", ErrInvalid)
	case e.DataContentType != "application/json" || e.Time.IsZero() || e.Data.StartsAt.IsZero():
		return e, fmt.Errorf("%w: bad envelope metadata", ErrInvalid)
	case !slugRe.MatchString(e.Data.Slug) || len(e.Data.Slug) > 80:
		return e, fmt.Errorf("%w: bad slug %q", ErrInvalid, e.Data.Slug)
	case !currencyRe.MatchString(e.Data.Currency):
		return e, fmt.Errorf("%w: bad currency %q", ErrInvalid, e.Data.Currency)
	case e.Data.BusinessID != nil && (*e.Data.BusinessID == "" || len(*e.Data.BusinessID) > 128):
		return e, fmt.Errorf("%w: bad businessId", ErrInvalid)
	}
	var total int
	var err error
	if v2 {
		total, err = validateV2(e)
	} else {
		total, err = validateV1(e)
	}
	if err != nil {
		return e, err
	}
	// A rule the JSON Schema cannot express: the declared capacity must match
	// the seat map. A mismatch means a producer bug, so trust neither number.
	if total != e.Data.Capacity {
		return e, fmt.Errorf("%w: capacity %d but seat map has %d places", ErrInvalid, e.Data.Capacity, total)
	}
	return e, nil
}

func validateV1(e EventPublished) (int, error) {
	m := e.Data.SeatMap
	if m.Blocks != nil || e.Data.Limits != nil {
		return 0, fmt.Errorf("%w: v1 carries sections only", ErrInvalid)
	}
	if len(m.Sections) == 0 || len(m.Sections) > 50 {
		return 0, fmt.Errorf("%w: 1-50 sections required", ErrInvalid)
	}
	total := 0
	seen := map[string]bool{}
	for _, s := range m.Sections {
		if !sectionRe.MatchString(s.ID) || seen[s.ID] || s.PriceCents < 0 || len(s.Rows) == 0 || len(s.Rows) > 100 {
			return 0, fmt.Errorf("%w: bad section %q", ErrInvalid, s.ID)
		}
		seen[s.ID] = true
		n, err := validateRows(s.ID, s.Rows, false)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func validateV2(e EventPublished) (int, error) {
	m := e.Data.SeatMap
	// != nil, not len > 0: a key present with [] is still the wrong version.
	if m.Sections != nil {
		return 0, fmt.Errorf("%w: v2 carries blocks only", ErrInvalid)
	}
	if len(m.Blocks) == 0 || len(m.Blocks) > 50 {
		return 0, fmt.Errorf("%w: 1-50 blocks required", ErrInvalid)
	}
	if l := e.Data.Limits; l != nil {
		perOrder := l.MaxPerOrder != nil && *l.MaxPerOrder >= 1 && *l.MaxPerOrder <= 50 && l.OnePerAccount == nil
		perAccount := l.OnePerAccount != nil && *l.OnePerAccount && l.MaxPerOrder == nil
		if !perOrder && !perAccount {
			return 0, fmt.Errorf("%w: limits are maxPerOrder 1-50 or onePerAccount", ErrInvalid)
		}
	}
	total := 0
	seen := map[string]bool{}
	for _, b := range m.Blocks {
		if !sectionRe.MatchString(b.ID) || seen[b.ID] || b.PriceCents < 0 {
			return 0, fmt.Errorf("%w: bad block %q", ErrInvalid, b.ID)
		}
		seen[b.ID] = true
		switch b.Kind {
		case "seated":
			if len(b.Rows) == 0 || len(b.Rows) > 100 || b.Capacity != 0 {
				return 0, fmt.Errorf("%w: bad seated block %q", ErrInvalid, b.ID)
			}
			n, err := validateRows(b.ID, b.Rows, true)
			if err != nil {
				return 0, err
			}
			total += n
		case "standing":
			if b.Rows != nil || b.Capacity < 1 || b.Capacity > 100_000 {
				return 0, fmt.Errorf("%w: bad standing block %q", ErrInvalid, b.ID)
			}
			total += b.Capacity
		default:
			return 0, fmt.Errorf("%w: unknown block kind %q", ErrInvalid, b.Kind)
		}
	}
	return total, nil
}

// validateRows checks a block's rows and returns how many seats exist.
func validateRows(block string, rows []Row, v2 bool) (int, error) {
	total := 0
	labels := map[string]bool{}
	for _, r := range rows {
		if r.Label == "" || len(r.Label) > 8 || labels[r.Label] || r.Seats < 1 || r.Seats > 200 {
			return 0, fmt.Errorf("%w: bad row %q in block %q", ErrInvalid, r.Label, block)
		}
		if !v2 && (r.Gaps != nil || r.Removed != nil) {
			return 0, fmt.Errorf("%w: gaps and removed seats are v2", ErrInvalid)
		}
		labels[r.Label] = true
		for _, g := range r.Gaps {
			if g < 1 || g >= r.Seats {
				return 0, fmt.Errorf("%w: aisle after seat %d in row %q", ErrInvalid, g, r.Label)
			}
		}
		removed := map[int]bool{}
		for _, n := range r.Removed {
			if n < 1 || n > r.Seats {
				return 0, fmt.Errorf("%w: removed seat %d beyond row %q", ErrInvalid, n, r.Label)
			}
			removed[n] = true
		}
		if len(removed) >= r.Seats {
			return 0, fmt.Errorf("%w: row %q has no seats left", ErrInvalid, r.Label)
		}
		total += r.Seats - len(removed)
	}
	return total, nil
}
