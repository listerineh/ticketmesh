package psp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	key    = "sk_test_unit"
	secret = "whsec_unit"
)

type delivery struct {
	header string
	body   []byte
}

type fixture struct {
	t      *testing.T
	sb     *Sandbox
	srv    *httptest.Server
	hooked chan delivery
}

// start runs a sandbox whose webhook answers with the given statuses, then 200.
func start(t *testing.T, statuses ...int) *fixture {
	t.Helper()
	f := &fixture{t: t, hooked: make(chan delivery, 100)}
	var mu sync.Mutex
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		status := http.StatusOK
		if len(statuses) > 0 {
			status, statuses = statuses[0], statuses[1:]
		}
		mu.Unlock()
		w.WriteHeader(status)
		f.hooked <- delivery{r.Header.Get("Stripe-Signature"), body}
	}))
	t.Cleanup(hook.Close)
	f.sb = New(Config{PublicURL: "http://pay.test", SecretKey: key, WebhookURL: hook.URL, WebhookSecret: secret},
		slog.New(slog.DiscardHandler))
	f.sb.hooks.waits = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(f.sb.Close)
	f.srv = httptest.NewServer(f.sb.Handler())
	t.Cleanup(f.srv.Close)
	return f
}

func form(change ...string) url.Values {
	v := url.Values{
		"mode": {"payment"}, "payment_method_types[0]": {"card"}, "line_items[0][quantity]": {"1"},
		"line_items[0][price_data][currency]":           {"usd"},
		"line_items[0][price_data][unit_amount]":        {"125050"},
		"line_items[0][price_data][product_data][name]": {"Sample <band>"},
		"success_url":         {"http://shop.test/es/orders/1?payment=done"},
		"cancel_url":          {"http://shop.test/es/orders/1"},
		"client_reference_id": {"pay-1"}, "metadata[payment_id]": {"pay-1"}, "locale": {"es-419"},
	}
	for i := 0; i < len(change); i += 2 {
		if change[i+1] == "" {
			v.Del(change[i])
		} else {
			v.Set(change[i], change[i+1])
		}
	}
	return v
}

func (f *fixture) call(method, path string, body url.Values, idem string) (int, map[string]any) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body.Encode()))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	return f.do(req)
}

func (f *fixture) do(req *http.Request) (int, map[string]any) {
	f.t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, out
}

func (f *fixture) create() string {
	f.t.Helper()
	status, s := f.call("POST", "/v1/checkout/sessions", form(), "")
	if status != http.StatusOK {
		f.t.Fatalf("create: %d %v", status, s)
	}
	return s["id"].(string)
}

// press submits the page's form without following the way back.
func (f *fixture) press(id, action string) (*http.Response, string) {
	f.t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.PostForm(f.srv.URL+"/pay/"+id, url.Values{"action": {action}})
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func (f *fixture) next() delivery {
	f.t.Helper()
	select {
	case d := <-f.hooked:
		return d
	case <-time.After(5 * time.Second):
		f.t.Fatal("no webhook")
		return delivery{}
	}
}

func (f *fixture) quiet() {
	f.t.Helper()
	select {
	case d := <-f.hooked:
		f.t.Fatalf("unexpected webhook: %s", d.body)
	case <-time.After(50 * time.Millisecond):
	}
}

func errorCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	code, _ := e["code"].(string)
	if code == "" {
		code, _ = e["type"].(string)
	}
	return code
}

func TestCreateAndRead(t *testing.T) {
	f := start(t)
	status, s := f.call("POST", "/v1/checkout/sessions", form(), "")
	if status != http.StatusOK || s["status"] != "open" || s["payment_status"] != "unpaid" || s["payment_intent"] != nil ||
		s["amount_total"] != 125050.0 || s["client_reference_id"] != "pay-1" || s["livemode"] != false {
		t.Fatalf("%d %v", status, s)
	}
	id := s["id"].(string)
	if s["url"] != "http://pay.test/pay/"+id {
		t.Fatalf("url %v", s["url"])
	}
	if status, got := f.call("GET", "/v1/checkout/sessions/"+id, nil, ""); status != http.StatusOK || got["id"] != id {
		t.Fatalf("%d %v", status, got)
	}
	if status, got := f.call("GET", "/v1/checkout/sessions/cs_test_none", nil, ""); status != http.StatusNotFound || errorCode(got) != "resource_missing" {
		t.Fatalf("%d %v", status, got)
	}
}

