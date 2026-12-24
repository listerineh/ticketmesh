package psp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type sent struct {
	Type     string
	Livemode bool
	Data     struct{ Object map[string]any }
}

// event reads the next webhook, which must be of the given type.
func (f *fixture) event(kind string) map[string]any {
	f.t.Helper()
	d := f.next()
	var ev sent
	if err := json.Unmarshal(d.body, &ev); err != nil {
		f.t.Fatal(err)
	}
	if ev.Type != kind || ev.Livemode {
		f.t.Fatalf("got %s, want %s", d.body, kind)
	}
	return ev.Data.Object
}

// paid is a session paid with the given action, and its payment.
func (f *fixture) paid(action string) (intent string) {
	f.t.Helper()
	id := f.create()
	if resp, _ := f.press(id, action); resp.StatusCode != http.StatusSeeOther {
		f.t.Fatalf("%s: %d", action, resp.StatusCode)
	}
	return f.event("checkout.session.completed")["payment_intent"].(string)
}

func (f *fixture) refund(intent, idem string) (int, map[string]any) {
	f.t.Helper()
	return f.call("POST", "/v1/refunds", url.Values{"payment_intent": {intent}}, idem)
}

func (f *fixture) refundStatus(id string) any {
	f.t.Helper()
	status, r := f.call("GET", "/v1/refunds/"+id, nil, "")
	if status != http.StatusOK || r["id"] != id {
		f.t.Fatalf("read the refund: %d %v", status, r)
	}
	return r["status"]
}

func TestARefundIsAnnouncedAndCanBeRead(t *testing.T) {
	f := start(t)
	intent := f.paid("approve")
	_, r := f.refund(intent, "refund-1")
	if ev := f.event("refund.created"); ev["id"] != r["id"] || ev["status"] != "succeeded" || ev["payment_intent"] != intent {
		t.Fatalf("%v", ev)
	}
	if got := f.refundStatus(r["id"].(string)); got != "succeeded" {
		t.Fatalf("status %v", got)
	}
	// The same key makes no second refund, so there is nothing to tell.
	f.refund(intent, "refund-1")
	f.quiet()
	if status, body := f.call("GET", "/v1/refunds/re_none", nil, ""); status != http.StatusNotFound || errorCode(body) != "resource_missing" {
		t.Fatalf("%d %v", status, body)
	}
}

func TestARefundThatWaits(t *testing.T) {
	f := start(t)
	f.sb.settle = 100 * time.Millisecond
	intent := f.paid("approve_refund_waits")
	_, r := f.refund(intent, "refund-1")
	id := r["id"].(string)
	if r["status"] != "pending" || f.refundStatus(id) != "pending" {
		t.Fatalf("%v", r)
	}
	f.event("refund.created")
	if ev := f.event("refund.updated"); ev["id"] != id || ev["status"] != "succeeded" {
		t.Fatalf("%v", ev)
	}
	if got := f.refundStatus(id); got != "succeeded" {
		t.Fatalf("status %v", got)
	}
	// A key repeats its first answer, whatever happened since.
	if _, again := f.refund(intent, "refund-1"); again["id"] != id || again["status"] != "pending" {
		t.Fatalf("the same key: %v", again)
	}
	if status, again := f.refund(intent, "refund-2"); status != http.StatusBadRequest || errorCode(again) != "charge_already_refunded" {
		t.Fatalf("a second refund: %d %v", status, again)
	}
}

func TestARefundThatFailsCanBeMadeAgain(t *testing.T) {
	f := start(t)
	f.sb.settle = 50 * time.Millisecond
	intent := f.paid("approve_refund_fails")
	_, r := f.refund(intent, "refund-1")
	if r["status"] != "succeeded" {
		t.Fatalf("it fails after it succeeded: %v", r)
	}
	f.event("refund.created")
	if ev := f.event("refund.failed"); ev["id"] != r["id"] || ev["status"] != "failed" || ev["failure_reason"] == nil {
		t.Fatalf("%v", ev)
	}
	// The same key only repeats what it said. The money is ours again, so another key refunds it, for good.
	if _, again := f.refund(intent, "refund-1"); again["id"] != r["id"] || again["status"] != "succeeded" {
		t.Fatalf("the same key: %v", again)
	}
	status, second := f.refund(intent, "from-the-dashboard")
	if status != http.StatusOK || second["id"] == r["id"] || second["status"] != "succeeded" {
		t.Fatalf("again: %d %v", status, second)
	}
	f.event("refund.created")
	f.quiet()
}

func TestARefusalIsAnnounced(t *testing.T) {
	f := start(t)
	_, s := f.call("POST", "/v1/checkout/sessions", form("payment_intent_data[metadata][payment_id]", "pay-1"), "")
	id := s["id"].(string)
	f.press(id, "refuse")
	f.press(id, "refuse")
	first, second := f.event("payment_intent.payment_failed"), f.event("payment_intent.payment_failed")
	meta, _ := first["metadata"].(map[string]any)
	why, _ := first["last_payment_error"].(map[string]any)
	if meta["payment_id"] != "pay-1" || why["code"] != "card_declined" || first["status"] != "requires_payment_method" || first["amount"] != 125050.0 {
		t.Fatalf("%v", first)
	}
	// One payment behind the page, however many cards it takes; unpaid, it cannot be refunded.
	intent := first["id"].(string)
	if second["id"] != intent {
		t.Fatalf("two payments: %v %v", intent, second["id"])
	}
	if _, s := f.call("GET", "/v1/checkout/sessions/"+id, nil, ""); s["status"] != "open" || s["payment_status"] != "unpaid" {
		t.Fatalf("%v", s)
	}
	if status, _ := f.refund(intent, ""); status != http.StatusBadRequest {
		t.Fatalf("refunded what nobody paid: %d", status)
	}
	f.press(id, "approve")
	if paid := f.event("checkout.session.completed"); paid["payment_intent"] != intent {
		t.Fatalf("%v", paid)
	}
	// Closed: no card is tried any more.
	f.press(id, "refuse")
	f.quiet()
}

func TestThePageOffersNoTestAction(t *testing.T) {
	f := start(t)
	resp, err := http.Get(f.srv.URL + "/pay/" + f.create())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	shown, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(shown), "approve_") {
		t.Fatal("the page offers an action only for tests")
	}
}

func TestThePaymentsLastRefundIsListed(t *testing.T) {
	f := start(t)
	f.sb.settle = 50 * time.Millisecond
	intent := f.paid("approve_refund_fails")
	list := func(query string) (int, []any) {
		status, body := f.call("GET", "/v1/refunds?"+query, nil, "")
		data, _ := body["data"].([]any)
		return status, data
	}
	if status, data := list("limit=1&payment_intent=" + intent); status != http.StatusOK || len(data) != 0 {
		t.Fatalf("%d %v", status, data)
	}
	f.refund(intent, "refund-1")
	f.event("refund.created")
	f.event("refund.failed")
	_, second := f.refund(intent, "refund-2")
	status, data := list("limit=1&payment_intent=" + intent)
	if status != http.StatusOK || len(data) != 1 || data[0].(map[string]any)["id"] != second["id"] {
		t.Fatalf("%d %v, want %v", status, data, second["id"])
	}
	for _, query := range []string{"limit=1", "limit=5&payment_intent=" + intent, "limit=1&charge=ch_1&payment_intent=" + intent} {
		if status, _ := list(query); status != http.StatusBadRequest {
			t.Errorf("%s: %d", query, status)
		}
	}
}
