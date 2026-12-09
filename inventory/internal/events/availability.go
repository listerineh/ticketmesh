package events

import (
	"encoding/json"
	"time"
)

const (
	// AvailabilityChangedSubject is published on core NATS after each change
	// to an event's seats or zones commits (C3): best effort, never durable.
	AvailabilityChangedSubject = "inventory.availability.changed"
	AvailabilityChangedType    = "ticketmesh.inventory.availability.changed.v1"
)

// ZoneAvailable is a standing zone's free places after the change.
type ZoneAvailable struct {
	Available int `json:"available"`
}

// AvailabilityChange is the data of inventory.availability.changed v1: what
// changed, as absolute states, and its number in the event's sequence.
type AvailabilityChange struct {
	EventID string                   `json:"eventId"`
	Seq     int64                    `json:"seq"`
	Seats   map[string]string        `json:"seats"`
	Zones   map[string]ZoneAvailable `json:"zones"`
}

// EncodeAvailabilityChanged wraps a change in its CloudEvents envelope.
func EncodeAvailabilityChanged(c AvailabilityChange, id string, now time.Time) ([]byte, error) {
	if c.Seats == nil {
		c.Seats = map[string]string{}
	}
	if c.Zones == nil {
		c.Zones = map[string]ZoneAvailable{}
	}
	return json.Marshal(struct {
		SpecVersion     string             `json:"specversion"`
		ID              string             `json:"id"`
		Type            string             `json:"type"`
		Source          string             `json:"source"`
		Time            string             `json:"time"`
		Subject         string             `json:"subject"`
		DataContentType string             `json:"datacontenttype"`
		Data            AvailabilityChange `json:"data"`
	}{"1.0", id, AvailabilityChangedType, "/inventory", now.UTC().Format(time.RFC3339Nano), c.EventID, "application/json", c})
}
