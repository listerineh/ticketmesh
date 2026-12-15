package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/listerineh/ticketmesh/promotions/internal/httpx"
	"github.com/listerineh/ticketmesh/promotions/internal/store"
)

// The request bodies of C16, read field by field so that an absent field and
// a null one differ (a merge patch sets discount or maxTickets to null), and
// so that every wrong field is reported at once, as catalog does.

var codeRe = regexp.MustCompile(`^[A-Z0-9-]{4,20}$`)

type fields map[string]json.RawMessage

// object reads one JSON object, keeping each member raw.
func object(raw json.RawMessage) (fields, bool) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, false
	}
	var f fields
	if err := json.Unmarshal(raw, &f); err != nil || f == nil {
		return nil, false
	}
	return f, true
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

type checker struct{ details []httpx.Detail }

func (c *checker) fail(path, format string, args ...any) {
	c.details = append(c.details, httpx.Detail{Path: path, Message: fmt.Sprintf(format, args...)})
}

// unknown reports members outside allowed.
func (c *checker) unknown(prefix string, f fields, allowed ...string) {
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !slices.Contains(allowed, k) {
			c.fail(prefix+k, "unknown field")
		}
	}
}

// integer reads a whole number within [lo, hi].
func (c *checker) integer(path string, raw json.RawMessage, lo, hi int) (int, bool) {
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		c.fail(path, "expected a whole number")
		return 0, false
	}
	v, err := n.Int64()
	if err != nil {
		c.fail(path, "expected a whole number")
		return 0, false
	}
	if v < int64(lo) || v > int64(hi) {
		c.fail(path, "must be %d to %d", lo, hi)
		return 0, false
	}
	return int(v), true
}

func (c *checker) code(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil || !codeRe.MatchString(s) {
		c.fail("code", "4 to 20 of A–Z, 0–9 and -")
		return ""
	}
	return s
}

// label is trimmed, then 1 to 80 characters.
func (c *checker) label(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		c.fail("label", "expected a string")
		return ""
	}
	s = strings.TrimSpace(s)
	if n := utf8.RuneCountInString(s); n < 1 || n > 80 {
		c.fail("label", "1 to 80 characters")
	}
	return s
}

// discount: null, {kind: fixed, amountCents ≥ 1} or {kind: percent, percent 1–100}.
func (c *checker) discount(raw json.RawMessage) *store.Discount {
	if isNull(raw) {
		return nil
	}
	f, ok := object(raw)
	if !ok {
		c.fail("discount", "expected an object or null")
		return nil
	}
	var kind string
	_ = json.Unmarshal(f["kind"], &kind)
	switch kind {
	case "fixed":
		c.unknown("discount.", f, "kind", "amountCents")
		if a, ok := f["amountCents"]; !ok {
			c.fail("discount.amountCents", "required")
		} else if n, ok := c.integer("discount.amountCents", a, 1, 1<<31-1); ok {
			return &store.Discount{Kind: kind, AmountCents: n}
		}
	case "percent":
		c.unknown("discount.", f, "kind", "percent")
		if p, ok := f["percent"]; !ok {
			c.fail("discount.percent", "required")
		} else if n, ok := c.integer("discount.percent", p, 1, 100); ok {
			return &store.Discount{Kind: kind, Percent: n}
		}
	default:
		c.fail("discount.kind", "fixed or percent")
	}
	return nil
}

// maxTickets: null, or a whole number ≥ 1.
func (c *checker) maxTickets(raw json.RawMessage) *int {
	if isNull(raw) {
		return nil
	}
	if n, ok := c.integer("maxTickets", raw, 1, 1<<31-1); ok {
		return &n
	}
	return nil
}

// readInput reads POST's body: every field required, discount and maxTickets nullable.
func readInput(f fields) (store.Referral, []httpx.Detail) {
	c := &checker{}
	c.unknown("", f, "code", "label", "discount", "maxTickets")
	var r store.Referral
	for _, name := range []string{"code", "label", "discount", "maxTickets"} {
		if _, ok := f[name]; !ok {
			c.fail(name, "required")
		}
	}
	if raw, ok := f["code"]; ok {
		r.Code = c.code(raw)
	}
	if raw, ok := f["label"]; ok {
		r.Label = c.label(raw)
	}
	if raw, ok := f["discount"]; ok {
		r.Discount = c.discount(raw)
	}
	if raw, ok := f["maxTickets"]; ok {
		r.MaxTickets = c.maxTickets(raw)
	}
	return r, c.details
}

// readPatch reads PATCH's merge patch: any of label, discount, maxTickets and active, at least one.
func readPatch(f fields) (store.Patch, []httpx.Detail) {
	c := &checker{}
	c.unknown("", f, "label", "discount", "maxTickets", "active")
	var p store.Patch
	if len(f) == 0 {
		c.fail("", "nothing to change")
	}
	if raw, ok := f["label"]; ok {
		p.Label = store.Opt[string]{Set: true, Value: c.label(raw)}
	}
	if raw, ok := f["discount"]; ok {
		p.Discount = store.Opt[*store.Discount]{Set: true, Value: c.discount(raw)}
	}
	if raw, ok := f["maxTickets"]; ok {
		p.MaxTickets = store.Opt[*int]{Set: true, Value: c.maxTickets(raw)}
	}
	if raw, ok := f["active"]; ok {
		var b bool
		if json.Unmarshal(raw, &b) != nil || isNull(raw) {
			c.fail("active", "expected true or false")
		}
		p.Active = store.Opt[bool]{Set: true, Value: b}
	}
	return p, c.details
}

var visitorRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// readVisit reads C17's body: the visitor's hash, a SHA-256 in hex, never an
// IP (phase 15 slice b's decision 3).
func readVisit(f fields) (string, []httpx.Detail) {
	var c checker
	c.unknown("", f, "visitorHash")
	var hash string
	if raw, ok := f["visitorHash"]; !ok {
		c.fail("visitorHash", "required")
	} else if json.Unmarshal(raw, &hash) != nil || !visitorRe.MatchString(hash) {
		c.fail("visitorHash", "a SHA-256 in lower-case hex")
	}
	return hash, c.details
}

// termsInput is the body of the internal quote and redemption routes (C18).
type termsInput struct {
	OrderID string
	EventID string
	Tickets int
}

// readTerms reads {eventId, tickets} and, for a redemption, {orderId}. An
// order holds 1 to 100 tickets, as the redemptions table allows.
func readTerms(f fields, redeem bool) (termsInput, []httpx.Detail) {
	var c checker
	var in termsInput
	allowed := []string{"eventId", "tickets"}
	if redeem {
		allowed = append(allowed, "orderId")
	}
	c.unknown("", f, allowed...)
	id := func(name string, out *string) {
		if raw, ok := f[name]; !ok {
			c.fail(name, "required")
		} else if json.Unmarshal(raw, out) != nil || !uuidRe.MatchString(*out) {
			c.fail(name, "a UUID")
		}
	}
	id("eventId", &in.EventID)
	if redeem {
		id("orderId", &in.OrderID)
	}
	if raw, ok := f["tickets"]; !ok {
		c.fail("tickets", "required")
	} else if json.Unmarshal(raw, &in.Tickets) != nil || in.Tickets < 1 || in.Tickets > 100 {
		c.fail("tickets", "a whole number from 1 to 100")
	}
	return in, c.details
}
