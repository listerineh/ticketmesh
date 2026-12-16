package events

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The producer's shared examples (contracts/events/examples) decode here too.
func example(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "events", "examples", name))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func encode(t *testing.T, m map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDecodesTheSharedExamples(t *testing.T) {
	v2, err := DecodeEventPublished(encode(t, example(t, "catalog.event.published.v2.json")))
	if err != nil {
		t.Fatal(err)
	}
	want := Published{
		MessageID:  "5f1d2a8e-6c3b-4d7a-9e21-0b8c4f6a2d19",
		EventID:    "7c9e6679-7425-40de-944b-e07fc1f90ae8",
		BusinessID: "c0000000-0000-4000-8000-000000000001",
		Slug:       "sample-band-live",
		Currency:   "USD",
	}
	if v2 != want {
		t.Fatalf("v2 = %+v, want %+v", v2, want)
	}
	// The v1 example predates businesses: no owner, still valid.
	v1, err := DecodeEventPublished(encode(t, example(t, "catalog.event.published.v1.json")))
	if err != nil {
		t.Fatal(err)
	}
	if v1.BusinessID != "" || v1.EventID == "" {
		t.Fatalf("v1 = %+v", v1)
	}
}

func TestIgnoresFieldsItDoesNotRead(t *testing.T) {
	m := example(t, "catalog.event.published.v2.json")
	m["data"].(map[string]any)["somethingNew"] = true
	m["data"].(map[string]any)["seatMap"] = "a shape promotions never reads"
	if _, err := DecodeEventPublished(encode(t, m)); err != nil {
		t.Fatalf("a field promotions does not read stopped it: %v", err)
	}
}

func TestRefusesWhatItCannotTrust(t *testing.T) {
	cases := map[string]func(m map[string]any){
		"another type":     func(m map[string]any) { m["type"] = "ticketmesh.orders.order.paid.v1" },
		"another source":   func(m map[string]any) { m["source"] = "/orders" },
		"a bad event id":   func(m map[string]any) { m["data"].(map[string]any)["eventId"] = "x" },
		"subject mismatch": func(m map[string]any) { m["subject"] = "5f1d2a8e-6c3b-4d7a-9e21-0b8c4f6a2d19" },
		"empty businessId": func(m map[string]any) { m["data"].(map[string]any)["businessId"] = "" },
		"long businessId": func(m map[string]any) {
			m["data"].(map[string]any)["businessId"] = string(make([]byte, 129))
		},
		"businessId not a string": func(m map[string]any) { m["data"].(map[string]any)["businessId"] = 7 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := example(t, "catalog.event.published.v2.json")
			mutate(m)
			if _, err := DecodeEventPublished(encode(t, m)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
	if _, err := DecodeEventPublished([]byte("{")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("broken JSON: err = %v", err)
	}
}

func TestASlugThatIsNotAnAddressIsRefused(t *testing.T) {
	for _, slug := range []any{"Sample Night", "", "-night", nil} {
		m := example(t, "catalog.event.published.v2.json")
		m["data"].(map[string]any)["slug"] = slug
		if _, err := DecodeEventPublished(encode(t, m)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("slug %v: %v, want ErrInvalid", slug, err)
		}
	}
}

func TestDecodesTheOrdersThatEndUnpaid(t *testing.T) {
	for _, name := range []string{"orders.order.cancelled.v1.json", "orders.order.expired.v1.json"} {
		m := example(t, name)
		o, err := DecodeOrderEnded(encode(t, m))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		data := m["data"].(map[string]any)
		if o.OrderID != data["orderId"] || o.MessageID != m["id"] {
			t.Fatalf("%s: %+v", name, o)
		}
	}
}

func TestDecodesAPaidOrderAndItsReferral(t *testing.T) {
	m := example(t, "orders.order.paid.v1.json")
	o, err := DecodeOrderEnded(encode(t, m))
	if err != nil || !o.Paid || o.Referral != nil || o.PaidAt.IsZero() {
		t.Fatalf("without a code: %+v %v", o, err)
	}
	m["data"].(map[string]any)["referral"] = map[string]any{"code": "RADIO-K7Q", "tickets": 2, "discountCents": 2000}
	o, err = DecodeOrderEnded(encode(t, m))
	if err != nil || o.Referral == nil || *o.Referral != (Referral{Code: "RADIO-K7Q", Tickets: 2, DiscountCents: 2000}) {
		t.Fatalf("with a code: %+v %v", o, err)
	}
	m["data"].(map[string]any)["referral"] = map[string]any{"code": "RADIO-K7Q", "tickets": 0, "discountCents": 0}
	if _, err := DecodeOrderEnded(encode(t, m)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no tickets: %v", err)
	}
}

func TestRefusesAPublishedEventWithoutACurrency(t *testing.T) {
	for _, c := range []any{nil, "usd", "DOLLARS"} {
		m := example(t, "catalog.event.published.v2.json")
		m["data"].(map[string]any)["currency"] = c
		if _, err := DecodeEventPublished(encode(t, m)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("currency %v: %v, want ErrInvalid", c, err)
		}
	}
}

func TestRefusesAnOrderMessageItCannotTrust(t *testing.T) {
	for name, change := range map[string]func(m map[string]any){
		"a placed order":     func(m map[string]any) { m["type"] = "ticketmesh.orders.order.placed.v1" },
		"another source":     func(m map[string]any) { m["source"] = "/payments" },
		"subject not the id": func(m map[string]any) { m["subject"] = "7c9e6679-7425-40de-944b-e07fc1f90ae8" },
		"an order id not a uuid": func(m map[string]any) {
			m["data"].(map[string]any)["orderId"] = "x"
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := example(t, "orders.order.cancelled.v1.json")
			change(m)
			if _, err := DecodeOrderEnded(encode(t, m)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
}
