package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/gateway/internal/breaker"
	"github.com/listerineh/ticketmesh/gateway/internal/config"
)

func TestBreakerFailsFastAndRecovers(t *testing.T) {
	var hits atomic.Int32
	var failing atomic.Bool
	failing.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	var changes []string
	gw := httptest.NewServer(NewWithOptions([]config.Route{{Prefix: "/v1/orders", Upstream: mustURL(t, up.URL)}}, Options{
		UpstreamTimeout: time.Second,
		Logger:          quiet(),
		Breaker:         breaker.Config{Window: time.Second, MinRequests: 5, FailureRatio: 0.5, OpenFor: 100 * time.Millisecond},
		OnBreakerChange: func(_ string, from, to breaker.State) { changes = append(changes, to.String()) },
	}))
	defer gw.Close()
	get := func() *http.Response {
		r, err := http.Get(gw.URL + "/v1/orders/x")
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r
	}

	for range 5 {
		if r := get(); r.StatusCode != http.StatusInternalServerError {
			t.Fatalf("before tripping the upstream answers: %d", r.StatusCode)
		}
	}
	r := get()
	if r.StatusCode != http.StatusServiceUnavailable || r.Header.Get("Retry-After") != "1" {
		t.Fatalf("open circuit: %d retry-after=%q", r.StatusCode, r.Header.Get("Retry-After"))
	}
	for range 20 {
		get()
	}
	if n := hits.Load(); n != 5 {
		t.Fatalf("while open, nothing reaches the upstream: %d hits", n)
	}

	failing.Store(false)
	time.Sleep(120 * time.Millisecond) // past OpenFor: the next request is the probe
	if r := get(); r.StatusCode != http.StatusOK {
		t.Fatalf("probe: %d", r.StatusCode)
	}
	if r := get(); r.StatusCode != http.StatusOK {
		t.Fatalf("closed again: %d", r.StatusCode)
	}
	if len(changes) != 3 || changes[0] != "open" || changes[1] != "half-open" || changes[2] != "closed" {
		t.Fatalf("transitions %v", changes)
	}
}

func TestClientErrorsDoNotTripTheBreaker(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusConflict) }))
	defer up.Close()
	gw := httptest.NewServer(NewWithOptions([]config.Route{{Prefix: "/v1", Upstream: mustURL(t, up.URL)}}, Options{
		UpstreamTimeout: time.Second, Logger: quiet(),
		Breaker: breaker.Config{Window: time.Second, MinRequests: 3, FailureRatio: 0.5, OpenFor: time.Minute},
	}))
	defer gw.Close()
	for range 20 {
		r, err := http.Post(gw.URL+"/v1/holds", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusConflict {
			t.Fatalf("a 409 is the client's problem, not the upstream's: got %d", r.StatusCode)
		}
	}
}

func TestOpenCircuitUsesTheErrorEnvelope(t *testing.T) {
	gw := httptest.NewServer(NewWithOptions([]config.Route{{Prefix: "/v1", Upstream: mustURL(t, "http://127.0.0.1:1")}}, Options{
		UpstreamTimeout: time.Second, Logger: quiet(),
		Breaker: breaker.Config{Window: time.Second, MinRequests: 2, FailureRatio: 0.5, OpenFor: time.Minute},
	}))
	defer gw.Close()
	var last *http.Response
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	for range 3 { // two connection errors trip it, the third is refused
		r, err := http.Get(gw.URL + "/v1/x")
		if err != nil {
			t.Fatal(err)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = r.Body.Close()
		last = r
	}
	if last.StatusCode != http.StatusServiceUnavailable || body.Error.Code != "upstream_circuit_open" {
		t.Fatalf("got %d %q", last.StatusCode, body.Error.Code)
	}
}

func TestASlowUpstreamHitsTheRequestDeadline(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	router := New([]config.Route{{Prefix: "/v1", Upstream: mustURL(t, up.URL)}}, 10*time.Second, quiet())
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond) // what middleware.Deadline does
		defer cancel()
		router.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer gw.Close()
	start := time.Now()
	r, err := http.Get(gw.URL + "/v1/slow")
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusGatewayTimeout || time.Since(start) > time.Second {
		t.Fatalf("got %d after %s, want 504 at the deadline", r.StatusCode, time.Since(start))
	}
}
