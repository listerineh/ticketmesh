// Package api serves inventory reads.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/listerineh/ticketmesh/inventory/internal/httpx"
	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

// Reader is what the API needs from the store.
type Reader interface {
	Summary(ctx context.Context, eventID string) (store.Summary, error)
	Ping(ctx context.Context) error
}

// Config of the API.
type Config struct {
	Lifecycle *httpx.Lifecycle
	// Consuming reports whether the NATS consumer is attached.
	Consuming func() bool
	Logger    *slog.Logger
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// New returns the HTTP handler.
func New(r Reader, cfg Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/inventory/events/{id}/seats", func(w http.ResponseWriter, req *http.Request) {
		id := req.PathValue("id")
		if !uuidRe.MatchString(id) {
			httpx.WriteError(w, req, http.StatusNotFound, "not_found", "no inventory for event "+id)
			return
		}
		sum, err := r.Summary(req.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			// Not an error state: the event may be unpublished, or published
			// and still on its way through the broker.
			httpx.WriteError(w, req, http.StatusNotFound, "not_found", "no inventory for event "+id+" (not published yet?)")
			return
		}
		if err != nil {
			cfg.Logger.ErrorContext(req.Context(), "summary", "err", err)
			httpx.WriteError(w, req, http.StatusInternalServerError, "internal", "internal error")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, sum)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, req *http.Request) {
		switch {
		case cfg.Lifecycle != nil && cfg.Lifecycle.Draining():
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
			return
		case cfg.Consuming != nil && !cfg.Consuming():
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "consumer not attached"})
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), time.Second)
		defer cancel()
		if err := r.Ping(ctx); err != nil {
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "database"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		httpx.WriteError(w, req, http.StatusNotFound, "route_not_found", "no route for "+req.URL.Path)
	})
	return mux
}
