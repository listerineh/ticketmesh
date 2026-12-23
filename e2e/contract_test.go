package e2e

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Every answer through the gateway and every socket message is checked against the HTTP contract
// TicketStudio reads (contracts/http, slice g), and TestMain fails the run if one of the contracts
// was never met: the real stack, not only each service's fakes, keeps the files.

var httpContracts = filepath.Join("..", "contracts", "http")

// routes maps a gateway answer to the contract it keeps. The error body is checked on any 4xx
// or 5xx that is JSON with an `error`, and its details by code.
var routes = []struct {
	method string
	path   *regexp.Regexp
	name   string
}{
	{"POST", regexp.MustCompile(`^/v1/auth/register$`), "auth.registered"},
	{"POST", regexp.MustCompile(`^/v1/auth/token$`), "auth.token"},
	{"POST", regexp.MustCompile(`^/v1/auth/refresh$`), "auth.token"},
	{"POST", regexp.MustCompile(`^/v1/admin/businesses$`), "admin.business"},
	{"GET", regexp.MustCompile(`^/v1/admin/businesses$`), "admin.business-page"},
	{"GET", regexp.MustCompile(`^/v1/admin/events$`), "admin.event-page"},
	{"GET", regexp.MustCompile(`^/v1/admin/events/[^/]+$`), "admin.event"},
	{"POST", regexp.MustCompile(`^/v1/admin/events/[^/]+/unpublish$`), "admin.event"},
	{"POST", regexp.MustCompile(`^/v1/admin/events/[^/]+/cancel$`), "admin.event"},
	{"GET", regexp.MustCompile(`^/v1/admin/events/[^/]+/refunds$`), "admin.event-refunds"},
	{"GET", regexp.MustCompile(`^/v1/admin/audit$`), "admin.audit-page.v2"},
	{"GET", regexp.MustCompile(`^/v1/admin/audit/businesses$`), "admin.audit-business-page"},
	{"GET", regexp.MustCompile(`^/v1/admin/audit/retries$`), "admin.audit-retry-page"},
	{"GET", regexp.MustCompile(`^/v1/admin/reports/problems$`), "admin.problem-page"},
	{"POST", regexp.MustCompile(`^/v1/admin/reports/problems/[^/]+/retry$`), "admin.audit-retry"},
	{"GET", regexp.MustCompile(`^/v1/events$`), "catalog.event-page"},
	{"GET", regexp.MustCompile(`^/v1/events/cities$`), "catalog.city-list"},
	{"GET", regexp.MustCompile(`^/v1/events/near$`), "catalog.event-near-page"},
	{"GET", regexp.MustCompile(`^/v1/business/events$`), "catalog.business-event-page.v2"},
	{"GET", regexp.MustCompile(`^/v1/business/venues$`), "catalog.venue-page"},
	{"POST", regexp.MustCompile(`^/v1/business/venues$`), "catalog.venue"},
	{"GET", regexp.MustCompile(`^/v1/business/venues/[^/]+$`), "catalog.venue"},
	{"PUT", regexp.MustCompile(`^/v1/business/venues/[^/]+$`), "catalog.venue"},
	{"POST", regexp.MustCompile(`^/v1/events$`), "catalog.event-draft"},
	{"GET", regexp.MustCompile(`^/v1/business/events/[^/]+$`), "catalog.event-draft"},
	{"PATCH", regexp.MustCompile(`^/v1/events/[0-9a-f-]{36}$`), "catalog.event-draft"},
	{"GET", regexp.MustCompile(`^/v1/events/slug/[^/]+$`), "catalog.event"},
	{"GET", regexp.MustCompile(`^/v1/events/[0-9a-f-]{36}$`), "catalog.event"},
	{"POST", regexp.MustCompile(`^/v1/events/[0-9a-f-]{36}/publish$`), "catalog.event"},
	{"GET", regexp.MustCompile(`^/v1/inventory/events/[^/]+/seats$`), "inventory.seats"},
	{"GET", regexp.MustCompile(`^/v1/inventory/events/[^/]+/availability$`), "inventory.availability"},
	{"POST", regexp.MustCompile(`^/v1/inventory/holds$`), "inventory.hold"},
	{"GET", regexp.MustCompile(`^/v1/inventory/holds$`), "inventory.active-holds"},
	{"GET", regexp.MustCompile(`^/v1/inventory/holds/[^/]+$`), "inventory.hold"},
	{"POST", regexp.MustCompile(`^/v1/orders$`), "orders.order"},
	{"POST", regexp.MustCompile(`^/v1/orders/quote$`), "orders.quote"},
	{"GET", regexp.MustCompile(`^/v1/orders$`), "orders.order-page"},
	{"GET", regexp.MustCompile(`^/v1/orders/[^/]+$`), "orders.order"},
	{"GET", regexp.MustCompile(`^/v1/notifications$`), "notifications.list"},
	{"POST", regexp.MustCompile(`^/v1/notifications/ws-ticket$`), "notifications.ws-ticket"},
	{"GET", regexp.MustCompile(`^/v1/business/events/[^/]+/referrals$`), "promotions.referral-page"},
	{"POST", regexp.MustCompile(`^/v1/business/events/[^/]+/referrals$`), "promotions.referral"},
	{"GET", regexp.MustCompile(`^/v1/business/events/[^/]+/referrals/results$`), "promotions.referral-results"},
	{"PATCH", regexp.MustCompile(`^/v1/business/events/[^/]+/referrals/[^/]+$`), "promotions.referral"},
	{"GET", regexp.MustCompile(`^/v1/admin/reports/revenue$`), "admin.revenue"},
	{"GET", regexp.MustCompile(`^/v1/business/events/[^/]+/sales$`), "reporting.event-sales"},
	{"POST", regexp.MustCompile(`^/v1/referrals/[^/]+/visits$`), "promotions.visit-result"},
}

