package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestID(t *testing.T) {
	var seen string
	h := RequestID()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.Header.Get("X-Request-Id") }))

	tests := []struct {
		name, in string
		keep     bool
	}{
		{"keeps valid", "abc-123_XYZ.9", true},
		{"replaces missing", "", false},
		{"replaces too short", "abc", false},
		{"replaces log injection", "abc12345\nlevel=error", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.in != "" {
				req.Header.Set("X-Request-Id", tc.in)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			out := rec.Header().Get("X-Request-Id")
			if out != seen {
				t.Fatalf("response id %q != request id %q", out, seen)
			}
			if tc.keep && out != tc.in {
				t.Fatalf("got %q, want kept %q", out, tc.in)
			}
			if !tc.keep && (out == tc.in || len(out) != 32) {
				t.Fatalf("got %q, want a fresh 32-char id", out)
			}
		})
	}
}

func TestBodyLimit(t *testing.T) {
	h := BodyLimit(8)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "too big", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	small := httptest.NewRecorder()
	h.ServeHTTP(small, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("12345678")))
	if small.Code != http.StatusNoContent {
		t.Fatalf("8 bytes: got %d", small.Code)
	}

	declared := httptest.NewRecorder()
	h.ServeHTTP(declared, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("123456789")))
	if declared.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("9 bytes with Content-Length: got %d", declared.Code)
	}

	// A chunked body has no Content-Length; MaxBytesReader must still stop it.
	chunked := httptest.NewRequest(http.MethodPost, "/", io.MultiReader(strings.NewReader("123456789")))
	chunked.ContentLength = -1
	streamed := httptest.NewRecorder()
	h.ServeHTTP(streamed, chunked)
	if streamed.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("9 bytes chunked: got %d", streamed.Code)
	}
}

func TestRecover(t *testing.T) {
	h := Recover(slog.New(slog.DiscardHandler))(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestAccessLog(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "hello")
	}), RequestID(), AccessLog(logger, func(string) string { return "catalog:3000" }))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/events", nil))

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("not one JSON line: %q", buf.String())
	}
	if line["status"] != float64(201) || line["bytes"] != float64(5) || line["upstream"] != "catalog:3000" || line["request_id"] == "" {
		t.Fatalf("unexpected log line: %v", line)
	}
}
