package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/gateway/internal/config"
)

func cfgFor(t *testing.T, upstreams ...string) config.Config {
	t.Helper()
	var routes []config.Route
	for i, u := range upstreams {
		parsed, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		routes = append(routes, config.Route{Prefix: "/r" + string(rune('a'+i)), Upstream: parsed})
	}
	return config.Config{Routes: routes, UpstreamTimeout: time.Second, MaxBodyBytes: 1 << 20, ShutdownTimeout: 5 * time.Second}
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func status(t *testing.T, h http.Handler, path string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code
}

func TestReadyz(t *testing.T) {
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			t.Errorf("probe hit %s", r.URL.Path)
		}
	}))
	defer ready.Close()
	notReady := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer notReady.Close()

	if got := status(t, New(cfgFor(t, ready.URL), quiet()).Handler(), "/readyz"); got != http.StatusOK {
		t.Errorf("all ready: got %d", got)
	}
	if got := status(t, New(cfgFor(t, ready.URL, notReady.URL), quiet()).Handler(), "/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("one not ready: got %d", got)
	}
	if got := status(t, New(cfgFor(t, notReady.URL), quiet()).Handler(), "/healthz"); got != http.StatusOK {
		t.Errorf("healthz must not depend on upstreams: got %d", got)
	}
}

// TestGracefulShutdown cancels the server while a request is in flight. The
// request must still complete, readiness must fail during the drain delay,
// and Serve must return cleanly.
func TestGracefulShutdown(t *testing.T) {
	inFlight := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			return
		}
		close(inFlight)
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("done"))
	}))
	defer up.Close()

	cfg := cfgFor(t, up.URL)
	cfg.DrainDelay = 200 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- New(cfg, quiet()).Serve(ctx, ln) }()

	result := make(chan int, 1)
	go func() {
		resp, err := http.Get(base + "/ra/slow")
		if err != nil {
			result <- -1
			return
		}
		_ = resp.Body.Close()
		result <- resp.StatusCode
	}()

	<-inFlight
	cancel()
	time.Sleep(50 * time.Millisecond) // inside the drain delay
	resp, err := http.Get(base + "/readyz")
	if err != nil {
		t.Fatalf("readyz during drain: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("readyz during drain = %d, want 503", resp.StatusCode)
	}

	if got := <-result; got != http.StatusOK {
		t.Errorf("in-flight request finished with %d, want 200", got)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}
