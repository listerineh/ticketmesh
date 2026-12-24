package psp

import (
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Refund statuses, as Stripe names them.
const (
	refundPending   = "pending"
	refundSucceeded = "succeeded"
	refundFailed    = "failed"
)

// refundCourse is what will become of a payment's first refund. The two that
// are not the usual one follow Stripe's test cards 4000 0000 0000 7726 (it
// waits, then succeeds) and 4000 0000 0000 5126 (it succeeds, then fails).
type refundCourse struct {
	first, then string // then is empty when nothing more happens
}

var (
	refundsAtOnce = refundCourse{first: refundSucceeded}
	refundWaits   = refundCourse{first: refundPending, then: refundSucceeded}
	refundFails   = refundCourse{first: refundSucceeded, then: refundFailed}
)

// settleAfter is how long the second step takes: minutes or days at Stripe,
// seconds here, so a test can see both.
const settleAfter = 3 * time.Second

type refund struct {
	ID      string
	First   string // the status its idempotency key keeps answering
	Status  string
	Created time.Time
	of      *session
}

type refundJSON struct {
	ID            string  `json:"id"`
	Object        string  `json:"object"`
	Amount        int64   `json:"amount"`
	Created       int64   `json:"created"`
	Currency      string  `json:"currency"`
	FailureReason *string `json:"failure_reason,omitempty"`
	PaymentIntent string  `json:"payment_intent"`
	Status        string  `json:"status"`
}

func (r *refund) view(status string) refundJSON {
	out := refundJSON{ID: r.ID, Object: "refund", Amount: r.of.Amount, Created: r.Created.Unix(), Currency: r.of.Currency,
		PaymentIntent: r.of.PaymentIntent, Status: status}
	if status == refundFailed {
		out.FailureReason = orNull("expired_or_canceled_card")
	}
	return out
}

// createRefund gives a payment back in full, the only refund ticketmesh makes.
func (sb *Sandbox) createRefund(r *http.Request) (any, *apiError) {
	if fail := knownRefund(r.PostForm); fail != nil {
		return nil, fail
	}
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	now := sb.now()
	id, remember, fail := sb.once(r, now)
	if fail != nil {
		return nil, fail
	}
	if id != "" {
		again := sb.store.refunds[id]
		return again.view(again.First), nil
	}
	intent := r.PostForm.Get("payment_intent")
	s, ok := sb.store.byIntent[intent]
	if !ok {
		return nil, missing("payment_intent", intent)
	}
	if !s.Paid {
		return nil, invalid("payment_intent", "This PaymentIntent does not have a successful charge to refund.")
	}
	if s.Refund != nil && s.Refund.Status != refundFailed {
		return nil, &apiError{status: http.StatusBadRequest, Type: "invalid_request_error", Code: "charge_already_refunded",
			Message: "The payment has already been refunded."}
	}
	if amount := r.PostForm.Get("amount"); amount != "" && amount != strconv.FormatInt(s.Amount, 10) {
		return nil, invalid("amount", "The sandbox only refunds a payment in full.")
	}
	course := s.Refunds
	if s.Refund != nil {
		course = refundsAtOnce // the first one failed, and whoever makes another needs it to work
	}
	made := &refund{ID: newID("re_"), First: course.first, Status: course.first, Created: now, of: s}
	s.Refund = made
	sb.store.refunds[made.ID] = made
	remember(made.ID)
	view := made.view(made.Status)
	sb.hooks.send("refund.created", view, now)
	if course.then != "" {
		sb.hooks.after(sb.settle, func() { sb.moveRefund(made, course.then) })
	}
	return view, nil
}

func knownRefund(form url.Values) *apiError {
	for name := range form {
		if name != "payment_intent" && name != "amount" {
			return &apiError{status: http.StatusBadRequest, Type: "invalid_request_error", Code: "parameter_unknown",
				Param: name, Message: "Received unknown parameter: " + name}
		}
	}
	return nil
}

func (sb *Sandbox) moveRefund(r *refund, status string) {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	r.Status = status
	kind := "refund.updated"
	if status == refundFailed {
		kind = "refund.failed"
	}
	sb.hooks.send(kind, r.view(status), sb.now())
}

// lastRefund lists a payment's most recent refund, the only list payments asks for.
func (sb *Sandbox) lastRefund(r *http.Request) (any, *apiError) {
	query := r.URL.Query()
	intent := query.Get("payment_intent")
	if len(query) != 2 || query.Get("limit") != "1" || intent == "" {
		return nil, invalid("", "The sandbox only lists the last refund of one payment_intent.")
	}
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	s, ok := sb.store.byIntent[intent]
	if !ok {
		return nil, missing("payment_intent", intent)
	}
	data := []refundJSON{}
	if s.Refund != nil {
		data = append(data, s.Refund.view(s.Refund.Status))
	}
	return map[string]any{"object": "list", "url": "/v1/refunds", "has_more": false, "data": data}, nil
}

func (sb *Sandbox) readRefund(r *http.Request) (any, *apiError) {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	found, ok := sb.store.refunds[r.PathValue("id")]
	if !ok {
		return nil, missing("refund", r.PathValue("id"))
	}
	return found.view(found.Status), nil
}
