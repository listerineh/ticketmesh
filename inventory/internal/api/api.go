// Package api serves inventory: seat availability (public) and seat holds
// (buyers). The auth sidecar in front sets X-User-Id after verifying the
// token and the route's role; handlers trust only that header.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/listerineh/ticketmesh/inventory/internal/httpx"
	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

// Store is what the API needs.
type Store interface {
	Summary(ctx context.Context, eventID string, now time.Time) (store.Summary, error)
	Availability(ctx context.Context, eventID string, now time.Time) (store.Availability, error)
	Ping(ctx context.Context) error
	PlaceHold(ctx context.Context, r store.HoldRequest, now time.Time) (store.Hold, bool, error)
	GetHold(ctx context.Context, id, buyerID string, now time.Time) (store.Hold, error)
	ActiveHolds(ctx context.Context, buyerID string, now time.Time) ([]store.Hold, error)
	ReleaseHold(ctx context.Context, id, buyerID string, now time.Time) error
}

// Config of the API.
type Config struct {
	Lifecycle *httpx.Lifecycle
	// Consuming reports whether the NATS consumer is attached.
	Consuming func() bool
	HoldTTL   time.Duration
	Now       func() time.Time
	Logger    *slog.Logger
	// Routes adds more handlers (the Pub/Sub push and tick routes on GCP).
	Routes func(*http.ServeMux)
}

const maxSeatsPerHold = 10

