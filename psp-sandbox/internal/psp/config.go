package psp

import (
	"fmt"
	"net/url"
	"strings"
)

// DefaultAddr is where the sandbox listens.
const DefaultAddr = ":8090"

// Config comes from PSP_* environment variables.
type Config struct {
	Addr string
	// PublicURL is this service as the buyer's browser reaches it.
	PublicURL string
	// SecretKey is the test key callers send as a bearer token.
	SecretKey string
	// WebhookURL receives the signed events; WebhookSecret signs them.
	WebhookURL    string
	WebhookSecret string
}

// LoadConfig reads and checks the configuration.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Addr:          getenv("PSP_ADDR"),
		PublicURL:     strings.TrimSuffix(getenv("PSP_PUBLIC_URL"), "/"),
		SecretKey:     getenv("PSP_SECRET_KEY"),
		WebhookURL:    getenv("PSP_WEBHOOK_URL"),
		WebhookSecret: getenv("PSP_WEBHOOK_SECRET"),
	}
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}
	// A real key here would mean someone pointed a real integration at the stand-in.
	if !strings.HasPrefix(cfg.SecretKey, "sk_test_") {
		return Config{}, fmt.Errorf("PSP_SECRET_KEY must start with sk_test_")
	}
	if cfg.WebhookSecret == "" {
		return Config{}, fmt.Errorf("PSP_WEBHOOK_SECRET is required")
	}
	for name, raw := range map[string]string{"PSP_PUBLIC_URL": cfg.PublicURL, "PSP_WEBHOOK_URL": cfg.WebhookURL} {
		if !isWebURL(raw) {
			return Config{}, fmt.Errorf("%s must be an http or https URL, got %q", name, raw)
		}
	}
	return cfg, nil
}

func isWebURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}
