package psp

import (
	"bytes"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
)

// words are the page's texts. TicketStudio's mock serves the same page with the
// same words (src/mocks/payments.ts), so one e2e suite drives both.
type words struct {
	Title, Note, Total, Approve, Refuse, Bank, Leave, Refused, BankTitle, Confirm, Closed, ClosedNote, Back string
}

var texts = map[string]words{
	"en": {
		Title:   "Sample payment",
		Note:    "This page stands in for the payment provider. No real payment is made and no card is asked for.",
		Total:   "Total",
		Approve: "Approve", Refuse: "Refuse", Bank: "Ask my bank", Leave: "Leave without paying",
		Refused:   "The card was refused. Try again, or leave without paying.",
		BankTitle: "Your bank asks you to confirm", Confirm: "Confirm the payment",
		Closed: "This payment is closed", ClosedNote: "It was already paid, or its time ran out.", Back: "Back to my order",
	},
	"es": {
		Title:   "Pago de ejemplo",
		Note:    "Esta página hace de proveedor de pagos. No se cobra nada ni se pide ninguna tarjeta.",
		Total:   "Total",
		Approve: "Aprobar", Refuse: "Rechazar", Bank: "Preguntar a mi banco", Leave: "Salir sin pagar",
		Refused:   "La tarjeta fue rechazada. Inténtalo de nuevo o sal sin pagar.",
		BankTitle: "Tu banco te pide confirmar", Confirm: "Confirmar el pago",
		Closed: "Este pago está cerrado", ClosedNote: "Ya se pagó o se le acabó el tiempo.", Back: "Volver a mi orden",
	},
}

// Page views.
const (
	viewPay     = "pay"
	viewRefused = "refused"
	viewBank    = "bank"
	viewClosed  = "closed"
)

type pageData struct {
	Lang, Heading, View, Event, Amount, Back string
	T                                        words
}

