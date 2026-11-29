// Package config loads and validates the gateway configuration from the
// environment. Invalid configuration fails at startup, not on first request.
package config

import (
	"errors"
	"fmt"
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
// must not end with "/" and must be unique; URLs must be absolute http(s).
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
