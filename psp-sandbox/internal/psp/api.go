// Package psp is a stand-in for the few Stripe calls ticketmesh's payments
// service makes (ADR 0016): create, read and expire a Checkout Session, and
// refund its payment. Shapes and error codes follow docs.stripe.com, read on
// 2026-12-23; anything payments does not send is refused rather than ignored,
// so a call the stand-in cannot imitate fails here and not against Stripe.
package psp

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxBody = 64 << 10

// Sandbox is the whole service.
type Sandbox struct {
	cfg    Config
	logger *slog.Logger
	now    func() time.Time
	store  *store
	hooks  *hooks
}

// New builds a sandbox with no payments.
func New(cfg Config, logger *slog.Logger) *Sandbox {
	return &Sandbox{cfg: cfg, logger: logger, now: time.Now, store: newStore(), hooks: newHooks(cfg, logger)}
}

// Close stops the webhook retries.
func (sb *Sandbox) Close() { sb.hooks.close() }

// Handler serves the API, the payment page and the health check.
func (sb *Sandbox) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/checkout/sessions", sb.api(sb.createSession))
	mux.HandleFunc("GET /v1/checkout/sessions/{id}", sb.api(sb.readSession))
	mux.HandleFunc("POST /v1/checkout/sessions/{id}/expire", sb.api(sb.expireSession))
	mux.HandleFunc("POST /v1/refunds", sb.api(sb.refund))
	mux.HandleFunc("GET /pay/{id}", sb.showPage)
	mux.HandleFunc("POST /pay/{id}", sb.act)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		mux.ServeHTTP(w, r)
	})
}

// apiError is Stripe's error body.
type apiError struct {
	status  int
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
	Param   string `json:"param,omitempty"`
	Message string `json:"message"`
}

func invalid(param, message string) *apiError {
	return &apiError{status: http.StatusBadRequest, Type: "invalid_request_error", Param: param, Message: message}
}

func missing(param, id string) *apiError {
	return &apiError{status: http.StatusNotFound, Type: "invalid_request_error", Code: "resource_missing", Param: param,
		Message: fmt.Sprintf("No such %s: '%s'", param, id)}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// api checks the key and the form, and writes the answer or Stripe's error.
func (sb *Sandbox) api(call func(*http.Request) (any, *apiError)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var body any
		var fail *apiError
		if subtle.ConstantTimeCompare([]byte(key), []byte(sb.cfg.SecretKey)) != 1 {
			fail = &apiError{status: http.StatusUnauthorized, Type: "invalid_request_error", Message: "Invalid API Key provided."}
		} else if err := r.ParseForm(); err != nil {
			fail = invalid("", "The request body is not a form.")
		} else {
			body, fail = call(r)
		}
		if fail != nil {
			writeJSON(w, fail.status, map[string]any{"error": fail})
			return
		}
		writeJSON(w, http.StatusOK, body)
	}
}

// sessionJSON is the part of a Checkout Session payments reads.
type sessionJSON struct {
	ID                string            `json:"id"`
	Object            string            `json:"object"`
	AmountTotal       int64             `json:"amount_total"`
	Currency          string            `json:"currency"`
	ClientReferenceID *string           `json:"client_reference_id"`
	Created           int64             `json:"created"`
	ExpiresAt         int64             `json:"expires_at"`
	Livemode          bool              `json:"livemode"`
	Metadata          map[string]string `json:"metadata"`
	Mode              string            `json:"mode"`
	PaymentIntent     *string           `json:"payment_intent"`
	PaymentStatus     string            `json:"payment_status"`
	Status            string            `json:"status"`
	URL               *string           `json:"url"`
}

