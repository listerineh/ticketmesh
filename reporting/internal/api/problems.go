package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/listerineh/ticketmesh/reporting/internal/httpx"
	"github.com/listerineh/ticketmesh/reporting/internal/store"
)

const (
	defaultPage = 50
	maxPage     = 100
	maxBody     = 8 << 10
	maxReason   = 500
)

type refundJSON struct {
	Kind        string    `json:"kind"`
	ID          string    `json:"id"`
	At          time.Time `json:"at"`
	OrderID     *string   `json:"orderId"`
	EventID     *string   `json:"eventId"`
	AmountCents int64     `json:"amountCents"`
	Currency    string    `json:"currency"`
	Cause       string    `json:"cause"`
}

type letterJSON struct {
	Kind     string    `json:"kind"`
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Subject  string    `json:"subject"`
	Consumer string    `json:"consumer"`
	Error    string    `json:"error"`
	OrderID  *string   `json:"orderId"`
	EventID  *string   `json:"eventId"`
	Retries  int       `json:"retries"`
}

type failedJSON struct {
	From string                 `json:"from"`
	To   string                 `json:"to"`
	Rows []store.FailedPayments `json:"rows"`
}

// problems is GET /v1/admin/reports/problems (admin.problem-page, C26).
func (a *api) problems(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	limit, after, ok := page(w, r)
	if !ok {
		return
	}
	found, err := a.s.Problems(r.Context(), a.cfg.Now(), limit, after)
	if err != nil {
		a.internal(w, r, err)
		return
	}
	items := make([]any, 0, len(found.Items))
	for _, p := range found.Items {
		if p.Kind == store.RefundUnfinished {
			items = append(items, refundJSON{p.Kind, p.ID, p.At, p.OrderID, p.EventID, p.AmountCents, p.Currency, p.Cause})
		} else {
			items = append(items, letterJSON{p.Kind, p.ID, p.At, p.Subject, p.Consumer, p.Error, p.OrderID, p.EventID, p.Retries})
		}
	}
	var next *string
	if found.More {
		last := found.Items[len(found.Items)-1]
		next = cursorOf(last.At, last.ID)
	}
	private(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"failedPayments": failedJSON{found.From, found.To, found.Failed}, "items": items, "nextCursor": next,
	})
}

type retryJSON struct {
	ID     string      `json:"id"`
	At     time.Time   `json:"at"`
	Actor  store.Actor `json:"actor"`
	Action string      `json:"action"`
	Target targetJSON  `json:"target"`
	Reason string      `json:"reason"`
}

type targetJSON struct {
	Kind     string  `json:"kind"`
	ID       string  `json:"id"`
	Subject  string  `json:"subject"`
	Consumer string  `json:"consumer"`
	OrderID  *string `json:"orderId"`
	EventID  *string `json:"eventId"`
}

func auditRow(r store.Retry) retryJSON {
	return retryJSON{r.ID, r.At, r.Actor, "message.retried", targetJSON{"message", r.LetterID, r.Subject, r.Consumer, r.OrderID, r.EventID}, r.Reason}
}

// retry is POST /v1/admin/reports/problems/{id}/retry (admin.problem-retry, C26).
func (a *api) retry(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	by := store.Actor{ID: r.Header.Get("X-User-Id"), Email: r.Header.Get("X-User-Email")}
	if by.Email == "" {
		httpx.WriteError(w, r, http.StatusForbidden, "insufficient_role", "the audit log names the admin by email; the token has none")
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, maxBody, &in); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "validation_failed", err.Error())
		return
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if n := utf8.RuneCountInString(in.Reason); n < 1 || n > maxReason || strings.ContainsRune(in.Reason, 0) {
		httpx.WriteValidation(w, r, []httpx.Detail{{Path: "reason", Message: "want 1 to 500 characters"}})
		return
	}
	id := r.PathValue("id")
	row, err := store.Retry{}, error(store.ErrNotFound)
	if uuidRe.MatchString(id) {
		row, err = a.s.Retry(r.Context(), a.cfg.Now(), id, by, in.Reason, a.cfg.Resend)
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "problem "+id+" not found")
	case errors.Is(err, store.ErrAlreadyRetried):
		httpx.WriteError(w, r, http.StatusConflict, "already_retried", "this message was already sent again")
	case errors.Is(err, store.ErrNotRetryable):
		httpx.WriteError(w, r, http.StatusConflict, "not_retryable", "an unfinished refund has no message to send again")
	case err != nil:
		a.internal(w, r, err)
	default:
		a.cfg.Logger.InfoContext(r.Context(), "dead letter sent again", "letter", id, "admin", by.ID)
		private(w)
		httpx.WriteJSON(w, http.StatusOK, auditRow(row))
	}
}

// retries is GET /v1/admin/audit/retries (admin.audit-retry-page, C24).
func (a *api) retries(w http.ResponseWriter, r *http.Request) {
	if !admin(w, r) {
		return
	}
	limit, after, ok := page(w, r)
	if !ok {
		return
	}
	rows, more, err := a.s.Retries(r.Context(), limit, after)
	if err != nil {
		a.internal(w, r, err)
		return
	}
	items := make([]retryJSON, 0, len(rows))
	for _, row := range rows {
		items = append(items, auditRow(row))
	}
	var next *string
	if more {
		last := rows[len(rows)-1]
		next = cursorOf(last.At, last.ID)
	}
	private(w)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": next})
}

// page reads limit and cursor; on a bad one it has already answered 400.
func page(w http.ResponseWriter, r *http.Request) (int, *store.Cursor, bool) {
	q := r.URL.Query()
	limit := defaultPage
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPage {
			httpx.WriteValidation(w, r, []httpx.Detail{{Path: "limit", Message: "want 1 to 100"}})
			return 0, nil, false
		}
		limit = n
	}
	v := q.Get("cursor")
	if v == "" {
		return limit, nil, true
	}
	after, ok := readCursor(v)
	if !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, "invalid_cursor", "this cursor is not one of ours")
		return 0, nil, false
	}
	return limit, after, true
}

// The cursor is opaque to clients: base64url of [at, id], as the mock's.
func cursorOf(at time.Time, id string) *string {
	b, _ := json.Marshal([2]string{at.Format(time.RFC3339Nano), id})
	s := base64.RawURLEncoding.EncodeToString(b)
	return &s
}

func readCursor(s string) (*store.Cursor, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	var v [2]string
	if json.Unmarshal(b, &v) != nil || !uuidRe.MatchString(v[1]) {
		return nil, false
	}
	at, err := time.Parse(time.RFC3339Nano, v[0])
	if err != nil {
		return nil, false
	}
	return &store.Cursor{At: at, ID: v[1]}, true
}
