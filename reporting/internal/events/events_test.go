package events

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// example is a producer's shared example (contracts/events/examples), changed by edit.
func example(t *testing.T, name string, edit func(envelope, data map[string]any)) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "events", "examples", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(m, m["data"].(map[string]any))
	}
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	return b
}

func decode(t *testing.T, name string, edit func(envelope, data map[string]any)) any {
	t.Helper()
	m, err := Decode(example(t, name, edit))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	p, err := m.Payload()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return p
}

func TestDecodesTheSharedExamples(t *testing.T) {
	v2 := decode(t, "catalog.event.published.v2", nil).(Event)
	if v2.BusinessID != "c0000000-0000-4000-8000-000000000001" || v2.Currency != "USD" || len(v2.Blocks) != 2 {
		t.Fatalf("v2 = %+v", v2)
	}
	// Row A lacks seats 1 and 12, row B has all twelve.
	if platea := v2.Blocks[0]; len(platea.Seats) != 22 || platea.Seats[0] != "platea-A-2" || platea.PriceCents != 3500 {
		t.Fatalf("platea = %+v", platea)
	}
	if pista := v2.Blocks[1]; pista.Kind != "standing" || pista.Capacity != 120 {
		t.Fatalf("pista = %+v", pista)
	}
	v1 := decode(t, "catalog.event.published.v1", nil).(Event)
	if v1.BusinessID != "" || len(v1.Blocks) != 2 || v1.Blocks[0].Kind != "seated" || len(v1.Blocks[0].Seats) != 22 {
		t.Fatalf("v1 = %+v", v1)
	}
	order := Order{EventID: "7c9e6679-7425-40de-944b-e07fc1f90ae7", SeatIDs: []string{"platea-A-1", "platea-A-2"}, TotalCents: 10000, Currency: "USD"}
	for _, name := range []string{"orders.order.paid.v1", "orders.order.refunded.v1"} {
		if got := decode(t, name, nil); !reflect.DeepEqual(got, order) {
			t.Errorf("%s = %+v", name, got)
		}
	}
	if got := decode(t, "orders.refund.requested.v1", nil); got != (RefundRequest{10000, "USD", "hold_lapsed"}) {
		t.Errorf("refund request = %+v", got)
	}
	if got := decode(t, "payments.payment.failed.v1", nil); got != (FailedPayment{"6e3b2a1c-9d8f-5a4b-8c7d-1e2f3a4b5c6d", "declined"}) {
		t.Errorf("failed payment = %+v", got)
	}
	if got := decode(t, "payments.payment.refund_failed.v1", nil); got != (RefundNews{10000, "USD", true}) {
		t.Errorf("failed refund = %+v", got)
	}
	if got := decode(t, "payments.payment.refunded.v1", nil); got != (RefundNews{10000, "USD", false}) {
		t.Errorf("refund made = %+v", got)
	}
	if got := decode(t, "payments.payment.attempt_refused.v1", nil); got != (RefusedAttempt{"declined"}) {
		t.Errorf("refused attempt = %+v", got)
	}
}

func TestPlacesAndFreeOrdersCount(t *testing.T) {
	o := decode(t, "orders.order.paid.v1", func(_, d map[string]any) {
		d["seatIds"], d["totalCents"] = []string{}, 0
		d["zones"] = []any{map[string]any{"zoneId": "pista", "quantity": 3, "priceCents": 1500}}
		delete(d, "paymentId")
	}).(Order)
	if o.Tickets() != 3 || o.TotalCents != 0 {
		t.Fatalf("%+v", o)
	}
}

func TestTheBuyerIsNotKept(t *testing.T) {
	for _, name := range []string{"orders.order.paid.v1", "orders.order.refunded.v1"} {
		body := example(t, name, nil)
		if !strings.Contains(string(body), "buyerId") {
			t.Fatalf("%s names no buyer, so this test proves nothing", name)
		}
		m, err := Decode(body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(m.Data), "buyerId") || !strings.Contains(string(m.Data), "totalCents") {
			t.Errorf("%s keeps %s", name, m.Data)
		}
	}
}

func TestAFieldItDoesNotReadDoesNotStopIt(t *testing.T) {
	decode(t, "orders.order.paid.v1", func(e, d map[string]any) { e["later"], d["later"] = true, "anything" })
}

