package middleware

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestDeadlineIsSetAndForwarded(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	var got http.Header
	var hasDeadline bool
	var ctxDeadline time.Time
	h := Deadline(3*time.Second, func() time.Time { return now })(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		ctxDeadline, hasDeadline = r.Context().Deadline()
	}))

	r := httptest.NewRequest(http.MethodPost, "/v1/orders", nil)
	r.Header.Set(DeadlineHeader, "1") // a client trying to choose our budget
	h.ServeHTTP(httptest.NewRecorder(), r)
	want := now.Add(3 * time.Second)
	if got.Get(DeadlineHeader) != strconv.FormatInt(want.UnixMilli(), 10) {
		t.Fatalf("header %q, want %d", got.Get(DeadlineHeader), want.UnixMilli())
	}
	if !hasDeadline || !ctxDeadline.Equal(want) {
		t.Fatalf("context deadline %v", ctxDeadline)
	}
}

func TestWebSocketUpgradesHaveNoDeadline(t *testing.T) {
	var got http.Header
	var hasDeadline bool
	h := Deadline(time.Second, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, hasDeadline = r.Context().Deadline()
	}))
	r := httptest.NewRequest(http.MethodGet, "/v1/notifications/ws", nil)
	r.Header.Set("Connection", "keep-alive, Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set(DeadlineHeader, "1")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if hasDeadline || got.Get(DeadlineHeader) != "" {
		t.Fatalf("an upgrade must stay open: deadline=%v header=%q", hasDeadline, got.Get(DeadlineHeader))
	}
}
