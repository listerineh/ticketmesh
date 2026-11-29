package sidecar

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type flushCounter struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *flushCounter) Flush() { f.flushes++ }

func TestLazyFlushHoldsBackFlushesUntilTheBodyStarts(t *testing.T) {
	under := &flushCounter{ResponseRecorder: httptest.NewRecorder()}
	w := &lazyFlushWriter{ResponseWriter: under}
	rc := http.NewResponseController(w) // what ReverseProxy uses

	w.Header().Set("Grpc-Status", "9")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil || under.flushes != 0 {
		t.Fatalf("a flush before any body must be held back (trailers-only stays intact): err=%v flushes=%d", err, under.flushes)
	}
	if _, err := w.Write([]byte("message")); err != nil {
		t.Fatal(err)
	}
	if err := rc.Flush(); err != nil || under.flushes != 1 {
		t.Fatalf("once data flows every flush goes through: err=%v flushes=%d", err, under.flushes)
	}
	_, _ = w.Write(nil)
	_ = rc.Flush()
	if under.flushes != 2 {
		t.Fatalf("flushes=%d", under.flushes)
	}
}
