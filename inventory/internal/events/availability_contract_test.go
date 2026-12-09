package events

import (
	"bytes"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Producer side of inventory.availability.changed: what we emit, and the
// shared example the notifier tests with, both satisfy the schema.
func compileAvailability(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(load(t, "inventory.availability.changed.v1.schema.json")))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("availability.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("availability.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const someEvent = "e0000000-0000-4000-8000-000000000002"

func TestAvailabilityChangedSatisfiesSchema(t *testing.T) {
	s := compileAvailability(t)
	if err := validates(t, s, load(t, "examples/inventory.availability.changed.v1.json")); err != nil {
		t.Fatalf("shared example: %v", err)
	}
	now := time.Date(2027, 1, 10, 15, 4, 7, 123, time.UTC)
	for name, c := range map[string]AvailabilityChange{
		"seats and a zone":      {EventID: someEvent, Seq: 7, Seats: map[string]string{"platea-A-1": "sold"}, Zones: map[string]ZoneAvailable{"pista": {Available: 0}}},
		"seats only, nil zones": {EventID: someEvent, Seq: 1, Seats: map[string]string{"b-1": "available"}},
		"zones only, nil seats": {EventID: someEvent, Seq: 2, Zones: map[string]ZoneAvailable{"pista": {Available: 12}}},
	} {
		body, err := EncodeAvailabilityChanged(c, "c3d4e5f6-a7b8-4c9d-8e0f-1a2b3c4d5e6f", now)
		if err != nil {
			t.Fatal(err)
		}
		if err := validates(t, s, body); err != nil {
			t.Errorf("%s: %v\n%s", name, err, body)
		}
	}
}

func TestAvailabilityChangedSchemaRejectsWhatConsumersCannotApply(t *testing.T) {
	s := compileAvailability(t)
	now := time.Now()
	for name, c := range map[string]AvailabilityChange{
		"seq 0":         {EventID: someEvent, Seq: 0, Seats: map[string]string{"a": "held"}},
		"unknown state": {EventID: someEvent, Seq: 1, Seats: map[string]string{"a": "gone"}},
		"negative zone": {EventID: someEvent, Seq: 1, Zones: map[string]ZoneAvailable{"pista": {Available: -1}}},
		"not an event":  {EventID: "nope", Seq: 1},
	} {
		body, err := EncodeAvailabilityChanged(c, "c3d4e5f6-a7b8-4c9d-8e0f-1a2b3c4d5e6f", now)
		if err != nil {
			t.Fatal(err)
		}
		if validates(t, s, body) == nil {
			t.Errorf("%s: the schema accepted it", name)
		}
	}
}
