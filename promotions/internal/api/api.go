// Package api serves C16: a business's referral codes on its published
// events, under /v1/business/events/{id}/referrals, and C17: a referral link
// opened, at POST /v1/referrals/{code}/visits. The auth sidecar in front
// verifies the token and the business role for C16 and sets X-User-Id and
// X-Business-Id; handlers trust only those headers. C17 is public.
//
// Two internal routes serve orders (C18, phase 15 slice c): what a code gives
// an order (…/quote, read-only) and the order's redemption (…/redemptions),
// which reserves its tickets against the code's cap, and its release, when
// the order is not placed after all. The gateway routes none of them; the
// sidecar lets only service tokens in.
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/listerineh/ticketmesh/promotions/internal/httpx"
	"github.com/listerineh/ticketmesh/promotions/internal/store"
)

// Store is what the API needs.
type Store interface {
	Ping(ctx context.Context) error
	Create(ctx context.Context, businessID string, r store.Referral, now time.Time) (store.Referral, error)
	Update(ctx context.Context, businessID, eventID, code string, p store.Patch, now time.Time) (store.Referral, error)
	List(ctx context.Context, businessID, eventID string, limit int, after *store.Cursor) ([]store.Referral, bool, error)
	Visit(ctx context.Context, code, visitorHash string, now time.Time) (store.Visit, error)
	Quote(ctx context.Context, code, eventID string, tickets int) (store.Terms, error)
	Redeem(ctx context.Context, orderID, code, eventID string, tickets int, now time.Time) (store.Terms, error)
	Release(ctx context.Context, orderID string) error
	Results(ctx context.Context, businessID, eventID string) (store.Results, error)
}

// Config of the API.
type Config struct {
	Lifecycle *httpx.Lifecycle
	// Consuming reports whether the NATS consumer is attached.
	Consuming func() bool
	Now       func() time.Time
	Logger    *slog.Logger
}

