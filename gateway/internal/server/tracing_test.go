package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const clientTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"

// TestPublicEndpointTracing checks the trust boundary at the edge:
//   - the gateway starts its own trace instead of continuing the client's;
//   - the client's trace is kept as a link, so nothing is lost;
//   - the upstream receives the gateway's trace, and the client gets its ID.
func TestPublicEndpointTracing(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = tp.Shutdown(context.Background())
	})

	var upstreamTraceparent string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamTraceparent = r.Header.Get("Traceparent")
	}))
	defer up.Close()

	h := New(cfgFor(t, up.URL), quiet()).Handler()
	req := httptest.NewRequest(http.MethodGet, "/ra/events/7", nil)
	req.Header.Set("Traceparent", "00-"+clientTraceID+"-00f067aa0ba902b7-01")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	gotID := w.Header().Get("X-Trace-Id")
	if len(gotID) != 32 || gotID == clientTraceID {
		t.Fatalf("X-Trace-Id = %q: want a new 32-hex trace, not the client's", gotID)
	}
	if !strings.Contains(upstreamTraceparent, gotID) {
		t.Errorf("upstream traceparent %q does not carry the gateway trace %s", upstreamTraceparent, gotID)
	}

	var server sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.SpanKind() == trace.SpanKindServer {
			server = s
		}
	}
	if server == nil {
		t.Fatal("no server span recorded")
	}
	if server.Name() != "GET /ra" {
		t.Errorf("span name = %q, want the route prefix, not the full path", server.Name())
	}
	if server.Parent().IsValid() {
		t.Errorf("server span has a parent %s: the client's context was trusted", server.Parent().TraceID())
	}
	linked := false
	for _, l := range server.Links() {
		linked = linked || l.SpanContext.TraceID().String() == clientTraceID
	}
	if !linked {
		t.Error("client trace is not linked from the server span")
	}

	hasClient := false
	for _, s := range rec.Ended() {
		hasClient = hasClient || (s.SpanKind() == trace.SpanKindClient && s.SpanContext().TraceID().String() == gotID)
	}
	if !hasClient {
		t.Error("no client span for the upstream call in the gateway trace")
	}
}

func TestProbesAreNotTraced(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })

	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	h := New(cfgFor(t, up.URL), quiet()).Handler()
	for _, p := range []string{"/healthz", "/readyz"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("probes produced %d spans", n)
	}
}