var errorDetails = map[string]string{
	"seats_unavailable": "error.seats-unavailable",
	"zone_unavailable":  "error.zone-unavailable",
	"limit_exceeded":    "error.limit-exceeded",
	"event_incomplete":  "error.event-incomplete",
	"price_changed":     "error.price-changed",
	"order_in_progress": "error.order-in-progress",
}

var (
	schemasMu sync.Mutex
	schemas   = map[string]*jsonschema.Schema{}
	met       = map[string]int{}
)

func schemaFor(name string) (*jsonschema.Schema, error) {
	schemasMu.Lock()
	defer schemasMu.Unlock()
	if s, ok := schemas[name]; ok {
		return s, nil
	}
	raw, err := os.ReadFile(filepath.Join(httpContracts, stem(name)+".schema.json"))
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource(name, doc); err != nil {
		return nil, err
	}
	s, err := c.Compile(name)
	if err != nil {
		return nil, err
	}
	schemas[name] = s
	return s, nil
}

func validateContract(name string, body []byte) error {
	s, err := schemaFor(name)
	if err != nil {
		return err
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: not JSON: %s", name, body)
	}
	if err := s.Validate(v); err != nil {
		return fmt.Errorf("%s: %w\n%s", name, err, body)
	}
	schemasMu.Lock()
	met[name]++
	schemasMu.Unlock()
	return nil
}

// checkContract runs on every answer do() reads from the gateway.
func checkContract(t *testing.T, method, rawURL string, resp *http.Response, body []byte) {
	t.Helper()
	base := os.Getenv("GATEWAY_URL")
	if base == "" || !strings.HasPrefix(rawURL, base) || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Error *struct {
			Code    string          `json:"code"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if resp.StatusCode >= 400 && json.Unmarshal(body, &env) == nil && env.Error != nil {
		if err := validateContract("error", body); err != nil {
			t.Errorf("%s %s → %d: %v", method, u.Path, resp.StatusCode, err)
		}
		if name, ok := errorDetails[env.Error.Code]; ok {
			if err := validateContract(name, env.Error.Details); err != nil {
				t.Errorf("%s %s → %d: %v", method, u.Path, resp.StatusCode, err)
			}
		}
		return
	}
	for _, r := range routes {
		if r.method == method && r.path.MatchString(u.Path) {
			if err := validateContract(r.name, body); err != nil {
				t.Errorf("%s %s → %d: %v", method, u.Path, resp.StatusCode, err)
			}
			return
		}
	}
}

// checkMessage runs on every text message a socket opened by dialWS hears.
func checkMessage(path string, payload []byte) error {
	name := "notifications.order-channel-message"
	if strings.HasPrefix(path, "/v1/notifications/events/") {
		name = "notifications.event-channel-message"
	}
	return validateContract(name, payload)
}

// TestContractRoutes meets the contracts no other test reads: an event by slug and the
// buyer's active holds.
func TestContractRoutes(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	r, b := do(t, http.MethodGet, base+"/v1/events/"+ev, nil, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("event: %d %s", r.StatusCode, b)
	}
	var e struct{ Slug string }
	if err := json.Unmarshal(b, &e); err != nil || e.Slug == "" {
		t.Fatalf("event without a slug: %s", b)
	}
	if r, b := do(t, http.MethodGet, base+"/v1/events/slug/"+e.Slug, nil, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("by slug: %d %s", r.StatusCode, b)
	}
	token := newBuyer(t, base)
	if r, b := do(t, http.MethodGet, base+"/v1/inventory/holds?status=held", nil, bearer(token)); r.StatusCode != http.StatusOK {
		t.Fatalf("active holds: %d %s", r.StatusCode, b)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	// Only a whole run must meet every contract: `go test -run X` checks what it meets.
	if os.Getenv("GATEWAY_URL") != "" && code == 0 && flag.Lookup("test.run").Value.String() == "" {
		var missing []string
		entries, _ := os.ReadDir(httpContracts)
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".schema.json")
			if !ok || superseded(name) {
				continue
			}
			if key := strings.TrimSuffix(name, ".v1"); met[key] == 0 {
				missing = append(missing, key)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			fmt.Fprintf(os.Stderr, "contracts/http never met by the e2e: %s\n", strings.Join(missing, ", "))
			code = 1
		}
	}
	os.Exit(code)
}

var versioned = regexp.MustCompile(`\.v(\d+)$`)

// stem is a contract's file name without .schema.json: `name` means v1, `name.vN` a later one.
func stem(name string) string {
	if versioned.MatchString(name) {
		return name
	}
	return name + ".v1"
}

// superseded says a newer version of the contract sits beside this one, so nothing sends it.
func superseded(s string) bool {
	m := versioned.FindStringSubmatchIndex(s)
	if m == nil {
		return false
	}
	n, _ := strconv.Atoi(s[m[2]:m[3]])
	_, err := os.Stat(filepath.Join(httpContracts, fmt.Sprintf("%s.v%d.schema.json", s[:m[0]], n+1)))
	return err == nil
}
