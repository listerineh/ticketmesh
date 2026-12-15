package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Consumer side of catalog.event.published v2 (phase 12, layouts of blocks).

func compileV2(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(load(t, "catalog.event.published.v2.schema.json")))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("schema-v2.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("schema-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mutateV2(t *testing.T, f func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(load(t, "examples/catalog.event.published.v2.json"), &m)
	f(m)
	b, _ := json.Marshal(m)
	return b
}

func blocks(m map[string]any) []any {
	return data(m)["seatMap"].(map[string]any)["blocks"].([]any)
}

func firstRow(m map[string]any) map[string]any {
	return blocks(m)[0].(map[string]any)["rows"].([]any)[0].(map[string]any)
}

func TestV2SharedExampleSatisfiesSchemaAndDecodes(t *testing.T) {
	body := load(t, "examples/catalog.event.published.v2.json")
	if err := validates(t, compileV2(t), body); err != nil {
		t.Fatalf("shared example is not valid against the v2 schema: %v", err)
	}
	e, err := DecodeEventPublished(body)
	if err != nil {
		t.Fatalf("consumer cannot decode the producer's v2 example: %v", err)
	}
	if e.Type != EventPublishedV2Type || e.Data.Capacity != 142 || len(e.Data.SeatMap.Blocks) != 2 {
		t.Fatalf("decoded %+v", e.Data)
	}
	if l := e.Data.Limits; l == nil || l.MaxPerOrder == nil || *l.MaxPerOrder != 6 {
		t.Fatalf("limits = %+v", e.Data.Limits)
	}
	if b := e.Data.BusinessID; b == nil || *b != "c0000000-0000-4000-8000-000000000001" {
		t.Fatalf("businessId = %v", e.Data.BusinessID)
	}
}

func TestV2ConsumerRejectsWhatTheSchemaRejects(t *testing.T) {
	s := compileV2(t)
	cases := map[string]func(map[string]any){
		"unknown field":             func(m map[string]any) { data(m)["venue"] = "x" },
		"empty businessId":          func(m map[string]any) { data(m)["businessId"] = "" },
		"block name leaks":          func(m map[string]any) { blocks(m)[0].(map[string]any)["name"] = "Platea" },
		"standing without capacity": func(m map[string]any) { delete(blocks(m)[1].(map[string]any), "capacity") },
		"unknown block kind":        func(m map[string]any) { blocks(m)[1].(map[string]any)["kind"] = "boxes" },
		"both limits": func(m map[string]any) {
			data(m)["limits"] = map[string]any{"maxPerOrder": 2, "onePerAccount": true}
		},
		"sections in v2": func(m map[string]any) {
			data(m)["seatMap"].(map[string]any)["sections"] = []any{}
		},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			body := mutateV2(t, f)
			if validates(t, s, body) == nil {
				t.Fatal("schema accepted it; fix the case")
			}
			if _, err := DecodeEventPublished(body); !errors.Is(err, ErrInvalid) {
				t.Fatalf("consumer accepted a message the contract forbids: %v", err)
			}
		})
	}
}

// Rules the JSON Schema cannot express, checked by the consumer alone.
func TestV2RulesBeyondTheSchema(t *testing.T) {
	cases := map[string]struct {
		f    func(map[string]any)
		want string
	}{
		"capacity mismatch":         {func(m map[string]any) { data(m)["capacity"] = 143.0 }, "capacity 143"},
		"removed seat beyond row":   {func(m map[string]any) { firstRow(m)["removed"] = []any{13.0} }, "beyond row"},
		"aisle after the last seat": {func(m map[string]any) { firstRow(m)["gaps"] = []any{12.0} }, "aisle after seat 12"},
		"duplicate block id": {func(m map[string]any) {
			blocks(m)[1].(map[string]any)["id"] = "platea"
		}, "bad block"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeEventPublished(mutateV2(t, c.f))
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestV1MessagesCannotCarryV2Fields(t *testing.T) {
	body := mutate(t, func(m map[string]any) {
		data(m)["seatMap"].(map[string]any)["sections"].([]any)[0].(map[string]any)["rows"].([]any)[0].(map[string]any)["removed"] = []any{1.0}
	})
	if _, err := DecodeEventPublished(body); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a v1 message with removed seats was accepted: %v", err)
	}
}