func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// view is called with the lock held.
func (sb *Sandbox) view(s *session) sessionJSON {
	out := sessionJSON{
		ID: s.ID, Object: "checkout.session", AmountTotal: s.Amount, Currency: s.Currency,
		ClientReferenceID: orNull(s.Reference), Created: s.Created.Unix(), ExpiresAt: s.ExpiresAt.Unix(),
		Metadata: s.Metadata, Mode: "payment", PaymentIntent: orNull(s.PaymentIntent),
		PaymentStatus: "unpaid", Status: s.status(sb.now()),
	}
	if s.PaymentIntent != "" {
		out.PaymentStatus = "paid"
	}
	if out.Status == statusOpen {
		out.URL = orNull(sb.cfg.PublicURL + "/pay/" + s.ID)
	}
	return out
}

var (
	metadataRe = regexp.MustCompile(`^metadata\[([A-Za-z0-9_]{1,40})\]$`)
	currencyRe = regexp.MustCompile(`^[a-z]{3}$`)
)

// sessionFrom reads the create call's form; what it does not know, it refuses.
func sessionFrom(form url.Values, now time.Time) (*session, *apiError) {
	const price = "line_items[0][price_data]"
	s := &session{Metadata: map[string]string{}, Status: statusOpen, Locale: "en", Created: now, ExpiresAt: now.Add(defaultTTL)}
	for name, values := range form {
		v := values[0]
		switch name {
		case "mode":
			if v != "payment" {
				return nil, invalid(name, "The sandbox only takes mode=payment.")
			}
		case "payment_method_types[0]":
			if v != "card" {
				return nil, invalid(name, "The sandbox only takes cards.")
			}
		case "line_items[0][quantity]":
			if v != "1" {
				return nil, invalid(name, "The sandbox takes one line item with quantity 1.")
			}
		case price + "[currency]":
			s.Currency = strings.ToLower(v)
		case price + "[unit_amount]":
			amount, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return nil, invalid(name, "Invalid integer: "+v)
			}
			s.Amount = amount
		case price + "[product_data][name]":
			s.Name = v
		case "success_url":
			s.SuccessURL = v
		case "cancel_url":
			s.CancelURL = v
		case "client_reference_id":
			if len(v) > 200 {
				return nil, invalid(name, "client_reference_id is at most 200 characters.")
			}
			s.Reference = v
		case "locale":
			s.Locale = v
		case "expires_at":
			sec, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return nil, invalid(name, "Invalid integer: "+v)
			}
			s.ExpiresAt = time.Unix(sec, 0)
			// A second of slack: the caller truncates its clock.
			if left := s.ExpiresAt.Sub(now); left < minTTL-time.Second || left > defaultTTL+time.Second {
				return nil, invalid(name, "expires_at must be between 30 minutes and 24 hours from now.")
			}
		default:
			m := metadataRe.FindStringSubmatch(name)
			if m == nil {
				return nil, &apiError{status: http.StatusBadRequest, Type: "invalid_request_error", Code: "parameter_unknown",
					Param: name, Message: "Received unknown parameter: " + name}
			}
			s.Metadata[m[1]] = v
		}
	}
	for _, name := range []string{"mode", "line_items[0][quantity]"} {
		if form.Get(name) == "" {
			return nil, invalid(name, "Missing required param: "+name)
		}
	}
	switch {
	case !currencyRe.MatchString(s.Currency):
		return nil, invalid(price+"[currency]", "Invalid currency.")
	case s.Name == "":
		return nil, invalid(price+"[product_data][name]", "A product name is required.")
	case s.Amount < 50:
		return nil, &apiError{status: http.StatusBadRequest, Type: "invalid_request_error", Code: "amount_too_small",
			Message: "The Checkout Session's total amount must convert to at least 50 cents."}
	case !isWebURL(s.SuccessURL):
		return nil, invalid("success_url", "Not a valid URL")
	case !isWebURL(s.CancelURL):
		return nil, invalid("cancel_url", "Not a valid URL")
	}
	return s, nil
}

