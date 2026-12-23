package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(env(map[string]string{"GATEWAY_ROUTES": "/v1/events=http://catalog:3000"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != ":8080" || cfg.UpstreamTimeout != 5*time.Second || cfg.MaxBodyBytes != 1<<20 || cfg.ShutdownTimeout != 15*time.Second || cfg.DrainDelay != 0 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if len(cfg.Routes) != 1 || cfg.Routes[0].Upstream.Host != "catalog:3000" {
		t.Fatalf("routes: %+v", cfg.Routes)
	}
}

func TestLoadReportsEveryError(t *testing.T) {
	_, err := Load(env(map[string]string{
		"GATEWAY_UPSTREAM_TIMEOUT": "soon",
		"GATEWAY_MAX_BODY_BYTES":   "-1",
	}))
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"GATEWAY_ROUTES", "GATEWAY_UPSTREAM_TIMEOUT", "GATEWAY_MAX_BODY_BYTES"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestParseRoutes(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr string
		want    int
	}{
		{name: "two routes", in: "/v1/events=http://catalog:3000, /v1/orders=http://orders:8000", want: 2},
		{name: "root prefix", in: "/=http://a:1", want: 1},
		{name: "empty", in: " ", wantErr: "at least one"},
		{name: "missing equals", in: "/v1/events", wantErr: "prefix=url"},
		{name: "no leading slash", in: "v1=http://a:1", wantErr: "must start with /"},
		{name: "trailing slash", in: "/v1/=http://a:1", wantErr: "not end with /"},
		{name: "duplicate", in: "/a=http://a:1,/a=http://b:1", wantErr: "duplicate"},
		{name: "wildcard segment", in: "/v1/business/events/*/referrals=http://promotions:4000", want: 1},
		{name: "partial wildcard", in: "/v1/ev*=http://a:1", wantErr: "whole segment"},
		{name: "relative url", in: "/a=catalog:3000", wantErr: "absolute http"},
		{name: "bad scheme", in: "/a=ftp://a:1", wantErr: "absolute http"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseRoutes(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want {
				t.Fatalf("got %d routes, want %d", len(got), tc.want)
			}
		})
	}
}

func TestResilienceDefaultsAndOverrides(t *testing.T) {
	cfg, err := Load(env(map[string]string{"GATEWAY_ROUTES": "/v1=http://x:1"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestTimeout != 10*time.Second || cfg.WriteRate != 10 || cfg.WriteBurst != 20 || cfg.ReadRate != 50 || cfg.ReadBurst != 100 || cfg.VisitRate != 50 || cfg.VisitBurst != 100 || cfg.WebhookRate != 50 || cfg.WebhookBurst != 100 {
		t.Fatalf("rate/deadline defaults: %+v", cfg)
	}
	if cfg.BreakerWindow != 10*time.Second || cfg.BreakerMinRequests != 20 || cfg.BreakerFailureRatio != 0.5 || cfg.BreakerOpenFor != 5*time.Second {
		t.Fatalf("breaker defaults: %+v", cfg)
	}

	cfg, err = Load(env(map[string]string{
		"GATEWAY_ROUTES":              "/v1=http://x:1",
		"GATEWAY_RATELIMIT_WRITE_RPS": "0",
		"GATEWAY_TRUSTED_PROXIES":     "10.0.0.0/8, 192.168.1.7/32",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WriteRate != 0 || len(cfg.TrustedProxies) != 2 || cfg.TrustedProxies[0].String() != "10.0.0.0/8" {
		t.Fatalf("overrides: %+v", cfg)
	}
}

func TestResilienceValidation(t *testing.T) {
	_, err := Load(env(map[string]string{
		"GATEWAY_ROUTES":                "/v1=http://x:1",
		"GATEWAY_TRUSTED_PROXIES":       "not-a-cidr",
		"GATEWAY_BREAKER_FAILURE_RATIO": "1.5",
		"GATEWAY_RATELIMIT_READ_BURST":  "-1",
		"GATEWAY_REQUEST_TIMEOUT":       "soon",
	}))
	if err == nil {
		t.Fatal("want errors")
	}
	for _, want := range []string{"GATEWAY_TRUSTED_PROXIES", "GATEWAY_BREAKER_FAILURE_RATIO", "GATEWAY_RATELIMIT_READ_BURST", "GATEWAY_REQUEST_TIMEOUT"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}
