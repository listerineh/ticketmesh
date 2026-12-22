package api

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/listerineh/ticketmesh/reporting/internal/httpx"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
)

// maxDays is the longest range one report adds up (C26's REVENUE_DAYS_MAX).
const maxDays = 366

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type revenueJSON struct {
	By           string         `json:"by"`
	From         string         `json:"from"`
	To           string         `json:"to"`
	TimeZone     string         `json:"timeZone"`
	CountedSince *time.Time     `json:"countedSince"`
	Currencies   []currencyJSON `json:"currencies"`
}

type currencyJSON struct {
	Currency string        `json:"currency"`
	Total    store.Amounts `json:"total"`
	Rows     []any         `json:"rows"`
}

type dayJSON struct {
	Day string `json:"day"`
	store.Amounts
}

type businessJSON struct {
	BusinessID *string `json:"businessId"`
	store.Amounts
}

// revenue is GET /v1/admin/reports/revenue?from=&to=&by= (admin.revenue, C26).
func (a *api) revenue(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	q := r.URL.Query()
	by := q.Get("by")
	if by == "" {
		by = "day"
	}
	var details []httpx.Detail
	refuse := func(path, message string) { details = append(details, httpx.Detail{Path: path, Message: message}) }
	date := func(name string) time.Time {
		at, err := time.Parse(time.DateOnly, q.Get(name))
		if err != nil {
			refuse(name, "want a date like 2026-12-31")
		}
		return at
	}
	from, to := date("from"), date("to")
	if by != "day" && by != "business" {
		refuse("by", "want day or business")
	}
	if len(details) == 0 {
		if days := int(to.Sub(from)/(24*time.Hour)) + 1; days < 1 || days > maxDays {
			refuse("to", fmt.Sprintf("want 1 to %d days from from", maxDays))
		}
	}
	if len(details) > 0 {
		httpx.WriteValidation(w, r, details)
		return
	}
	report, err := a.s.Revenue(r.Context(), from, to, by == "business")
	if err != nil {
		a.internal(w, r, err)
		return
	}
	out := revenueJSON{
		By: by, From: from.Format(time.DateOnly), To: to.Format(time.DateOnly), TimeZone: store.TimeZone,
		CountedSince: report.CountedSince, Currencies: []currencyJSON{},
	}
	for _, c := range report.Currencies {
		rows := make([]any, 0, len(c.Rows))
		for _, row := range c.Rows {
			switch {
			case by == "day":
				rows = append(rows, dayJSON{row.Key, row.Amounts})
			case row.Key == "":
				rows = append(rows, businessJSON{nil, row.Amounts})
			default:
				rows = append(rows, businessJSON{&row.Key, row.Amounts})
			}
		}
		out.Currencies = append(out.Currencies, currencyJSON{c.Currency, c.Total, rows})
	}
	private(w)
	httpx.WriteJSON(w, http.StatusOK, out)
}

type salesJSON struct {
	EventID      string             `json:"eventId"`
	Currency     string             `json:"currency"`
	CountedSince *time.Time         `json:"countedSince"`
	Blocks       []store.BlockSales `json:"blocks"`
	Total        salesTotalJSON     `json:"total"`
	Refunded     refundedJSON       `json:"refunded"`
}

type salesTotalJSON struct {
	Capacity      int64 `json:"capacity"`
	Sold          int64 `json:"sold"`
	GrossCents    int64 `json:"grossCents"`
	DiscountCents int64 `json:"discountCents"`
	RevenueCents  int64 `json:"revenueCents"`
}

type refundedJSON struct {
	Tickets     int64 `json:"tickets"`
	AmountCents int64 `json:"amountCents"`
}

// sales is GET /v1/business/events/{id}/sales (reporting.event-sales, C26).
func (a *api) sales(w http.ResponseWriter, r *http.Request) {
	business, ok := member(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	s, err := store.EventSales{}, error(store.ErrNotFound)
	if uuidRe.MatchString(id) {
		s, err = a.s.EventSales(r.Context(), business, id)
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "event "+id+" not found")
		return
	case err != nil:
		a.internal(w, r, err)
		return
	}
	total := salesTotalJSON{RevenueCents: s.RevenueCents}
	for _, b := range s.Blocks {
		total.Capacity += b.Capacity
		total.Sold += b.Sold
		total.GrossCents += b.RevenueCents
	}
	total.DiscountCents = total.GrossCents - total.RevenueCents
	private(w)
	httpx.WriteJSON(w, http.StatusOK, salesJSON{
		EventID: id, Currency: s.Currency, CountedSince: s.CountedSince, Blocks: s.Blocks, Total: total,
		Refunded: refundedJSON{s.RefundedTickets, s.RefundedCents},
	})
}

// admin and member check again what the sidecar's policy already asked for, in case the service
// were ever reachable without it.
func admin(w http.ResponseWriter, r *http.Request) bool {
	if !identified(w, r) {
		return false
	}
	if !slices.Contains(strings.Split(r.Header.Get("X-User-Roles"), ","), "admin") {
		httpx.WriteError(w, r, http.StatusForbidden, "insufficient_role", "admins only")
		return false
	}
	return true
}

func member(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !identified(w, r) {
		return "", false
	}
	b := r.Header.Get("X-Business-Id")
	if b == "" {
		httpx.WriteError(w, r, http.StatusForbidden, "insufficient_role", "business members only")
		return "", false
	}
	return b, true
}

func identified(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-User-Id") == "" {
		httpx.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing caller identity")
		return false
	}
	return true
}

func private(w http.ResponseWriter) { w.Header().Set("Cache-Control", "private, no-store") }

func (a *api) internal(w http.ResponseWriter, r *http.Request, err error) {
	a.cfg.Logger.ErrorContext(r.Context(), "internal error", "err", err, "path", r.URL.Path)
	httpx.WriteError(w, r, http.StatusInternalServerError, "internal", "internal error")
}