var page = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="{{.Lang}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex"><title>{{.Heading}}</title><style>
:root{color-scheme:light dark}
body{margin:0;font:1.125rem/1.5 system-ui,sans-serif;background:Canvas;color:CanvasText}
main{max-width:30rem;margin:0 auto;padding:2rem 1.25rem}
h1{font-size:2rem;line-height:1.2;margin:0 0 .5rem}
dl{display:grid;grid-template-columns:1fr auto;gap:.25rem 1rem;border-block:2px solid;padding-block:1rem;margin-block:1.5rem}
dd{margin:0;font-weight:700;text-align:end}
form{display:grid;gap:.75rem;margin-bottom:1.5rem}
button{font:inherit;font-weight:700;min-height:3rem;border:2px solid;background:Canvas;color:CanvasText;cursor:pointer}
button[value=approve]{background:CanvasText;color:Canvas}
:focus-visible{outline:3px solid Highlight;outline-offset:3px}
a{color:inherit}
[role=alert]{border:2px solid;padding:.75rem;font-weight:700}
</style></head><body><main><h1>{{.Heading}}</h1><p>{{.T.Note}}</p>
{{if eq .View "closed"}}<p>{{.T.ClosedNote}}</p><p><a href="{{.Back}}">{{.T.Back}}</a></p>
{{else}}{{if eq .View "refused"}}<p role="alert">{{.T.Refused}}</p>{{end}}
<p><strong>{{.Event}}</strong></p><dl><dt>{{.T.Total}}</dt><dd>{{.Amount}}</dd></dl>
<form method="post"><button name="action" value="approve">{{if eq .View "bank"}}{{.T.Confirm}}{{else}}{{.T.Approve}}{{end}}</button>
<button name="action" value="refuse">{{.T.Refuse}}</button>
{{if ne .View "bank"}}<button name="action" value="bank">{{.T.Bank}}</button>{{end}}</form>
<p><a href="{{.Back}}">{{.T.Leave}}</a></p>{{end}}
</main></body></html>
`))

// money writes an amount as TicketStudio does: $1,250 or $1,250.50 in English,
// $1.250 or $1.250,50 in Ecuador's Spanish.
func money(cents int64, currency, lang string) string {
	group, decimal := ",", "."
	if lang == "es" {
		group, decimal = ".", ","
	}
	whole := fmt.Sprintf("%d", cents/100)
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + group + whole[i:]
	}
	if rest := cents % 100; rest != 0 {
		whole += fmt.Sprintf("%s%02d", decimal, rest)
	}
	if currency == "usd" {
		return "$" + whole
	}
	return strings.ToUpper(currency) + " " + whole
}

func language(locale string) string {
	if locale == "es" || strings.HasPrefix(locale, "es-") {
		return "es"
	}
	return "en"
}

func (sb *Sandbox) render(w http.ResponseWriter, status int, s session, view string) {
	lang := language(s.Locale)
	t := texts[lang]
	heading := t.Title
	switch view {
	case viewBank:
		heading = t.BankTitle
	case viewClosed:
		heading = t.Closed
	}
	var buf bytes.Buffer
	data := pageData{Lang: lang, Heading: heading, View: view, Event: s.Name, Amount: money(s.Amount, s.Currency, lang), Back: s.CancelURL, T: t}
	if err := page.Execute(&buf, data); err != nil {
		sb.logger.Error("page not rendered", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// The form posts here and the answer goes to the caller's site, which Chrome
	// checks against form-action too.
	formAction := "'self'"
	if u, err := url.Parse(s.SuccessURL); err == nil {
		formAction += " " + u.Scheme + "://" + u.Host
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; form-action "+formAction)
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// open reads a session for the page: a copy, and whether it still takes a payment.
func (sb *Sandbox) open(id string) (s session, found, open bool) {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	p, ok := sb.store.sessions[id]
	if !ok {
		return session{}, false, false
	}
	return *p, true, p.status(sb.now()) == statusOpen
}

func (sb *Sandbox) showPage(w http.ResponseWriter, r *http.Request) {
	s, found, open := sb.open(r.PathValue("id"))
	switch {
	case !found:
		http.Error(w, "No such payment.", http.StatusNotFound)
	case !open:
		sb.render(w, http.StatusGone, s, viewClosed)
	default:
		sb.render(w, http.StatusOK, s, viewPay)
	}
}

// approval is what paying does besides taking the money.
type approval struct {
	tell    bool // send the webhook
	refunds refundCourse
}

// approveSilently loses its webhook, as if every try had failed.
const approveSilently = "approve_silently"

// approvals are the form's actions that pay. The page only shows approve: the
// others are for tests, which send them.
var approvals = map[string]approval{
	"approve":              {tell: true, refunds: refundsAtOnce},
	approveSilently:        {tell: false, refunds: refundsAtOnce},
	"approve_refund_waits": {tell: true, refunds: refundWaits},
	"approve_refund_fails": {tell: true, refunds: refundFails},
}

func (sb *Sandbox) act(w http.ResponseWriter, r *http.Request) {
	s, found, open := sb.open(r.PathValue("id"))
	if !found {
		http.Error(w, "No such payment.", http.StatusNotFound)
		return
	}
	action := r.PostFormValue("action")
	how, pays := approvals[action]
	switch {
	case !pays && action != "refuse" && action != "bank":
		http.Error(w, "Unknown action.", http.StatusBadRequest)
	case !open:
		sb.render(w, http.StatusGone, s, viewClosed)
	case action == "bank":
		sb.render(w, http.StatusOK, s, viewBank)
	case pays && sb.pay(s.ID, how):
		http.Redirect(w, r, s.SuccessURL, http.StatusSeeOther)
	case !pays && sb.refuse(s.ID):
		sb.render(w, http.StatusOK, s, viewRefused)
	default:
		sb.render(w, http.StatusGone, s, viewClosed) // another tab paid it first
	}
}

// try finds an open session to try a card on, with the payment behind it: one
// however many cards it takes. Nil when it is closed. Called with the lock held.
func (sb *Sandbox) try(id string) *session {
	s := sb.store.sessions[id]
	if s == nil || s.status(sb.now()) != statusOpen {
		return nil
	}
	if s.PaymentIntent == "" {
		s.PaymentIntent = newID("pi_")
		sb.store.byIntent[s.PaymentIntent] = s
	}
	return s
}

// pay completes an open session once; false when it is closed.
func (sb *Sandbox) pay(id string, how approval) bool {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	s := sb.try(id)
	if s == nil {
		return false
	}
	s.Status, s.Paid, s.Refunds = statusComplete, true, how.refunds
	if how.tell {
		sb.hooks.send("checkout.session.completed", sb.view(s), sb.now())
	}
	return true
}

// intentJSON is the part of a PaymentIntent that a refused card is told with.
type intentJSON struct {
	ID               string            `json:"id"`
	Object           string            `json:"object"`
	Amount           int64             `json:"amount"`
	Currency         string            `json:"currency"`
	LastPaymentError cardError         `json:"last_payment_error"`
	Livemode         bool              `json:"livemode"`
	Metadata         map[string]string `json:"metadata"`
	Status           string            `json:"status"`
}

type cardError struct {
	Type        string `json:"type"`
	Code        string `json:"code"`
	DeclineCode string `json:"decline_code"`
	Message     string `json:"message"`
}

// refuse turns one card down and leaves the session open; false when it is closed.
func (sb *Sandbox) refuse(id string) bool {
	sb.store.mu.Lock()
	defer sb.store.mu.Unlock()
	s := sb.try(id)
	if s == nil {
		return false
	}
	sb.hooks.send("payment_intent.payment_failed", intentJSON{
		ID: s.PaymentIntent, Object: "payment_intent", Amount: s.Amount, Currency: s.Currency,
		LastPaymentError: cardError{Type: "card_error", Code: "card_declined", DeclineCode: "generic_decline", Message: "Your card was declined."},
		Metadata:         s.IntentMetadata, Status: "requires_payment_method",
	}, sb.now())
	return true
}
