package e2e

import (
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestRateLimitThroughTheGateway: a burst of writes from one client over its
// budget gets 429 with Retry-After, while its reads (another bucket) still
// pass. It costs no upstream work: the limit is checked before routing, so
// the probe path does not even need to exist.
func TestRateLimitThroughTheGateway(t *testing.T) {
	base := gatewayURL(t)
	const n = 400 // Compose allows bursts of 200 writes per IP
	codes := make([]int, n)
	retry := make([]string, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, err := client.Post(base+"/v1/ratelimit-probe", "application/json", nil)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			codes[i], retry[i] = r.StatusCode, r.Header.Get("Retry-After")
		}()
	}
	close(start)
	wg.Wait()

	limited, routed := 0, 0
	for i, c := range codes {
		switch c {
		case http.StatusTooManyRequests:
			limited++
			if s, err := strconv.Atoi(retry[i]); err != nil || s < 1 {
				t.Fatalf("429 without a usable Retry-After: %q", retry[i])
			}
		case http.StatusNotFound: // within budget: reached the router, no such route
			routed++
		default:
			t.Fatalf("request %d: unexpected status %d", i, c)
		}
	}
	t.Logf("%d writes in one burst: %d passed, %d got 429", n, routed, limited)
	if limited == 0 || routed < 150 {
		t.Fatalf("want some 429s and about the burst passing: %d passed, %d limited", routed, limited)
	}

	if r, _ := do(t, http.MethodGet, base+"/v1/events?limit=1", nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("reads have their own budget: %d", r.StatusCode)
	}
	// Leave a full bucket for whatever test runs next (200 tokens at 100/s).
	time.Sleep(2500 * time.Millisecond)
}
