// Package httpx holds the HTTP plumbing of promotions: the error envelope,
// strict JSON decoding and the graceful-shutdown lifecycle. Copied from
// inventory, because services are separate Go modules.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// WriteJSON sends v as JSON with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError sends the ticketmesh error envelope:
// {"error":{"code":"...","message":"...","request_id":"..."}}
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	WriteJSON(w, status, map[string]any{"error": map[string]string{
		"code": code, "message": message, "request_id": r.Header.Get("X-Request-Id"),
	}})
}

// DecodeJSON reads one JSON object into v, rejecting unknown fields, trailing
// data and bodies over max bytes.
func DecodeJSON(w http.ResponseWriter, r *http.Request, max int64, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, max))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON body: trailing data")
	}
	return nil
}

// Lifecycle tracks whether the process is draining.
type Lifecycle struct{ draining atomic.Bool }

// Draining reports whether shutdown has started; readiness must fail then.
func (l *Lifecycle) Draining() bool { return l.draining.Load() }

// ServeOptions configure Serve.
type ServeOptions struct {
	DrainDelay      time.Duration
	ShutdownTimeout time.Duration
	Logger          *slog.Logger
}

// Serve runs h on ln until ctx ends, then drains: readiness flips first, the
// server keeps serving for DrainDelay, then Shutdown waits for in-flight
// requests up to ShutdownTimeout.
func (l *Lifecycle) Serve(ctx context.Context, ln net.Listener, h http.Handler, o ServeOptions) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(o.Logger.Handler(), slog.LevelWarn),
	}
	errCh := make(chan error, 1)
	go func() {
		o.Logger.Info("listening", "addr", ln.Addr().String())
		errCh <- srv.Serve(ln)
	}()
	select {
	case err := <-errCh:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	l.draining.Store(true)
	o.Logger.Info("draining", "delay", o.DrainDelay.String())
	time.Sleep(o.DrainDelay)
	sctx, cancel := context.WithTimeout(context.Background(), o.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	o.Logger.Info("stopped")
	return nil
}

// Healthcheck GETs http://127.0.0.1:<port>/healthz and returns a process exit
// code. Distroless images have no curl, so binaries check themselves.
func Healthcheck(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// Detail is one refused field of a request body, as catalog reports them.
type Detail struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// WriteValidation sends 400 validation_failed with each refused field.
func WriteValidation(w http.ResponseWriter, r *http.Request, details []Detail) {
	WriteJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
		"code": "validation_failed", "message": "request is invalid",
		"request_id": r.Header.Get("X-Request-Id"), "details": details,
	}})
}