// The page size of GET …/referrals (C16's REFERRAL_PAGE).
const (
	pageMin     = 1
	pageMax     = 100
	pageDefault = 50
	maxBody     = 16 << 10
)

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// New returns the HTTP handler.
func New(s Store, cfg Config) http.Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	a := &api{s: s, cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/business/events/{id}/referrals", a.list)
	mux.HandleFunc("POST /v1/business/events/{id}/referrals", a.create)
	mux.HandleFunc("PATCH /v1/business/events/{id}/referrals/{code}", a.update)
	mux.HandleFunc("GET /v1/business/events/{id}/referrals/results", a.results)
	mux.HandleFunc("POST /v1/referrals/{code}/visits", a.visit)
	mux.HandleFunc("POST /internal/referrals/{code}/quote", a.terms(false))
	mux.HandleFunc("POST /internal/referrals/{code}/redemptions", a.terms(true))
	mux.HandleFunc("POST /internal/referrals/redemptions/{order}/release", a.release)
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

// The wire shape of a code (contracts promotions.referral, C16).
type referralJSON struct {
	Code       string        `json:"code"`
	EventID    string        `json:"eventId"`
	Label      string        `json:"label"`
	Discount   *discountJSON `json:"discount"`
	MaxTickets *int          `json:"maxTickets"`
	Active     bool          `json:"active"`
	Used       bool          `json:"used"`
	CreatedAt  time.Time     `json:"createdAt"`
	UpdatedAt  time.Time     `json:"updatedAt"`
}

type discountJSON struct {
	Kind        string `json:"kind"`
	AmountCents *int   `json:"amountCents,omitempty"`
	Percent     *int   `json:"percent,omitempty"`
}

func discountToJSON(d *store.Discount) *discountJSON {
	if d == nil {
		return nil
	}
	out := &discountJSON{Kind: d.Kind}
	if d.Kind == "fixed" {
		out.AmountCents = &d.AmountCents
	} else {
		out.Percent = &d.Percent
	}
	return out
}

func toJSON(r store.Referral) referralJSON {
	out := referralJSON{
		Code: r.Code, EventID: r.EventID, Label: r.Label, MaxTickets: r.MaxTickets,
		Active: r.Active, Used: r.Used, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	out.Discount = discountToJSON(r.Discount)
	return out
}

func (a *api) list(w http.ResponseWriter, r *http.Request) {
	business, ok := member(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		notFound(w, r, "event "+id+" not found")
		return
	}
	q := r.URL.Query()
	limit := pageDefault
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < pageMin || n > pageMax {
			httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", "limit: 1 to 100")
			return
		}
		limit = n
	}
	var after *store.Cursor
	if v := q.Get("cursor"); v != "" {
		c, ok := readCursor(v)
		if !ok {
			httpx.WriteError(w, r, http.StatusBadRequest, "invalid_cursor", "this cursor is not one of ours")
			return
		}
		after = &c
	}
	items, more, err := a.s.List(r.Context(), business, id, limit, after)
	if errors.Is(err, store.ErrNotFound) {
		notFound(w, r, "event "+id+" not found")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	page := struct {
		Items      []referralJSON `json:"items"`
		NextCursor *string        `json:"nextCursor"`
	}{Items: make([]referralJSON, 0, len(items))}
	for _, it := range items {
		page.Items = append(page.Items, toJSON(it))
	}
	if more {
		c := cursorOf(items[len(items)-1])
		page.NextCursor = &c
	}
	httpx.WriteJSON(w, http.StatusOK, page)
}

func (a *api) create(w http.ResponseWriter, r *http.Request) {
	business, ok := member(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	f, ok := body(w, r)
	if !ok {
		return
	}
	in, details := readInput(f)
	if len(details) > 0 {
		httpx.WriteValidation(w, r, details)
		return
	}
	if !uuidRe.MatchString(id) {
		notFound(w, r, "event "+id+" not found")
		return
	}
	in.EventID = id
	created, err := a.s.Create(r.Context(), business, in, a.cfg.Now())
	switch {
	case errors.Is(err, store.ErrNotFound):
		notFound(w, r, "event "+id+" not found")
	case errors.Is(err, store.ErrCodeTaken):
		httpx.WriteError(w, r, http.StatusConflict, "code_taken", "code "+in.Code+" is taken")
	case errors.Is(err, store.ErrTooManyCodes):
		httpx.WriteError(w, r, http.StatusConflict, "too_many_codes",
			"event "+id+" already has "+strconv.Itoa(store.MaxCodesPerEvent)+" codes")
	case err != nil:
		a.internal(w, r, err)
	default:
		w.Header().Set("Location", "/v1/business/events/"+id+"/referrals/"+created.Code)
		httpx.WriteJSON(w, http.StatusCreated, toJSON(created))
	}
}

func (a *api) update(w http.ResponseWriter, r *http.Request) {
	business, ok := member(w, r)
	if !ok {
		return
	}
	id, code := r.PathValue("id"), r.PathValue("code")
	f, ok := body(w, r)
	if !ok {
		return
	}
	p, details := readPatch(f)
	if len(details) > 0 {
		httpx.WriteValidation(w, r, details)
		return
	}
	if !uuidRe.MatchString(id) || !codeRe.MatchString(code) {
		notFound(w, r, "referral "+code+" not found")
		return
	}
	updated, err := a.s.Update(r.Context(), business, id, code, p, a.cfg.Now())
	switch {
	case errors.Is(err, store.ErrNotFound):
		notFound(w, r, "referral "+code+" not found")
	case errors.Is(err, store.ErrUsed):
		httpx.WriteError(w, r, http.StatusConflict, "referral_used", "an order used "+code+": its discount no longer changes")
	case err != nil:
		a.internal(w, r, err)
	default:
		httpx.WriteJSON(w, http.StatusOK, toJSON(updated))
	}
}

// The wire shape of the results (contracts promotions.referral-results, C19).
type countsJSON struct {
	Visits        int   `json:"visits"`
	PaidOrders    int   `json:"paidOrders"`
	Tickets       int   `json:"tickets"`
	DiscountCents int64 `json:"discountCents"`
}

type resultJSON struct {
	Code   string `json:"code"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
	countsJSON
}

func countsToJSON(c store.Counts) countsJSON {
	return countsJSON{Visits: c.Visits, PaidOrders: c.PaidOrders, Tickets: c.Tickets, DiscountCents: c.DiscountCents}
}

// results answers every code of the event with its counts (C19). The counts
// change with each paid order, so no cache keeps them.
func (a *api) results(w http.ResponseWriter, r *http.Request) {
	business, ok := member(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		notFound(w, r, "event "+id+" not found")
		return
	}
	res, err := a.s.Results(r.Context(), business, id)
	if errors.Is(err, store.ErrNotFound) {
		notFound(w, r, "event "+id+" not found")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	out := struct {
		EventID  string       `json:"eventId"`
		Currency string       `json:"currency"`
		Items    []resultJSON `json:"items"`
		Total    countsJSON   `json:"total"`
	}{EventID: res.EventID, Currency: res.Currency, Items: make([]resultJSON, 0, len(res.Items)), Total: countsToJSON(res.Total)}
	for _, it := range res.Items {
		out.Items = append(out.Items, resultJSON{Code: it.Code, Label: it.Label, Active: it.Active, countsJSON: countsToJSON(it.Counts)})
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.WriteJSON(w, http.StatusOK, out)
}

// body reads a JSON object of at most maxBody bytes.
func body(w http.ResponseWriter, r *http.Request) (fields, bool) {
	var raw json.RawMessage
	if err := httpx.DecodeJSON(w, r, maxBody, &raw); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", err.Error())
		return nil, false
	}
	f, ok := object(raw)
	if !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "invalid JSON body: expected an object")
		return nil, false
	}
	return f, true
}

// The cursor is opaque to clients: base64url of [createdAt, code], as the mock's.
func cursorOf(r store.Referral) string {
	b, _ := json.Marshal([2]string{r.CreatedAt.Format(time.RFC3339Nano), r.Code})
	return base64.RawURLEncoding.EncodeToString(b)
}

func readCursor(s string) (store.Cursor, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return store.Cursor{}, false
	}
	var v [2]string
	if json.Unmarshal(b, &v) != nil || !codeRe.MatchString(v[1]) {
		return store.Cursor{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, v[0])
	if err != nil {
		return store.Cursor{}, false
	}
	return store.Cursor{CreatedAt: at, Code: v[1]}, true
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

// member returns the caller's business, as the sidecar set it. A missing
// identity is 401 and a caller without a business 403: defense in depth if
// the service were ever reachable without its sidecar.
func member(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.Header.Get("X-User-Id") == "" {
		httpx.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing caller identity")
		return "", false
	}
	b := r.Header.Get("X-Business-Id")
	if b == "" {
		httpx.WriteError(w, r, http.StatusForbidden, "forbidden", "business members only")
		return "", false
	}
	return b, true
}

func notFound(w http.ResponseWriter, r *http.Request, message string) {
	httpx.WriteError(w, r, http.StatusNotFound, "not_found", message)
}

func (a *api) internal(w http.ResponseWriter, r *http.Request, err error) {
	a.cfg.Logger.ErrorContext(r.Context(), "internal error", "err", err, "path", r.URL.Path)
	httpx.WriteError(w, r, http.StatusInternalServerError, "internal", "internal error")
}

// The wire shape of a visit (contracts promotions.visit-result, C17).
type visitJSON struct {
	Code      string `json:"code"`
	Label     string `json:"label"`
	Active    bool   `json:"active"`
	EventID   string `json:"eventId"`
	EventSlug string `json:"eventSlug"`
	Counted   bool   `json:"counted"`
}

// visit is C17: where a code leads, counting the visit once per code,
// visitor and UTC day. The code is matched in upper case, as codes are
// stored. Public: TicketStudio's BFF calls it from /r/{code}.
func (a *api) visit(w http.ResponseWriter, r *http.Request) {
	code := strings.ToUpper(r.PathValue("code"))
	if !codeRe.MatchString(code) {
		notFound(w, r, "referral "+r.PathValue("code")+" not found")
		return
	}
	f, ok := body(w, r)
	if !ok {
		return
	}
	hash, details := readVisit(f)
	if len(details) > 0 {
		httpx.WriteValidation(w, r, details)
		return
	}
	v, err := a.s.Visit(r.Context(), code, hash, a.cfg.Now())
	if errors.Is(err, store.ErrNotFound) {
		notFound(w, r, "referral "+code+" not found")
		return
	}
	if err != nil {
		a.internal(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, visitJSON{
		Code: v.Code, Label: v.Label, Active: v.Active, EventID: v.EventID, EventSlug: v.EventSlug, Counted: v.Counted,
	})
}

// termsJSON is what a code gives an order (internal, C18): its discount, or
// null when it gives none or the cap cannot take the order's tickets.
type termsJSON struct {
	Code       string        `json:"code"`
	Label      string        `json:"label"`
	Discount   *discountJSON `json:"discount"`
	CapReached bool          `json:"capReached"`
}

// terms serves POST /internal/referrals/{code}/quote (redeem false: read
// only) and …/redemptions (redeem true: reserves the order's tickets). A code
// that is unknown, off or another event's is 404, which orders ignores.
func (a *api) terms(redeem bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		code := strings.ToUpper(r.PathValue("code"))
		if !codeRe.MatchString(code) {
			notFound(w, r, "referral "+r.PathValue("code")+" not found")
			return
		}
		f, ok := body(w, r)
		if !ok {
			return
		}
		in, details := readTerms(f, redeem)
		if len(details) > 0 {
			httpx.WriteValidation(w, r, details)
			return
		}
		var t store.Terms
		var err error
		if redeem {
			t, err = a.s.Redeem(r.Context(), in.OrderID, code, in.EventID, in.Tickets, a.cfg.Now())
		} else {
			t, err = a.s.Quote(r.Context(), code, in.EventID, in.Tickets)
		}
		if errors.Is(err, store.ErrNotFound) {
			notFound(w, r, "referral "+code+" does not apply")
			return
		}
		if err != nil {
			a.internal(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, termsJSON{
			Code: t.Code, Label: t.Label, Discount: discountToJSON(t.Discount), CapReached: t.CapReached,
		})
	}
}

// release serves POST /internal/referrals/redemptions/{order}/release: orders
// gives back an order's reservation when it does not place the order after
// all (a price that changed, a timeout). 204 whether or not there was one.
func (a *api) release(w http.ResponseWriter, r *http.Request) {
	order := r.PathValue("order")
	if !uuidRe.MatchString(order) {
		notFound(w, r, "order "+order+" not found")
		return
	}
	if err := a.s.Release(r.Context(), order); err != nil {
		a.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