func TestCreateRefuses(t *testing.T) {
	f := start(t)
	soon := strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10)
	for name, tc := range map[string]struct {
		change []string
		code   string
	}{
		"under 0.50":           {[]string{"line_items[0][price_data][unit_amount]", "49"}, "amount_too_small"},
		"an unknown parameter": {[]string{"automatic_tax[enabled]", "true"}, "parameter_unknown"},
		"a ten minute session": {[]string{"expires_at", soon}, "invalid_request_error"},
		"no way back":          {[]string{"cancel_url", ""}, "invalid_request_error"},
		"a script as way back": {[]string{"success_url", "javascript:alert(1)"}, "invalid_request_error"},
		"another mode":         {[]string{"mode", "subscription"}, "invalid_request_error"},
		"no mode":              {[]string{"mode", ""}, "invalid_request_error"},
	} {
		t.Run(name, func(t *testing.T) {
			if status, body := f.call("POST", "/v1/checkout/sessions", form(tc.change...), ""); status != http.StatusBadRequest || errorCode(body) != tc.code {
				t.Fatalf("%d %v", status, body)
			}
		})
	}
	req, _ := http.NewRequest("POST", f.srv.URL+"/v1/checkout/sessions", nil)
	req.Header.Set("Authorization", "Bearer sk_test_other")
	if status, _ := f.do(req); status != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", status)
	}
}

func TestIdempotencyKey(t *testing.T) {
	f := start(t)
	ids := make(chan string, 20)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_, s := f.call("POST", "/v1/checkout/sessions", form(), "payment-1")
			id, _ := s["id"].(string)
			ids <- id
		})
	}
	wg.Wait()
	close(ids)
	first := <-ids
	for id := range ids {
		if id != first || id == "" {
			t.Fatalf("two sessions for one key: %q %q", first, id)
		}
	}
	status, body := f.call("POST", "/v1/checkout/sessions", form("locale", "en"), "payment-1")
	if status != http.StatusBadRequest || errorCode(body) != "idempotency_error" {
		t.Fatalf("%d %v", status, body)
	}
}

func TestApprovePaysOnceAndSignsTheEvent(t *testing.T) {
	f := start(t)
	id := f.create()
	var wg sync.WaitGroup
	results := make(chan int, 10)
	for range 10 {
		wg.Go(func() {
			resp, _ := f.press(id, "approve")
			if resp.StatusCode == http.StatusSeeOther && resp.Header.Get("Location") != "http://shop.test/es/orders/1?payment=done" {
				t.Errorf("sent back to %q", resp.Header.Get("Location"))
			}
			results <- resp.StatusCode
		})
	}
	wg.Wait()
	close(results)
	paid := 0
	for status := range results {
		if status == http.StatusSeeOther {
			paid++
		} else if status != http.StatusGone {
			t.Fatalf("status %d", status)
		}
	}
	if paid != 1 {
		t.Fatalf("paid %d times", paid)
	}

	d := f.next()
	f.quiet()
	entries := strings.Split(d.header, ",")
	ts := strings.TrimPrefix(entries[0], "t=")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "." + string(d.body)))
	if entries[1] != "v1="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature %q", d.header)
	}
	var ev struct {
		ID, Type string
		Livemode bool
		Data     struct{ Object map[string]any }
	}
	if err := json.Unmarshal(d.body, &ev); err != nil {
		t.Fatal(err)
	}
	o := ev.Data.Object
	if ev.Type != "checkout.session.completed" || ev.Livemode || !strings.HasPrefix(ev.ID, "evt_") || o["id"] != id ||
		o["status"] != "complete" || o["payment_status"] != "paid" || o["payment_intent"] == nil || o["url"] != nil {
		t.Fatalf("%s", d.body)
	}
}

func TestWebhookIsSentAgainUntilTaken(t *testing.T) {
	f := start(t, http.StatusInternalServerError, http.StatusFound)
	f.press(f.create(), "approve")
	first, second, third := f.next(), f.next(), f.next()
	if string(first.body) != string(second.body) || string(second.body) != string(third.body) {
		t.Fatal("a retry changed the body")
	}
	f.quiet()
}

func TestApproveSilentlyPaysAndSendsNoWebhook(t *testing.T) {
	f := start(t)
	id := f.create()
	if _, body := f.call("GET", "/v1/checkout/sessions/"+id, nil, ""); body["status"] != "open" {
		t.Fatalf("before: %v", body)
	}
	resp, err := http.Get(f.srv.URL + "/pay/" + id)
	if err != nil {
		t.Fatal(err)
	}
	shown, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(shown), approveSilently) {
		t.Fatal("the page offers it")
	}
	if resp, _ := f.press(id, approveSilently); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("press: %d", resp.StatusCode)
	}
	if _, body := f.call("GET", "/v1/checkout/sessions/"+id, nil, ""); body["payment_status"] != "paid" {
		t.Fatalf("after: %v", body)
	}
	select {
	case d := <-f.hooked:
		t.Fatalf("a webhook was sent: %s", d.body)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestRefuseAndBankKeepThePaymentOpen(t *testing.T) {
	f := start(t)
	id := f.create()
	if resp, body := f.press(id, "refuse"); resp.StatusCode != http.StatusOK || !strings.Contains(body, `role="alert"`) {
		t.Fatalf("refuse: %d %s", resp.StatusCode, body)
	}
	if resp, body := f.press(id, "bank"); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Confirmar el pago") {
		t.Fatalf("bank: %d %s", resp.StatusCode, body)
	}
	if resp, _ := f.press(id, "steal"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown action: %d", resp.StatusCode)
	}
	f.event("payment_intent.payment_failed")
	f.quiet() // neither the bank nor an unknown action says anything
	if resp, _ := f.press(id, "approve"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("approve: %d", resp.StatusCode)
	}
}

