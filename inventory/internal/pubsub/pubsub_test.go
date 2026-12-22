package pubsub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/listerineh/ticketmesh/inventory/internal/consumer"
)

const subject = "catalog.event.published"

func envelope(t *testing.T, subj string, data []byte, attempt int) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"message": map[string]any{
			"data":       base64.StdEncoding.EncodeToString(data),
			"attributes": map[string]string{"subject": subj, "traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
			"messageId":  "42",
		},
		"deliveryAttempt": attempt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParse(t *testing.T) {
	p, err := Parse(envelope(t, subject, []byte(`{"id":"1"}`), 3))
	if err != nil || p.Subject != subject || string(p.Data) != `{"id":"1"}` || p.Attempt != 3 || p.MessageID != "42" {
		t.Fatalf("got %+v, %v", p, err)
	}
	if p, _ := Parse(envelope(t, subject, nil, 0)); p.Attempt != 1 {
		t.Fatalf("no dead-letter policy means attempt 1, got %d", p.Attempt)
	}
	for _, bad := range []string{`{}`, `{"message":{}}`, `{"message":{"data":"!!","attributes":{"subject":"x"}}}`, `nope`} {
		if _, err := Parse([]byte(bad)); !errors.Is(err, ErrBadPush) {
			t.Fatalf("%s: want ErrBadPush, got %v", bad, err)
		}
	}
}

func push(t *testing.T, h http.Handler, body []byte, caller string) int {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/internal/pubsub/inventory-catalog", strings.NewReader(string(body)))
	r.SetPathValue("subscription", "inventory-catalog")
	if caller != "" {
		r.Header.Set("X-User-Id", caller)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

const google = "google:pubsub-push@p.iam.gserviceaccount.com"

func TestPushMapsOutcomes(t *testing.T) {
	for _, c := range []struct {
		outcome consumer.Outcome
		status  int
	}{{consumer.Ack, 204}, {consumer.Retry, 503}, {consumer.Poison, 422}} {
		var got []byte
		h := PushHandler([]string{subject}, func(_ context.Context, body []byte) consumer.Result {
			got = body
			return consumer.Result{Outcome: c.outcome, MessageID: "m"}
		}, slog.New(slog.DiscardHandler))
		if s := push(t, h, envelope(t, subject, []byte(`{"id":"1"}`), 2), google); s != c.status {
			t.Fatalf("outcome %v: status %d, want %d", c.outcome, s, c.status)
		}
		if string(got) != `{"id":"1"}` {
			t.Fatalf("the processor must get the decoded event, got %q", got)
		}
	}
}

func TestPushRefusesStrangersAndStrangeMessages(t *testing.T) {
	called := false
	h := PushHandler([]string{subject}, func(context.Context, []byte) consumer.Result { called = true; return consumer.Result{} }, slog.New(slog.DiscardHandler))
	if s := push(t, h, envelope(t, subject, []byte(`{}`), 1), ""); s != 401 {
		t.Fatalf("no caller: %d", s)
	}
	if s := push(t, h, envelope(t, subject, []byte(`{}`), 1), "user-1"); s != 401 {
		t.Fatalf("a user: %d", s)
	}
	if s := push(t, h, envelope(t, "orders.order.placed", []byte(`{}`), 1), google); s != 422 {
		t.Fatalf("a misrouted subscription is poison: %d", s)
	}
	if s := push(t, h, []byte(`{}`), google); s != 422 {
		t.Fatalf("not an envelope: %d", s)
	}
	if called {
		t.Fatal("none of these may reach the processor")
	}
}

func TestTick(t *testing.T) {
	h := TickHandler(func(context.Context) (map[string]int, error) { return map[string]int{"expired": 3}, nil }, slog.New(slog.DiscardHandler))
	r := httptest.NewRequest(http.MethodPost, "/internal/tick", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("no caller: %d", w.Code)
	}
	r.Header.Set("X-User-Id", google)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"expired":3}` {
		t.Fatalf("tick: %d %s", w.Code, w.Body)
	}
	failing := TickHandler(func(context.Context) (map[string]int, error) { return nil, errors.New("db down") }, slog.New(slog.DiscardHandler))
	w = httptest.NewRecorder()
	failing.ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatalf("a failed tick: %d", w.Code)
	}
}

func TestPushTakesEverySubjectInventoryConsumes(t *testing.T) {
	h := PushHandler(consumer.Subjects, func(context.Context, []byte) consumer.Result {
		return consumer.Result{Outcome: consumer.Ack}
	}, slog.New(slog.DiscardHandler))
	for _, subj := range []string{"catalog.event.published", "catalog.event.unpublished", "catalog.event.cancelled"} {
		if s := push(t, h, envelope(t, subj, []byte(`{}`), 1), google); s != 204 {
			t.Fatalf("%s: status %d", subj, s)
		}
	}
}
