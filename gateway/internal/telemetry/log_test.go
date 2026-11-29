package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestLogsCarryTraceContext(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(WithTraceContext(slog.NewJSONHandler(&buf, nil))).With("service", "gateway")

	tp := sdktrace.NewTracerProvider()
	ctx, span := tp.Tracer("test").Start(context.Background(), "op")
	logger.InfoContext(ctx, "inside")
	span.End()
	logger.InfoContext(context.Background(), "outside")

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %q", buf.String())
	}
	var inside, outside map[string]any
	_ = json.Unmarshal(lines[0], &inside)
	_ = json.Unmarshal(lines[1], &outside)

	if inside["trace_id"] != span.SpanContext().TraceID().String() || inside["span_id"] != span.SpanContext().SpanID().String() {
		t.Errorf("inside span: %v", inside)
	}
	if inside["service"] != "gateway" {
		t.Errorf("WithAttrs lost the wrapper: %v", inside)
	}
	if _, ok := outside["trace_id"]; ok {
		t.Errorf("no span, but trace_id present: %v", outside)
	}
}