func TestRefusesWhatItCannotCount(t *testing.T) {
	other := "00000000-0000-4000-8000-000000000001"
	block := func(d map[string]any, i int) map[string]any {
		return d["seatMap"].(map[string]any)["blocks"].([]any)[i].(map[string]any)
	}
	for name, c := range map[string]struct {
		example string
		edit    func(e, d map[string]any)
	}{
		"another type":        {"orders.order.paid.v1", func(e, _ map[string]any) { e["type"] = "ticketmesh.orders.order.placed.v1" }},
		"another source":      {"orders.order.paid.v1", func(e, _ map[string]any) { e["source"] = "/payments" }},
		"a bad id":            {"orders.order.paid.v1", func(e, _ map[string]any) { e["id"] = "x" }},
		"no time":             {"orders.order.paid.v1", func(e, _ map[string]any) { delete(e, "time") }},
		"no data":             {"orders.order.paid.v1", func(e, _ map[string]any) { delete(e, "data") }},
		"another order":       {"orders.order.paid.v1", func(e, _ map[string]any) { e["subject"] = other }},
		"a negative total":    {"orders.order.paid.v1", func(_, d map[string]any) { d["totalCents"] = -1 }},
		"no total":            {"orders.order.paid.v1", func(_, d map[string]any) { delete(d, "totalCents") }},
		"no tickets":          {"orders.order.paid.v1", func(_, d map[string]any) { d["seatIds"] = []string{} }},
		"a bad currency":      {"orders.order.refunded.v1", func(_, d map[string]any) { d["currency"] = "usd" }},
		"another event":       {"catalog.event.published.v2", func(e, _ map[string]any) { e["subject"] = other }},
		"no blocks":           {"catalog.event.published.v2", func(_, d map[string]any) { d["seatMap"] = map[string]any{} }},
		"an unknown kind":     {"catalog.event.published.v2", func(_, d map[string]any) { block(d, 0)["kind"] = "boxes" }},
		"a zone of no places": {"catalog.event.published.v2", func(_, d map[string]any) { block(d, 1)["capacity"] = 0 }},
		"a block of no seats": {"catalog.event.published.v2", func(_, d map[string]any) { block(d, 0)["rows"] = []any{} }},
		"an unknown cause":    {"orders.refund.requested.v1", func(_, d map[string]any) { d["reason"] = "whim" }},
		"an unknown reason":   {"payments.payment.failed.v1", func(_, d map[string]any) { d["reason"] = "whim" }},
		"a detailed refusal":  {"payments.payment.attempt_refused.v1", func(_, d map[string]any) { d["reason"] = "stolen_card" }},
		"another refusal":     {"payments.payment.attempt_refused.v1", func(e, _ map[string]any) { e["subject"] = other }},
		"another refund":      {"payments.payment.refund_failed.v1", func(e, _ map[string]any) { e["subject"] = other }},
		"a refund of nothing": {"payments.payment.refund_failed.v1", func(_, d map[string]any) { delete(d, "amountCents") }},
	} {
		if _, err := Decode(example(t, c.example, c.edit)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := Decode([]byte("not json")); !errors.Is(err, ErrInvalid) {
		t.Errorf("not json: %v", err)
	}
}

func TestARepublishOnlyAdds(t *testing.T) {
	first := Event{Currency: "USD", Blocks: []Block{
		{ID: "platea", Kind: "seated", PriceCents: 3500, Seats: []string{"platea-A-1", "platea-A-2"}},
		{ID: "pista", Kind: "standing", PriceCents: 1500, Capacity: 100},
	}}
	second := Event{BusinessID: "b", Currency: "USD", Blocks: []Block{
		{ID: "palco", Kind: "seated", PriceCents: 9000, Seats: []string{"palco-A-1"}},
		{ID: "platea", Kind: "seated", PriceCents: 9999, Seats: []string{"platea-A-2", "platea-A-3"}},
		{ID: "pista", Kind: "standing", PriceCents: 9999, Capacity: 500},
	}}
	want := Event{BusinessID: "b", Currency: "USD", Blocks: []Block{
		{ID: "platea", Kind: "seated", PriceCents: 3500, Capacity: 3, Seats: []string{"platea-A-1", "platea-A-2", "platea-A-3"}},
		{ID: "pista", Kind: "standing", PriceCents: 1500, Capacity: 100},
		{ID: "palco", Kind: "seated", PriceCents: 9000, Capacity: 1, Seats: []string{"palco-A-1"}},
	}}
	if got := Merge([]Event{first, second}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if len(first.Blocks[0].Seats) != 2 {
		t.Fatal("Merge changed its input")
	}
}
