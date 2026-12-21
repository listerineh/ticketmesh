package events

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func compileUnpublished(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(load(t, "catalog.event.unpublished.v1.schema.json")))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("unpublished.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("unpublished.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestUnpublishedExampleSatisfiesSchemaAndDecodes(t *testing.T) {
	body := load(t, "examples/catalog.event.unpublished.v1.json")
	if err := validates(t, compileUnpublished(t), body); err != nil {
		t.Fatalf("example breaks the schema: %v", err)
	}
	e, err := DecodeEventUnpublished(body)
	if err != nil {
		t.Fatal(err)
	}
	if e.Data.EventID != e.Subject || e.Data.Version != 3 || e.Time.IsZero() {
		t.Fatalf("decoded %+v", e)
	}
	if typ, err := TypeOf(body); err != nil || typ != EventUnpublishedType {
		t.Fatalf("TypeOf = %q, %v", typ, err)
	}
}

func TestUnpublishedRejectsWhatTheSchemaRejects(t *testing.T) {
	good := string(load(t, "examples/catalog.event.unpublished.v1.json"))
	s := compileUnpublished(t)
	for name, body := range map[string]string{
		"another type":    strings.Replace(good, ".unpublished.v1", ".published.v1", 1),
		"subject differs": strings.Replace(good, `"subject": "e0000000`, `"subject": "f0000000`, 1),
		"version 1":       strings.Replace(good, `"version": 3`, `"version": 1`, 1),
		"unknown field":   strings.Replace(good, `"version": 3`, `"version": 3, "extra": true`, 1),
		"not json":        "nope",
	} {
		if _, err := DecodeEventUnpublished([]byte(body)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: decoded, want ErrInvalid", name)
		}
		// subject == eventId is a rule the schema cannot express, as for the published message.
		if name != "not json" && name != "subject differs" && validates(t, s, []byte(body)) == nil {
			t.Errorf("%s: the schema accepts it, so the decoder must not be stricter", name)
		}
	}
}
