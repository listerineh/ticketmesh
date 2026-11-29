package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

type fakeReader struct {
	sum     store.Summary
	err     error
	pingErr error
}

func (f fakeReader) Summary(context.Context, string) (store.Summary, error) { return f.sum, f.err }
func (f fakeReader) Ping(context.Context) error                             { return f.pingErr }

const id = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestSeats(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	ok := New(fakeReader{sum: store.Summary{EventID: id, Capacity: 30, Total: 30, Available: 30}}, Config{Logger: quiet})
	if rec := get(ok, "/v1/inventory/events/"+id+"/seats"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"available":30`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if rec := get(ok, "/v1/inventory/events/not-a-uuid/seats"); rec.Code != 404 {
		t.Fatalf("bad id: %d", rec.Code)
	}
	missing := New(fakeReader{err: store.ErrNotFound}, Config{Logger: quiet})
	if rec := get(missing, "/v1/inventory/events/"+id+"/seats"); rec.Code != 404 {
		t.Fatalf("not materialised: %d", rec.Code)
	}
	broken := New(fakeReader{err: errors.New("boom")}, Config{Logger: quiet})
	if rec := get(broken, "/v1/inventory/events/"+id+"/seats"); rec.Code != 500 {
		t.Fatalf("store error: %d", rec.Code)
	}
}

func TestReadyzRequiresConsumerAndDatabase(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	consuming := false
	h := New(fakeReader{}, Config{Logger: quiet, Consuming: func() bool { return consuming }})
	if rec := get(h, "/readyz"); rec.Code != 503 {
		t.Fatalf("consumer detached: %d", rec.Code)
	}
	consuming = true
	if rec := get(h, "/readyz"); rec.Code != 200 {
		t.Fatalf("all good: %d", rec.Code)
	}
	dbDown := New(fakeReader{pingErr: errors.New("down")}, Config{Logger: quiet, Consuming: func() bool { return true }})
	if rec := get(dbDown, "/readyz"); rec.Code != 503 {
		t.Fatalf("database down: %d", rec.Code)
	}
}
