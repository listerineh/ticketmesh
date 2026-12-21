package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	EventUnpublishedSubject = "catalog.event.unpublished"
	EventUnpublishedType    = "ticketmesh.catalog.event.unpublished.v1"
)

// EventUnpublished is catalog.event.unpublished v1: an admin took the event
// off sale (C22, F6 slice b). Inventory closes it: no new holds, its open
// holds released, sold seats kept.
type EventUnpublished struct {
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
	} `json:"data"`
}

// TypeOf reads only a message's CloudEvents type, so one consumer can route
// both catalog messages. A body that is not a JSON object is ErrInvalid.
func TypeOf(body []byte) (string, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return head.Type, nil
}

// DecodeEventUnpublished parses and validates a message body; every error
// wraps ErrInvalid.
func DecodeEventUnpublished(body []byte) (EventUnpublished, error) {
	var e EventUnpublished
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return e, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return e, fmt.Errorf("%w: trailing data", ErrInvalid)
	}
	switch {
	case e.SpecVersion != "1.0" || e.Type != EventUnpublishedType || e.Source != "/catalog":
		return e, fmt.Errorf("%w: unexpected envelope %s %s %s", ErrInvalid, e.SpecVersion, e.Type, e.Source)
	case !uuidRe.MatchString(e.ID) || !uuidRe.MatchString(e.Data.EventID) || e.Subject != e.Data.EventID || !uuidRe.MatchString(e.Data.BusinessID):
		return e, fmt.Errorf("%w: bad ids", ErrInvalid)
	case e.DataContentType != "application/json" || e.Time.IsZero():
		return e, fmt.Errorf("%w: bad envelope metadata", ErrInvalid)
	case e.Data.Version < 2:
		return e, fmt.Errorf("%w: bad version %d", ErrInvalid, e.Data.Version)
	}
	return e, nil
}