var (
	uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	keyRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{8,128}$`)
	seatRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	// A layout block id (catalog's layout v2).
	zoneRe = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
)

// New returns the HTTP handler.
func New(s Store, cfg Config) http.Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.HoldTTL == 0 {
		cfg.HoldTTL = 10 * time.Minute
	}
	a := &api{s: s, cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/inventory/events/{id}/seats", a.seats)
	mux.HandleFunc("GET /v1/inventory/events/{id}/availability", a.availability)
	mux.HandleFunc("POST /v1/inventory/holds", a.placeHold)
	mux.HandleFunc("GET /v1/inventory/holds", a.activeHolds)
	mux.HandleFunc("GET /v1/inventory/holds/{id}", a.getHold)
	mux.HandleFunc("DELETE /v1/inventory/holds/{id}", a.releaseHold)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", a.readyz)
	if cfg.Routes != nil {
		cfg.Routes(mux)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, r, http.StatusNotFound, "route_not_found", "no route for "+r.URL.Path)
	})
	return mux
}

type api struct {
	s   Store
	cfg Config
}

func (a *api) seats(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "no inventory for event "+id)
		return
	}
	sum, err := a.s.Summary(r.Context(), id, a.cfg.Now())
	if errors.Is(err, store.ErrNotFound) {
		// Not an error state: the event may be unpublished, or published
		// and still on its way through the broker.
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "no inventory for event "+id+" (not published yet?)")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, sum)
}

// availability is every seat's state for a seat map. Public and small; the
// short max-age absorbs a burst of identical polls during an on-sale.
func (a *api) availability(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "no inventory for event "+id)
		return
	}
	av, err := a.s.Availability(r.Context(), id, a.cfg.Now())
	if errors.Is(err, store.ErrNotFound) {
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "no inventory for event "+id+" (not published yet?)")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=1")
	httpx.WriteJSON(w, http.StatusOK, av)
}

type holdBody struct {
	EventID string              `json:"eventId"`
	SeatIDs []string            `json:"seatIds"`
	Zones   []store.ZoneRequest `json:"zones"`
}

func (a *api) placeHold(w http.ResponseWriter, r *http.Request) {
	buyer, ok := caller(w, r)
	if !ok {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !keyRe.MatchString(key) {
		httpx.WriteError(w, r, http.StatusBadRequest, "idempotency_key_required", "send an Idempotency-Key header (8-128 of A-Z a-z 0-9 . _ -)")
		return
	}
	var b holdBody
	if err := httpx.DecodeJSON(w, r, 8<<10, &b); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if msg := validateHold(b); msg != "" {
		httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", msg)
		return
	}

	h, replayed, err := a.s.PlaceHold(r.Context(), store.HoldRequest{
		EventID: b.EventID, BuyerID: buyer, SeatIDs: b.SeatIDs, Zones: b.Zones, IdempotencyKey: key, TTL: a.cfg.HoldTTL,
	}, a.cfg.Now())
	var unavailable *store.UnavailableError
	var short *store.ZoneUnavailableError
	var over *store.LimitExceededError
	switch {
	case errors.As(err, &over):
		httpx.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": map[string]any{
			"code": "limit_exceeded", "message": "over this event's purchase limit",
			"request_id": r.Header.Get("X-Request-Id"), "details": map[string]any{"limit": over.Limit},
		}})
	case errors.Is(err, store.ErrOnePerAccount):
		httpx.WriteError(w, r, http.StatusConflict, "one_per_account", "this account already holds or bought this event's one ticket")
	case errors.As(err, &short):
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "zone_unavailable", "message": "not enough places left",
			"request_id": r.Header.Get("X-Request-Id"), "details": map[string]any{"zones": short.Zones},
		}})
	case errors.As(err, &unavailable):
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": "seats_unavailable", "message": "some seats are not available",
			"request_id": r.Header.Get("X-Request-Id"), "details": map[string]any{"unavailable": unavailable.Seats},
		}})
	case errors.Is(err, store.ErrNotFound):
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "no inventory for event "+b.EventID)
	case errors.Is(err, store.ErrIdempotencyReuse):
		httpx.WriteError(w, r, http.StatusUnprocessableEntity, "idempotency_key_reused", "this Idempotency-Key was used for a different request")
	case err != nil:
		a.internal(w, r, err)
	case replayed:
		w.Header().Set("Idempotent-Replayed", "true")
		httpx.WriteJSON(w, http.StatusOK, h)
	default:
		w.Header().Set("Location", "/v1/inventory/holds/"+h.ID)
		httpx.WriteJSON(w, http.StatusCreated, h)
	}
}

func validateHold(b holdBody) string {
	if !uuidRe.MatchString(b.EventID) {
		return "eventId: must be a UUID"
	}
	if len(b.SeatIDs) == 0 && len(b.Zones) == 0 {
		return "a hold takes seats, places in zones, or both"
	}
	tickets := len(b.SeatIDs)
	seen := map[string]bool{}
	for _, z := range b.Zones {
		if !zoneRe.MatchString(z.ZoneID) {
			return "zones: invalid zone id " + z.ZoneID
		}
		if seen[z.ZoneID] {
			return "zones: each zone once"
		}
		seen[z.ZoneID] = true
		if z.Quantity < 1 || z.Quantity > maxSeatsPerHold {
			return "zones: quantity 1 to 10"
		}
		tickets += z.Quantity
	}
	if tickets > maxSeatsPerHold {
		return "a hold takes at most 10 tickets, seats and places together"
	}
	sorted := slices.Clone(b.SeatIDs)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(b.SeatIDs) {
		return "seatIds: duplicates"
	}
	for _, s := range b.SeatIDs {
		if !seatRe.MatchString(s) {
			return "seatIds: invalid seat id " + s
		}
	}
	return ""
}

// activeHolds lists the caller's active holds (phase 12, TicketStudio's C6):
// a reload or a new tab finds the hold again. Only status=held is offered;
// the list is the caller's alone (X-User-Id from the sidecar).
func (a *api) activeHolds(w http.ResponseWriter, r *http.Request) {
	buyer, ok := caller(w, r)
	if !ok {
		return
	}
	if r.URL.Query().Get("status") != "held" {
		httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", "status: only held is supported")
		return
	}
	hs, err := a.s.ActiveHolds(r.Context(), buyer, a.cfg.Now())
	if err != nil {
		a.internal(w, r, err)
		return
	}
	if hs == nil {
		hs = []store.Hold{}
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": hs})
}

func (a *api) getHold(w http.ResponseWriter, r *http.Request) {
	buyer, ok := caller(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "hold not found")
		return
	}
	h, err := a.s.GetHold(r.Context(), id, buyer, a.cfg.Now())
	if errors.Is(err, store.ErrHoldNotFound) {
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "hold not found")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h)
}

func (a *api) releaseHold(w http.ResponseWriter, r *http.Request) {
	buyer, ok := caller(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "hold not found")
		return
	}
	err := a.s.ReleaseHold(r.Context(), id, buyer, a.cfg.Now())
	switch {
	case errors.Is(err, store.ErrHoldNotFound):
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "hold not found")
	case errors.Is(err, store.ErrHoldNotActive):
		httpx.WriteError(w, r, http.StatusConflict, "hold_not_active", "hold is already released, expired or confirmed")
	case err != nil:
		a.internal(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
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

// caller returns the buyer identity the sidecar set. Missing identity on a
// route that needs it is a 401: defense in depth if the service were ever
// reachable without its sidecar.
func caller(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.Header.Get("X-User-Id")
	if id == "" {
		httpx.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing caller identity")
		return "", false
	}
	return id, true
}

func (a *api) internal(w http.ResponseWriter, r *http.Request, err error) {
	a.cfg.Logger.ErrorContext(r.Context(), "internal error", "err", err, "path", r.URL.Path)
	httpx.WriteError(w, r, http.StatusInternalServerError, "internal", "internal error")
}
