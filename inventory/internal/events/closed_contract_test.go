package events

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The two messages that take an event off sale, each with its own schema and example.
var closing = []struct{ name, typ string }{
	{"catalog.event.unpublished.v1", EventUnpublishedType},
	{"catalog.event.cancelled.v1", EventCancelledType},
}

func compileClosing(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(load(t, name+".schema.json")))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("closing.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("closing.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClosingExamplesSatisfyTheirSchemaAndDecode(t *testing.T) {
	for _, m := range closing {
		t.Run(m.name, func(t *testing.T) {
			body := load(t, "examples/"+m.name+".json")
			if err := validates(t, compileClosing(t, m.name), body); err != nil {
				t.Fatalf("example breaks the schema: %v", err)
			}
			e, err := DecodeEventClosed(body)
			if err != nil {
				t.Fatal(err)
			}
			if e.Data.EventID != e.Subject || e.Data.Version != 3 || e.Time.IsZero() {
				t.Fatalf("decoded %+v", e)
			}
			if typ, err := TypeOf(body); err != nil || typ != m.typ {
				t.Fatalf("TypeOf = %q, %v", typ, err)
			}
		})
	}
}

func TestClosingRejectsWhatTheSchemaRejects(t *testing.T) {
	for _, m := range closing {
		good := string(load(t, "examples/"+m.name+".json"))
		s := compileClosing(t, m.name)
		bad := map[string]string{
			"another type":    strings.Replace(good, m.typ, EventPublishedType, 1),
			"subject differs": strings.Replace(good, `"subject": "e0000000`, `"subject": "f0000000`, 1),
			"version 1":       strings.Replace(good, `"version": 3`, `"version": 1`, 1),
			"unknown field":   strings.Replace(good, `"version": 3`, `"version": 3, "extra": true`, 1),
			"not json":        "nope",
		}
		if m.typ == EventCancelledType {
			i, j := strings.Index(good, `"reason": "`), strings.LastIndex(good, `"`)
			with := func(reason string) string { return good[:i] + `"reason": "` + reason + good[j:] }
			bad["empty reason"] = with("")
			bad["long reason"] = with(strings.Repeat("é", 501))
			bad["no reason"] = strings.Replace(good, m.typ, EventUnpublishedType, 1) // an unpublish with one
			if _, err := DecodeEventClosed([]byte(with(strings.Repeat("é", 500)))); err != nil {
				t.Errorf("500 accented characters are within the limit: %v", err)
			}
		} else {
			bad["a cancel without a reason"] = strings.Replace(good, m.typ, EventCancelledType, 1)
		}
		for name, body := range bad {
			if _, err := DecodeEventClosed([]byte(body)); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s, %s: decoded, want ErrInvalid", m.name, name)
			}
			// subject == eventId is a rule the schema cannot express, as for the published message.
			if name != "not json" && name != "subject differs" && validates(t, s, []byte(body)) == nil {
				t.Errorf("%s, %s: the schema accepts it, so the decoder must not be stricter", m.name, name)
			}
		}
	}
}