// once answers a repeated idempotency key with what it first made; the same key
// with other parameters is an error, as at Stripe. Called with the lock held.
func (sb *Sandbox) once(r *http.Request, now time.Time) (id string, remember func(string), fail *apiError) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return "", func(string) {}, nil
	}
	if len(key) > 255 {
		return "", nil, invalid("", "Idempotency-Key is at most 255 characters.")
	}
	request := r.URL.Path + "?" + r.PostForm.Encode()
	if seen, ok := sb.store.keys[key]; ok && now.Sub(seen.at) <= keep {
		if seen.request != request {
			return "", nil, &apiError{status: http.StatusBadRequest, Type: "idempotency_error",
				Message: "Keys for idempotent requests can only be used with the same parameters they were first used with."}
		}
		return seen.id, nil, nil
	}
	return "", func(id string) { sb.store.keys[key] = replay{request: request, id: id, at: now} }, nil
}

func (sb *Sandbox) createSession(r *http.Request) (any, *apiError) {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	now := sb.now()
	sb.store.sweep(now)
	id, remember, fail := sb.once(r, now)
	if fail != nil {
		return nil, fail
	}
	if id != "" {
		return sb.view(sb.store.sessions[id]), nil
	}
	s, fail := sessionFrom(r.PostForm, now)
	if fail != nil {
		return nil, fail
	}
	if len(sb.store.sessions) >= maxSessions {
		return nil, &apiError{status: http.StatusTooManyRequests, Type: "invalid_request_error", Code: "rate_limit", Message: "Too many sessions."}
	}
	s.ID = newID("cs_test_")
	sb.store.sessions[s.ID] = s
	remember(s.ID)
	return sb.view(s), nil
}

func (sb *Sandbox) readSession(r *http.Request) (any, *apiError) {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	s, ok := sb.store.sessions[r.PathValue("id")]
	if !ok {
		return nil, missing("checkout.session", r.PathValue("id"))
	}
	return sb.view(s), nil
}

func (sb *Sandbox) expireSession(r *http.Request) (any, *apiError) {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	s, ok := sb.store.sessions[r.PathValue("id")]
	if !ok {
		return nil, missing("checkout.session", r.PathValue("id"))
	}
	if status := s.status(sb.now()); status != statusOpen {
		return nil, invalid("", fmt.Sprintf("Only Checkout Sessions with a status in [\"open\"] can be expired. This one is %s.", status))
	}
	s.Status = statusExpired
	view := sb.view(s)
	sb.hooks.send("checkout.session.expired", view, sb.now())
	return view, nil
}

type refundJSON struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	PaymentIntent string `json:"payment_intent"`
	Status        string `json:"status"`
}

// refund gives a payment back in full, the only refund ticketmesh makes.
func (sb *Sandbox) refund(r *http.Request) (any, *apiError) {
	for name := range r.PostForm {
		if name != "payment_intent" && name != "amount" {
			return nil, &apiError{status: http.StatusBadRequest, Type: "invalid_request_error", Code: "parameter_unknown",
				Param: name, Message: "Received unknown parameter: " + name}
		}
	}
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	now := sb.now()
	id, remember, fail := sb.once(r, now)
	if fail != nil {
		return nil, fail
	}
	intent := r.PostForm.Get("payment_intent")
	s, ok := sb.store.byIntent[intent]
	if !ok {
		return nil, missing("payment_intent", intent)
	}
	if id == "" {
		if s.Refund != "" {
			return nil, &apiError{status: http.StatusBadRequest, Type: "invalid_request_error", Code: "charge_already_refunded",
				Message: "The payment has already been refunded."}
		}
		if amount := r.PostForm.Get("amount"); amount != "" && amount != strconv.FormatInt(s.Amount, 10) {
			return nil, invalid("amount", "The sandbox only refunds a payment in full.")
		}
		s.Refund = newID("re_")
		remember(s.Refund)
	}
	return refundJSON{ID: s.Refund, Object: "refund", Amount: s.Amount, Currency: s.Currency, PaymentIntent: intent, Status: "succeeded"}, nil
}
