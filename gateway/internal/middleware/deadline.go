package middleware

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DeadlineHeader carries the absolute deadline (Unix milliseconds) of the
// request to the services behind the gateway, so they can stop work nobody
// is waiting for any more and size their own downstream timeouts.
const DeadlineHeader = "X-Request-Deadline"

// Deadline gives every request a time budget. The gateway's context is
// cancelled at the deadline (the proxy then answers 504) and the deadline is
// forwarded in DeadlineHeader. A client-supplied header is always dropped:
// only the gateway sets it. WebSocket upgrades get no deadline, they are
// meant to stay open.
func Deadline(timeout time.Duration, now func() time.Time) Middleware {
	if now == nil {
		now = time.Now
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Del(DeadlineHeader)
			if timeout <= 0 || isUpgrade(r) {
				next.ServeHTTP(w, r)
				return
			}
			d := now().Add(timeout)
			ctx, cancel := context.WithDeadline(r.Context(), d)
			defer cancel()
			r.Header.Set(DeadlineHeader, strconv.FormatInt(d.UnixMilli(), 10))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func isUpgrade(r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}
