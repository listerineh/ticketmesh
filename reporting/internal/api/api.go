// Package api serves reporting's health and, from slice (d)'s task d3, its reads (C26). The auth
// sidecar in front verifies the token and the role.
package api

import (
	"context"
	"net/http"
	"time"

	"github.com/listerineh/ticketmesh/reporting/internal/httpx"
)

// Store is what the API needs.
type Store interface {
	Ping(ctx context.Context) error
}

// Config of the API.
type Config struct {
	Lifecycle *httpx.Lifecycle
	// Consuming reports whether every NATS consumer is attached.
	Consuming func() bool
}

// New returns the HTTP handler.
func New(s Store, cfg Config) http.Handler {
	a := &api{s: s, cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", a.readyz)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, r, http.StatusNotFound, "route_not_found", "no route for "+r.URL.Path)
	})
	return mux
}

type api struct {
	s   Store
	cfg Config
}

func (a *api) readyz(w http.ResponseWriter, r *http.Request) {
	switch {
	case a.cfg.Lifecycle != nil && a.cfg.Lifecycle.Draining():
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	case a.cfg.Consuming != nil && !a.cfg.Consuming():
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "consumer not attached"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := a.s.Ping(ctx); err != nil {
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "database"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
