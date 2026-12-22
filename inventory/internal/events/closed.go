package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"
)

const (
	EventUnpublishedSubject = "catalog.event.unpublished"
	EventUnpublishedType    = "ticketmesh.catalog.event.unpublished.v1"
	EventCancelledSubject   = "catalog.event.cancelled"
	EventCancelledType      = "ticketmesh.catalog.event.cancelled.v1"
)

// EventClosed is either message that takes an event off sale:
// catalog.event.unpublished v1 (C22, F6 slice b) or catalog.event.cancelled
// v1 (C23, slice c). Inventory does the same for both: no new holds, the open
// ones released, sold seats kept. Only a later publish reopens an event, and
// catalog never publishes a cancelled one.
type EventClosed struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	Source          string    `json:"source"`
	Time            time.Time `json:"time"`
	Subject         string    `json:"subject"`
	DataContentType string    `json:"datacontenttype"`
	Data            struct {
		EventID    string `json:"eventId"`
		BusinessID string `json:"businessId"`
		Version    int    `json:"version"`
		// Reason: only a cancel has one; it is for the buyers (orders reads it).
		Reason *string `json:"reason"`
	} `json:"data"`
}

// TypeOf reads only a message's CloudEvents type, so one consumer can route
// every catalog message. A body that is not a JSON object is ErrInvalid.
func TypeOf(body []byte) (string, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return head.Type, nil
}

// DecodeEventClosed parses and validates a message body of either type;
// every error wraps ErrInvalid.
func DecodeEventClosed(body []byte) (EventClosed, error) {
	var e EventClosed
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return e, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return e, fmt.Errorf("%w: trailing data", ErrInvalid)
	}
	cancelled := e.Type == EventCancelledType
	switch {
	case e.SpecVersion != "1.0" || (e.Type != EventUnpublishedType && !cancelled) || e.Source != "/catalog":
		return e, fmt.Errorf("%w: unexpected envelope %s %s %s", ErrInvalid, e.SpecVersion, e.Type, e.Source)
	case !uuidRe.MatchString(e.ID) || !uuidRe.MatchString(e.Data.EventID) || e.Subject != e.Data.EventID || !uuidRe.MatchString(e.Data.BusinessID):
		return e, fmt.Errorf("%w: bad ids", ErrInvalid)
	case e.DataContentType != "application/json" || e.Time.IsZero():
		return e, fmt.Errorf("%w: bad envelope metadata", ErrInvalid)
	case e.Data.Version < 2:
		return e, fmt.Errorf("%w: bad version %d", ErrInvalid, e.Data.Version)
	case cancelled != (e.Data.Reason != nil):
		return e, fmt.Errorf("%w: a cancel has a reason, an unpublish has none", ErrInvalid)
	case cancelled && (*e.Data.Reason == "" || utf8.RuneCountInString(*e.Data.Reason) > 500):
		return e, fmt.Errorf("%w: reason is 1 to 500 characters", ErrInvalid)
	}
	return e, nil
}