func TestPage(t *testing.T) {
	f := start(t)
	resp, err := http.Get(f.srv.URL + "/pay/" + f.create())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	html := string(raw)
	for _, want := range []string{`<html lang="es">`, "Pago de ejemplo", "Aprobar", "$1.250,50", "Sample &lt;band&gt;", `href="http://shop.test/es/orders/1"`} {
		if !strings.Contains(html, want) {
			t.Errorf("no %q in %s", want, html)
		}
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "form-action 'self' http://shop.test") {
		t.Errorf("csp %q", csp)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("the page may be cached")
	}
}

func TestExpire(t *testing.T) {
	f := start(t)
	id := f.create()
	if status, s := f.call("POST", "/v1/checkout/sessions/"+id+"/expire", nil, ""); status != http.StatusOK || s["status"] != "expired" || s["url"] != nil {
		t.Fatalf("%d %v", status, s)
	}
	if d := f.next(); !strings.Contains(string(d.body), `"checkout.session.expired"`) {
		t.Fatalf("%s", d.body)
	}
	if resp, body := f.press(id, "approve"); resp.StatusCode != http.StatusGone || !strings.Contains(body, "Este pago está cerrado") {
		t.Fatalf("paid after expiring: %d", resp.StatusCode)
	}
	paid := f.create()
	f.press(paid, "approve")
	f.next()
	if status, _ := f.call("POST", "/v1/checkout/sessions/"+paid+"/expire", nil, ""); status != http.StatusBadRequest {
		t.Fatalf("a paid session expired: %d", status)
	}
}

func TestSessionLapsesByItself(t *testing.T) {
	f := start(t)
	id := f.create()
	f.sb.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	if _, s := f.call("GET", "/v1/checkout/sessions/"+id, nil, ""); s["status"] != "expired" {
		t.Fatalf("%v", s)
	}
}

func TestRefund(t *testing.T) {
	f := start(t)
	id := f.create()
	f.press(id, "approve")
	f.next()
	_, s := f.call("GET", "/v1/checkout/sessions/"+id, nil, "")
	intent := s["payment_intent"].(string)
	if status, body := f.call("POST", "/v1/refunds", url.Values{"payment_intent": {intent}, "amount": {"1"}}, ""); status != http.StatusBadRequest {
		t.Fatalf("a partial refund: %d %v", status, body)
	}
	body := url.Values{"payment_intent": {intent}}
	status, first := f.call("POST", "/v1/refunds", body, "refund-1")
	if status != http.StatusOK || first["status"] != "succeeded" || first["amount"] != 125050.0 {
		t.Fatalf("%d %v", status, first)
	}
	if status, again := f.call("POST", "/v1/refunds", body, "refund-1"); status != http.StatusOK || again["id"] != first["id"] {
		t.Fatalf("the same key: %d %v", status, again)
	}
	if status, again := f.call("POST", "/v1/refunds", body, "refund-2"); status != http.StatusBadRequest || errorCode(again) != "charge_already_refunded" {
		t.Fatalf("a second refund: %d %v", status, again)
	}
	if status, none := f.call("POST", "/v1/refunds", url.Values{"payment_intent": {"pi_none"}}, ""); status != http.StatusNotFound {
		t.Fatalf("%d %v", status, none)
	}
}

func TestMoney(t *testing.T) {
	for _, tc := range []struct {
		cents          int64
		currency, lang string
		want           string
	}{
		{3500, "usd", "en", "$35"}, {3550, "usd", "en", "$35.50"}, {3505, "usd", "es", "$35,05"},
		{123456789, "usd", "en", "$1,234,567.89"}, {100000, "usd", "es", "$1.000"}, {99, "eur", "en", "EUR 0.99"},
	} {
		if got := money(tc.cents, tc.currency, tc.lang); got != tc.want {
			t.Errorf("money(%d, %s, %s) = %q, want %q", tc.cents, tc.currency, tc.lang, got, tc.want)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	good := map[string]string{"PSP_PUBLIC_URL": "http://localhost:8090/", "PSP_SECRET_KEY": key,
		"PSP_WEBHOOK_URL": "http://gateway:8080/v1/payments/webhooks/stripe", "PSP_WEBHOOK_SECRET": secret}
	cfg, err := LoadConfig(func(k string) string { return good[k] })
	if err != nil || cfg.Addr != DefaultAddr || cfg.PublicURL != "http://localhost:8090" {
		t.Fatalf("%+v %v", cfg, err)
	}
	for name, change := range map[string][2]string{
		"a live key": {"PSP_SECRET_KEY", "sk_live_x"}, "no webhook secret": {"PSP_WEBHOOK_SECRET", ""},
		"no webhook": {"PSP_WEBHOOK_URL", ""}, "a relative page": {"PSP_PUBLIC_URL", "/pay"},
	} {
		if _, err := LoadConfig(func(k string) string {
			if k == change[0] {
				return change[1]
			}
			return good[k]
		}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
