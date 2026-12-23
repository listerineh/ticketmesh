// Package config loads and validates the gateway configuration from the
// environment. Invalid configuration fails at startup, not on first request.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Route maps a path prefix to an upstream base URL.
type Route struct {
	Prefix   string
	Upstream *url.URL
}

// Config is the gateway's runtime configuration.
type Config struct {
	Addr            string
	Routes          []Route
	UpstreamTimeout time.Duration
	MaxBodyBytes    int64
	ShutdownTimeout time.Duration
	// DrainDelay keeps serving after readiness flips to failing, so a load
	// balancer has time to stop sending traffic before connections close.
	DrainDelay time.Duration

	// RequestTimeout is each request's total budget, forwarded downstream
	// as X-Request-Deadline. WebSocket upgrades are exempt.
	RequestTimeout time.Duration

	// Rate limits per client IP; a zero rate disables a class. Visits are
	// referral links opened (C17), which reach the gateway from TicketStudio's
	// BFF, one address for every visitor: their own class, so they never use
	// up the BFF's budget for holds and orders (phase 15 slice b). Webhooks are
	// the payment provider's (C28), many payments from few addresses.
	WriteRate, ReadRate, VisitRate, WebhookRate     float64
	WriteBurst, ReadBurst, VisitBurst, WebhookBurst int
	// TrustedProxies are the load balancers whose X-Forwarded-For we believe.
	TrustedProxies []netip.Prefix

	// Circuit breaker per upstream; zero BreakerMinRequests disables it.
	BreakerWindow       time.Duration
	BreakerMinRequests  int
	BreakerFailureRatio float64
	BreakerOpenFor      time.Duration
}

// Load reads the configuration through getenv (os.Getenv in production).
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{Addr: or(getenv("GATEWAY_ADDR"), ":8080")}
	var errs []error

	routes, err := ParseRoutes(getenv("GATEWAY_ROUTES"))
	if err != nil {
		errs = append(errs, fmt.Errorf("GATEWAY_ROUTES: %w", err))
	}
	cfg.Routes = routes

	cfg.UpstreamTimeout, err = duration(getenv, "GATEWAY_UPSTREAM_TIMEOUT", 5*time.Second)
	errs = append(errs, err)
	cfg.ShutdownTimeout, err = duration(getenv, "GATEWAY_SHUTDOWN_TIMEOUT", 15*time.Second)
	errs = append(errs, err)
	cfg.DrainDelay, err = duration(getenv, "GATEWAY_DRAIN_DELAY", 0)
	errs = append(errs, err)

	cfg.RequestTimeout, err = duration(getenv, "GATEWAY_REQUEST_TIMEOUT", 10*time.Second)
	errs = append(errs, err)

	cfg.WriteRate, err = float(getenv, "GATEWAY_RATELIMIT_WRITE_RPS", 10)
	errs = append(errs, err)
	cfg.WriteBurst, err = integer(getenv, "GATEWAY_RATELIMIT_WRITE_BURST", 20)
	errs = append(errs, err)
	cfg.ReadRate, err = float(getenv, "GATEWAY_RATELIMIT_READ_RPS", 50)
	errs = append(errs, err)
	cfg.ReadBurst, err = integer(getenv, "GATEWAY_RATELIMIT_READ_BURST", 100)
	errs = append(errs, err)
	cfg.VisitRate, err = float(getenv, "GATEWAY_RATELIMIT_VISIT_RPS", 50)
	errs = append(errs, err)
	cfg.VisitBurst, err = integer(getenv, "GATEWAY_RATELIMIT_VISIT_BURST", 100)
	errs = append(errs, err)
	cfg.WebhookRate, err = float(getenv, "GATEWAY_RATELIMIT_WEBHOOK_RPS", 50)
	errs = append(errs, err)
	cfg.WebhookBurst, err = integer(getenv, "GATEWAY_RATELIMIT_WEBHOOK_BURST", 100)
	errs = append(errs, err)
	for _, raw := range strings.Split(getenv("GATEWAY_TRUSTED_PROXIES"), ",") {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		p, perr := netip.ParsePrefix(raw)
		if perr != nil {
			errs = append(errs, fmt.Errorf("GATEWAY_TRUSTED_PROXIES: %q is not a CIDR", raw))
			continue
		}
		cfg.TrustedProxies = append(cfg.TrustedProxies, p.Masked())
	}

	cfg.BreakerWindow, err = duration(getenv, "GATEWAY_BREAKER_WINDOW", 10*time.Second)
	errs = append(errs, err)
	cfg.BreakerMinRequests, err = integer(getenv, "GATEWAY_BREAKER_MIN_REQUESTS", 20)
	errs = append(errs, err)
	cfg.BreakerFailureRatio, err = float(getenv, "GATEWAY_BREAKER_FAILURE_RATIO", 0.5)
	errs = append(errs, err)
	if cfg.BreakerFailureRatio <= 0 || cfg.BreakerFailureRatio > 1 {
		errs = append(errs, fmt.Errorf("GATEWAY_BREAKER_FAILURE_RATIO: must be in (0, 1], got %v", cfg.BreakerFailureRatio))
	}
	cfg.BreakerOpenFor, err = duration(getenv, "GATEWAY_BREAKER_OPEN_FOR", 5*time.Second)
	errs = append(errs, err)
	if cfg.BreakerWindow < 10*time.Millisecond {
		errs = append(errs, errors.New("GATEWAY_BREAKER_WINDOW: must be at least 10ms"))
	}

	cfg.MaxBodyBytes = 1 << 20
	if v := getenv("GATEWAY_MAX_BODY_BYTES"); v != "" {
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("GATEWAY_MAX_BODY_BYTES: must be a positive integer, got %q", v))
		} else {
			cfg.MaxBodyBytes = n
		}
	}
	return cfg, errors.Join(errs...)
}

// ParseRoutes parses "prefix=url,prefix=url". Prefixes must start with "/",
// must not end with "/" and must be unique; a segment may be "*", which
// matches any one segment. URLs must be absolute http(s).
func ParseRoutes(s string) ([]Route, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("at least one route is required")
	}
	seen := map[string]bool{}
	var routes []Route
	for _, part := range strings.Split(s, ",") {
		prefix, raw, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return nil, fmt.Errorf("%q: want prefix=url", part)
		}
		if !strings.HasPrefix(prefix, "/") || (len(prefix) > 1 && strings.HasSuffix(prefix, "/")) {
			return nil, fmt.Errorf("%q: prefix must start with / and not end with /", prefix)
		}
		for _, seg := range strings.Split(prefix, "/") {
			if strings.Contains(seg, "*") && seg != "*" {
				return nil, fmt.Errorf("%q: a wildcard is a whole segment, *", prefix)
			}
		}
		if seen[prefix] {
			return nil, fmt.Errorf("%q: duplicate prefix", prefix)
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%q: upstream must be an absolute http(s) URL", raw)
		}
		seen[prefix] = true
		routes = append(routes, Route{Prefix: prefix, Upstream: u})
	}
	return routes, nil
}

func duration(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s: must be a non-negative duration like 5s, got %q", key, v)
	}
	return d, nil
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func float(getenv func(string) string, key string, def float64) (float64, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("%s: must be a non-negative number, got %q", key, v)
	}
	return f, nil
}

func integer(getenv func(string) string, key string, def int) (int, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: must be a non-negative integer, got %q", key, v)
	}
	return n, nil
}
