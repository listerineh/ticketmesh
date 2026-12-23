package middleware

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/listerineh/ticketmesh/gateway/internal/apierr"
	"github.com/listerineh/ticketmesh/gateway/internal/ratelimit"
)

// ClientIP returns the address to rate-limit on.
//
// The TCP peer is the truth. X-Forwarded-For is only believed when that peer
// is a proxy we trust (a load balancer in front of the gateway); then the
// client is the right-most address in the chain that is NOT one of our
// proxies. Anything to the left of it was written by the client and can be
// forged, so it is never used.
func ClientIP(trusted []netip.Prefix) func(*http.Request) string {
	isTrusted := func(a netip.Addr) bool {
		for _, p := range trusted {
			if p.Contains(a) {
				return true
			}
		}
		return false
	}
	return func(r *http.Request) string {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		peer, err := netip.ParseAddr(host)
		if err != nil {
			return host
		}
		peer = peer.Unmap()
		if !isTrusted(peer) {
			return peer.String()
		}
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
				break // malformed: stop trusting the chain here
			}
			if a = a.Unmap(); !isTrusted(a) {
				return a.String()
			}
		}
		return peer.String()
	}
}

// visitRe is C17, a referral link opened: POST /v1/referrals/{code}/visits.
var visitRe = regexp.MustCompile(`^/v1/referrals/[^/]+/visits$`)

// webhookPath is C28, where the payment provider says what was paid.
const webhookPath = "/v1/payments/webhooks/stripe"

// isRead is the lenient class: safe methods that change nothing.
func isRead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// Limits has one budget per class of request.
type Limits struct {
	Writes, Reads, Visits, Webhooks *ratelimit.Limiter
}

// RateLimit refuses requests over the client's budget with 429. Writes and
// reads have separate buckets: a burst of page views must not use up the
// budget for placing an order, and the strict one protects the expensive
// paths (holds, orders, logins). Referral visits (C17) have a third bucket:
// they come from TicketStudio's BFF, so a burst of links opened must not use
// up its budget for orders. The payment provider's webhooks (C28) have a
// fourth: many payments arrive from few addresses, and one refused is a buyer
// who waits. Probes are never limited.
func RateLimit(limits Limits, clientIP func(*http.Request) string, onLimited func(class string)) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
				next.ServeHTTP(w, r)
				return
			}
			l, class := limits.Writes, "write"
			switch {
			case isRead(r.Method):
				l, class = limits.Reads, "read"
			case r.Method == http.MethodPost && visitRe.MatchString(r.URL.Path):
				l, class = limits.Visits, "visit"
			case r.Method == http.MethodPost && r.URL.Path == webhookPath:
				l, class = limits.Webhooks, "webhook"
			}
			if !l.Enabled() {
				next.ServeHTTP(w, r)
				return
			}
			d := l.Allow(class + "|" + clientIP(r))
			h := w.Header()
			h.Set("RateLimit-Limit", strconv.Itoa(l.Limit()))
			h.Set("RateLimit-Remaining", strconv.Itoa(d.Remaining))
			if !d.Allowed {
				secs := strconv.Itoa(int(math.Ceil(d.RetryAfter.Seconds())))
				h.Set("Retry-After", secs)
				h.Set("RateLimit-Reset", secs)
				if onLimited != nil {
					onLimited(class)
				}
				apierr.Write(w, r, http.StatusTooManyRequests, "rate_limited", "too many "+class+" requests, retry after "+secs+"s")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
