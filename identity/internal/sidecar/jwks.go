package sidecar

import (
	"context"
	"crypto/rsa"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/listerineh/ticketmesh/identity/internal/token"
)

// JWKSCache keeps the issuer's public keys in memory.
//
// It refreshes on a timer, and also when a token names a kid it has never
// seen (a key was just rotated). That on-demand refresh is rate-limited:
// otherwise anyone could send tokens with random kids and turn every sidecar
// into a request amplifier against the auth service.
type JWKSCache struct {
	URL         string
	Client      *http.Client
	Interval    time.Duration // background refresh
	MinInterval time.Duration // minimum gap between on-demand refreshes
	Logger      *slog.Logger
	Now         func() time.Time

	mu          sync.RWMutex
	keys        map[string]*rsa.PublicKey
	lastAttempt time.Time
	refreshMu   sync.Mutex
}

// Refresh fetches the JWKS once. On failure the previous keys stay in use.
func (c *JWKSCache) Refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	c.mu.Lock()
	c.lastAttempt = c.now()
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
	if err != nil {
		return err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return fmt.Errorf("jwks fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks fetch: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return err
	}
	keys, err := token.ParseJWKS(body)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.keys = keys
	c.mu.Unlock()
	return nil
}

// Ready reports whether keys have been loaded at least once.
func (c *JWKSCache) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.keys) > 0
}

// Lookup implements token.KeyLookup with refresh-on-miss.
func (c *JWKSCache) Lookup(kid string) (*rsa.PublicKey, bool) {
	if k, ok := c.get(kid); ok {
		return k, true
	}
	c.mu.RLock()
	allowed := c.now().Sub(c.lastAttempt) >= c.MinInterval
	c.mu.RUnlock()
	if !allowed {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Refresh(ctx); err != nil {
		c.Logger.Warn("jwks refresh on unknown kid failed", "err", err)
		return nil, false
	}
	return c.get(kid)
}

// Run refreshes every Interval until ctx ends.
func (c *JWKSCache) Run(ctx context.Context) {
	t := time.NewTicker(c.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err := c.Refresh(rctx); err != nil {
				c.Logger.Warn("jwks background refresh failed", "err", err)
			}
			cancel()
		}
	}
}

func (c *JWKSCache) get(kid string) (*rsa.PublicKey, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	k, ok := c.keys[kid]
	return k, ok
}

func (c *JWKSCache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}
