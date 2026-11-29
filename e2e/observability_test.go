package e2e

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func envOrSkip(t *testing.T, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		t.Skip(key + " not set; run through `make e2e`")
	}
	return v
}

// eventually retries check until it returns "" or the deadline passes.
// Telemetry is exported in batches (spans every ~5s, metrics every 5s and
// scraped every 5s), so a fresh request takes a few seconds to show up.
func eventually(t *testing.T, timeout time.Duration, check func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		if last = check(); last == "" {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("not true after %s: %s", timeout, last)
}

type jaegerTrace struct {
	Data []struct {
		Spans []struct {
			OperationName string `json:"operationName"`
			ProcessID     string `json:"processID"`
			Tags          []struct {
				Key   string `json:"key"`
				Value any    `json:"value"`
			} `json:"tags"`
		} `json:"spans"`
		Processes map[string]struct {
			ServiceName string `json:"serviceName"`
		} `json:"processes"`
	} `json:"data"`
}

// TestOneTraceSpansGatewayCatalogAndMongo proves context propagation end to
// end: the trace ID the gateway returns finds spans from the gateway, the
// catalog's sidecar, the catalog and its MongoDB query in Jaeger.
func TestOneTraceSpansGatewayCatalogAndMongo(t *testing.T) {
	base := gatewayURL(t)
	jaeger := envOrSkip(t, "JAEGER_URL")

	resp, body := do(t, http.MethodPost, base+"/v1/events", event("e2e-trace-"+suffix()), asOrganizer(t))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	traceID := resp.Header.Get("X-Trace-Id")
	if len(traceID) != 32 {
		t.Fatalf("X-Trace-Id = %q", traceID)
	}

	eventually(t, 30*time.Second, func() string {
		r, err := client.Get(jaeger + "/api/traces/" + traceID)
		if err != nil {
			return err.Error()
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			return "jaeger status " + r.Status
		}
		var tr jaegerTrace
		if err := json.NewDecoder(r.Body).Decode(&tr); err != nil || len(tr.Data) == 0 {
			return "trace not found yet"
		}
		services := map[string]bool{}
		mongo := false
		for _, s := range tr.Data[0].Spans {
			svc := tr.Data[0].Processes[s.ProcessID].ServiceName
			services[svc] = true
			for _, tag := range s.Tags {
				if (tag.Key == "db.system" || tag.Key == "db.system.name") && tag.Value == "mongodb" && svc == "catalog" {
					mongo = true
				}
			}
		}
		switch {
		case !services["gateway"]:
			return "no gateway span"
		case !services["catalog-sidecar"]:
			return "no catalog-sidecar span"
		case !services["catalog"]:
			return "no catalog span (traceparent not propagated?)"
		case !mongo:
			return "no mongodb span under catalog"
		}
		return ""
	})
}

// TestHTTPMetricsReachPrometheus checks the metrics pipeline: services push
// OTLP to the collector, Prometheus scrapes the collector.
func TestHTTPMetricsReachPrometheus(t *testing.T) {
	base := gatewayURL(t)
	prom := envOrSkip(t, "PROMETHEUS_URL")
	do(t, http.MethodGet, base+"/v1/events?limit=1", nil, nil)

	for _, job := range []string{"gateway", "catalog"} {
		t.Run(job, func(t *testing.T) {
			// Accept both name styles: escaped (http_server_request_duration_seconds)
			// and UTF-8 (http.server.request.duration), which depends on the
			// collector's Prometheus translation strategy.
			q := `count({job="` + job + `", __name__=~"http[._]server[._]request[._]duration.*_count"})`
			eventually(t, 40*time.Second, func() string {
				r, err := client.Get(prom + "/api/v1/query?query=" + url.QueryEscape(q))
				if err != nil {
					return err.Error()
				}
				defer r.Body.Close()
				var res struct {
					Data struct {
						Result []struct {
							Value []any `json:"value"`
						} `json:"result"`
					} `json:"data"`
				}
				if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
					return err.Error()
				}
				if len(res.Data.Result) == 0 || len(res.Data.Result[0].Value) < 2 || strings.TrimSpace(res.Data.Result[0].Value[1].(string)) == "0" {
					return "no http server duration series for job " + job
				}
				return ""
			})
		})
	}
}
