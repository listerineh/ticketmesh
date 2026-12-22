package consumer

import (
	"regexp"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

var letterAt = time.Date(2026, 12, 22, 15, 45, 0, 123456789, time.UTC)

func TestALetterIsReadWhateverItsBody(t *testing.T) {
	h := nats.Header{errorHeader: {"provider \xc3unavailable\x00"}, originalHeader: {"orders.refund.requested"}}
	l, ok := letterOf("dlq.payments-refunds.orders.refund.requested", h, example(t, "orders.refund.requested.v1.json"), 7, letterAt)
	if !ok || l.Consumer != "payments-refunds" || l.Subject != "orders.refund.requested" || l.Error != "provider unavailable" || l.Retries != 0 || l.Sequence != 7 {
		t.Fatalf("%+v %v", l, ok)
	}
	if l.MessageID == "" || l.OrderID == "" || l.EventID != "" {
		t.Errorf("ids: %+v", l)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(l.ID) {
		t.Errorf("not a UUID: %s", l.ID)
	}
	h.Set(retriesHeader, "2")
	for _, body := range []string{"", "not JSON", `[]`, `{"id":7,"data":"x"}`, `{"id":"nope","data":{"orderId":null,"eventId":{}}}`} {
		l, ok := letterOf("dlq.notifier.orders.order.paid", h, []byte(body), 7, letterAt)
		if !ok || l.MessageID+l.OrderID+l.EventID != "" || l.Retries != 2 {
			t.Errorf("%q: %+v %v", body, l, ok)
		}
	}
	for _, subject := range []string{"dlq.", "dlq.notifier", "dlq..orders", "orders.order.paid"} {
		if l, ok := letterOf(subject, h, nil, 7, letterAt); ok {
			t.Errorf("%s read as %+v", subject, l)
		}
	}
}

func TestALettersIDIsItsPlaceInTheStream(t *testing.T) {
	id := letterID(7, letterAt)
	if id != letterID(7, letterAt) || id == letterID(8, letterAt) || id == letterID(7, letterAt.Add(time.Second)) {
		t.Error("the id must follow the sequence and the time, and nothing else")
	}
}

func TestALetterIsSentAgainAsItWas(t *testing.T) {
	stored := nats.Header{errorHeader: {"down"}, originalHeader: {"orders.order.paid"}, retriesHeader: {"1"}, "traceparent": {"00-a-b-01"}}
	body := example(t, "orders.order.paid.v1.json")
	l, _ := letterOf("dlq.notifier.orders.order.paid", stored, body, 7, letterAt)
	m := again(&jetstream.RawStreamMsg{Header: stored, Data: body}, l)
	if m.Subject != "orders.order.paid" || string(m.Data) != string(body) {
		t.Errorf("sent %s %s", m.Subject, m.Data)
	}
	if m.Header.Get("traceparent") != "00-a-b-01" || m.Header.Get(retriesHeader) != "2" || m.Header.Get(nats.MsgIdHdr) != "retry-"+l.ID {
		t.Errorf("headers %v", m.Header)
	}
	if len(m.Header.Values(errorHeader))+len(m.Header.Values(originalHeader)) != 0 {
		t.Errorf("the old failure went along: %v", m.Header)
	}
}
