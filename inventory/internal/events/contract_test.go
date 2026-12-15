package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Consumer side of the contract: the producer's shared example must decode,
// and every fixture we test the consumer with must itself satisfy the schema
// (otherwise our tests would pass against messages the producer never sends).
var contracts = filepath.Join("..", "..", "..", "contracts", "events")

func load(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(contracts, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func compile(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(load(t, "catalog.event.published.v1.schema.json")))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("schema.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validates(t *testing.T, s *jsonschema.Schema, body []byte) error {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return err
	}
	return s.Validate(v)
}

func TestSharedExampleSatisfiesSchemaAndDecodes(t *testing.T) {
	s := compile(t)
	body := load(t, "examples/catalog.event.published.v1.json")
	if err := validates(t, s, body); err != nil {
		t.Fatalf("shared example is not valid against the schema: %v", err)
	}
	e, err := DecodeEventPublished(body)
	if err != nil {
		t.Fatalf("consumer cannot decode the producer's example: %v", err)
	}
	if e.Data.Capacity != 30 || len(e.Data.SeatMap.Sections) != 2 {
		t.Fatalf("decoded %+v", e.Data)
	}
}

// mutate returns the shared example with f applied.
func mutate(t *testing.T, f func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(load(t, "examples/catalog.event.published.v1.json"), &m)
	f(m)
	b, _ := json.Marshal(m)
	return b
}

func data(m map[string]any) map[string]any { return m["data"].(map[string]any) }

func TestConsumerRejectsWhatTheSchemaRejects(t *testing.T) {
	s := compile(t)
	cases := map[string]func(map[string]any){
		"unknown field":    func(m map[string]any) { data(m)["venue"] = "x" },
		"empty businessId": func(m map[string]any) { data(m)["businessId"] = "" },
		"future version":   func(m map[string]any) { m["type"] = "ticketmesh.catalog.event.published.v2" },
		"missing id":       func(m map[string]any) { delete(m, "id") },
		"lowercase money":  func(m map[string]any) { data(m)["currency"] = "usd" },
		"zero seats row": func(m map[string]any) {
			data(m)["seatMap"].(map[string]any)["sections"].([]any)[0].(map[string]any)["rows"].([]any)[0].(map[string]any)["seats"] = 0
		},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			body := mutate(t, f)
			if validates(t, s, body) == nil {
				t.Fatal("schema accepted it; fix the case")
			}
			if _, err := DecodeEventPublished(body); !errors.Is(err, ErrInvalid) {
				t.Fatalf("consumer accepted a message the contract forbids: %v", err)
			}
		})
	}
}

func TestCapacityMustMatchSeatMap(t *testing.T) {
	// Valid per the schema, but inconsistent: a producer bug we must not
	// materialise.
	body := mutate(t, func(m map[string]any) { data(m)["capacity"] = 31.0 })
	if err := validates(t, compile(t), body); err != nil {
		t.Fatalf("setup: %v", err)
	}
	_, err := DecodeEventPublished(body)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "capacity 31") {
		t.Fatalf("err = %v", err)
	}
}
