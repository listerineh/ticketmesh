package sidecar

import "net/http"

// forward proxies r upstream. For gRPC it holds back flushes until the
// upstream has written body bytes.
//
// Why: with FlushInterval -1, httputil.ReverseProxy starts a timer that
// flushes the response headers "even if body writes are delayed", and a -1
// timer fires at once, on another goroutine. A gRPC error that carries no
// message is a trailers-only response: one HEADERS frame with grpc-status
// and END_STREAM. If that timer wins the race against the handler
// finishing, the client instead gets HEADERS without END_STREAM, then an
// empty DATA frame with END_STREAM and no trailers, and fails with
// "Stream removed (Data frame with END_STREAM flag received)". Seen once in
// the e2e suite, as a 500 on a seat that was already taken.
func (s *sidecar) forward(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GRPC {
		w = &lazyFlushWriter{ResponseWriter: w}
	}
	s.proxy.ServeHTTP(w, r)
}

// lazyFlushWriter ignores Flush until the first body byte is written, so a
// response with no body leaves the server free to send headers and
// END_STREAM together. Once data flows, every flush goes through: streaming
// RPCs stay unbuffered.
type lazyFlushWriter struct {
	http.ResponseWriter
	wrote bool
}

func (l *lazyFlushWriter) Write(b []byte) (int, error) {
	if len(b) > 0 {
		l.wrote = true
	}
	return l.ResponseWriter.Write(b)
}

func (l *lazyFlushWriter) FlushError() error {
	if !l.wrote {
		return nil
	}
	return http.NewResponseController(l.ResponseWriter).Flush()
}

func (l *lazyFlushWriter) Flush() { _ = l.FlushError() }

// Unwrap keeps the rest of http.ResponseController (deadlines, hijack) working.
func (l *lazyFlushWriter) Unwrap() http.ResponseWriter { return l.ResponseWriter }
