package psp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// apiVersion is the Stripe API version the shapes were read from (docs.stripe.com, 2026-12-23).
const apiVersion = "2026-12-16.endive"

// event is a snapshot event: the object as it was when it happened.
type event struct {
	ID         string    `json:"id"`
	Object     string    `json:"object"`
	APIVersion string    `json:"api_version"`
	Created    int64     `json:"created"`
	Data       eventData `json:"data"`
	Livemode   bool      `json:"livemode"`
	Type       string    `json:"type"`
}

type eventData struct {
	Object any `json:"object"`
}

// hooks delivers the signed events, each on its own goroutine, and tries again
// when the receiver does not answer 2xx. Stripe's sandbox tries three times over
// a few hours; here the waits are seconds, so a test can see a retry.
type hooks struct {
	url    string
	secret string
	client *http.Client
	logger *slog.Logger
	waits  []time.Duration
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newHooks(cfg Config, logger *slog.Logger) *hooks {
	ctx, cancel := context.WithCancel(context.Background())
	return &hooks{
		url: cfg.WebhookURL, secret: cfg.WebhookSecret, logger: logger,
		client: &http.Client{
			Timeout: 5 * time.Second,
			// A webhook that answers with a redirect has not taken the event.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		waits: []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second},
		ctx:   ctx, cancel: cancel,
	}
}

func (h *hooks) close() {
	h.cancel()
	h.wg.Wait()
}

// send queues one event. The body is fixed here: every retry carries the same bytes.
func (h *hooks) send(kind string, object any, now time.Time) {
	ev := event{ID: newID("evt_"), Object: "event", APIVersion: apiVersion, Created: now.Unix(),
		Data: eventData{Object: object}, Type: kind}
	body, err := json.Marshal(ev)
	if err != nil {
		h.logger.Error("webhook not encoded", "type", kind, "err", err)
		return
	}
	h.wg.Go(func() { h.deliver(ev.ID, kind, body) })
}

// after runs do later, unless the sandbox closes first.
func (h *hooks) after(wait time.Duration, do func()) {
	h.wg.Go(func() {
		select {
		case <-h.ctx.Done():
		case <-time.After(wait):
			do()
		}
	})
}

func (h *hooks) deliver(id, kind string, body []byte) {
	for attempt := 1; ; attempt++ {
		status, err := h.post(body)
		if err == nil && status >= 200 && status < 300 {
			h.logger.Info("webhook delivered", "event", id, "type", kind, "attempt", attempt)
			return
		}
		h.logger.Warn("webhook refused", "event", id, "type", kind, "attempt", attempt, "status", status, "err", err)
		if attempt > len(h.waits) {
			h.logger.Error("webhook given up", "event", id, "type", kind)
			return
		}
		select {
		case <-h.ctx.Done():
			return
		case <-time.After(h.waits[attempt-1]):
		}
	}
}

func (h *hooks) post(body []byte) (int, error) {
	req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.url, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build the request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Stripe-Signature", signature(h.secret, body, time.Now()))
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, nil
}

// signature is Stripe's header: HMAC-SHA256 of "timestamp.body" as v1, signed
// again on each try. The v0 and destination entries are noise a receiver must
// skip: Stripe adds such entries and says not to count on their number or order.
func signature(secret string, body []byte, at time.Time) string {
	t := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t + "."))
	mac.Write(body)
	return fmt.Sprintf("t=%s,v1=%s,v0=%064d,destination=we_sandbox", t, hex.EncodeToString(mac.Sum(nil)), 0)
}
