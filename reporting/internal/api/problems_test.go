package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/listerineh/ticketmesh/reporting/internal/store"
)

const (
	letterID     = "f0000000-0000-4000-8000-000000000001"
	problemsPath = "/v1/admin/reports/problems"
	retriesPath  = "/v1/admin/audit/retries"
	retryPath    = problemsPath + "/" + letterID + "/retry"
)

func ptr(s string) *string { return &s }

var (
	orderID = ptr("d0000000-0000-4000-8000-000000000001")
	retried = store.Retry{
		ID: "a0000000-0000-4000-8000-000000000004", At: time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC),
		Actor:    store.Actor{ID: "b0000000-0000-4000-8000-000000000003", Email: "admin@sample.test"},
		LetterID: letterID, Subject: "orders.refund.requested", Consumer: "payments-refunds",
		OrderID: orderID, EventID: ptr(eventID), Reason: "The payment provider is back; finish the refund.",
	}
	asNamedAdmin = map[string]string{"X-User-Id": "a", "X-User-Roles": "admin", "X-User-Email": "admin@sample.test"}
)

func post(s Store, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	New(s, Config{}).ServeHTTP(w, r)
	return w
}

func errorCode(w *httptest.ResponseRecorder) string {
	var e struct{ Error struct{ Code string } }
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	return e.Error.Code
}

func TestProblemsAreTheContractsExample(t *testing.T) {
	s := fakeStore{problems: store.Problems{
		From: "2026-12-16", To: "2026-12-22",
		Failed: []store.FailedPayments{{Day: "2026-12-22", Reason: "declined", Count: 4}},
		Items: []store.Problem{
			{Kind: store.DeadLetterKind, ID: letterID, At: time.Date(2026, 12, 22, 15, 45, 0, 0, time.UTC), OrderID: orderID, EventID: ptr(eventID),
				Subject: "orders.refund.requested", Consumer: "payments-refunds", Error: "provider unavailable"},
			{Kind: store.RefundUnfinished, ID: *orderID, At: time.Date(2026, 12, 22, 15, 30, 0, 0, time.UTC), OrderID: orderID, EventID: ptr(eventID),
				AmountCents: 5000, Currency: "USD", Cause: "event_cancelled"},
		},
	}}
	sameAsExample(t, get(s, problemsPath, asAdmin), "admin.problem-page.v1.json")
}

func TestTheRetriesAreTheContractsExamples(t *testing.T) {
	var asked string
	s := fakeStore{asked: &asked, retries: []store.Retry{retried}}
	sameAsExample(t, get(s, retriesPath, asAdmin), "admin.audit-retry-page.v1.json")
	sameAsExample(t, post(s, retryPath, `{"reason":"  Back again. "}`, asNamedAdmin), "admin.audit-retry.v1.json")
	if asked != letterID+" a admin@sample.test Back again." {
		t.Errorf("asked the store %q", asked)
	}
}

func TestBothListsPageByAnOpaqueCursor(t *testing.T) {
	for path, s := range map[string]fakeStore{
		problemsPath: {problems: store.Problems{More: true, Items: []store.Problem{{Kind: store.DeadLetterKind, ID: letterID, At: since.Add(1234 * time.Microsecond)}}}},
		retriesPath:  {more: true, retries: []store.Retry{{ID: letterID, At: since.Add(1234 * time.Microsecond)}}},
	} {
		var asked string
		s.asked = &asked
		var page struct{ NextCursor *string }
		w := get(s, path, asAdmin)
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.NextCursor == nil || asked != "50" {
			t.Fatalf("%s: %s, asked %q", path, w.Body, asked)
		}
		get(s, path+"?limit=100&cursor="+*page.NextCursor, asAdmin)
		if want := "100 2026-12-15T15:00:00.001234Z " + letterID; asked != want {
			t.Errorf("%s: asked %q, want %q", path, asked, want)
		}
		for query, want := range map[string]string{
			"?limit=0": "validation_failed", "?limit=101": "validation_failed", "?limit=x": "validation_failed",
			"?cursor=nope": "invalid_cursor", "?cursor=WyJhIiwiYiJd": "invalid_cursor",
		} {
			if w := get(s, path+query, asAdmin); w.Code != http.StatusBadRequest || errorCode(w) != want {
				t.Errorf("%s%s: %d %s, want %s", path, query, w.Code, w.Body, want)
			}
		}
		if w := get(s, path, asMember); w.Code != http.StatusForbidden || errorCode(w) != "insufficient_role" {
			t.Errorf("%s, a member: %d %s", path, w.Code, w.Body)
		}
		if w := get(s, path, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s, nobody: %d", path, w.Code)
		}
	}
}

func TestARetryRefuses(t *testing.T) {
	ok, long := `{"reason":"x"}`, `{"reason":"`+strings.Repeat("é", 501)+`"}`
	for name, c := range map[string]struct {
		err     error
		path    string
		body    string
		headers map[string]string
		status  int
		code    string
	}{
		"nobody":                {nil, retryPath, ok, nil, 401, "unauthorized"},
		"a member":              {nil, retryPath, ok, asMember, 403, "insufficient_role"},
		"an admin with no name": {nil, retryPath, ok, asAdmin, 403, "insufficient_role"},
		"no body":               {nil, retryPath, "", asNamedAdmin, 400, "validation_failed"},
		"a blank reason":        {nil, retryPath, `{"reason":"  "}`, asNamedAdmin, 400, "validation_failed"},
		"a long reason":         {nil, retryPath, long, asNamedAdmin, 400, "validation_failed"},
		"a NUL in the reason":   {nil, retryPath, `{"reason":"a\u0000b"}`, asNamedAdmin, 400, "validation_failed"},
		"not an id":             {nil, problemsPath + "/nope/retry", ok, asNamedAdmin, 404, "not_found"},
		"unknown":               {store.ErrNotFound, retryPath, ok, asNamedAdmin, 404, "not_found"},
		"retried before":        {store.ErrAlreadyRetried, retryPath, ok, asNamedAdmin, 409, "already_retried"},
		"a refund":              {store.ErrNotRetryable, retryPath, ok, asNamedAdmin, 409, "not_retryable"},
		"the bus is down":       {errors.New("down"), retryPath, ok, asNamedAdmin, 500, "internal"},
	} {
		w := post(fakeStore{err: c.err, retries: []store.Retry{retried}}, c.path, c.body, c.headers)
		if w.Code != c.status || errorCode(w) != c.code {
			t.Errorf("%s: %d %s, want %d %s", name, w.Code, w.Body, c.status, c.code)
		}
	}
	if w := post(fakeStore{retries: []store.Retry{retried}}, retryPath, `{"reason":"`+strings.Repeat("é", 500)+`"}`, asNamedAdmin); w.Code != http.StatusOK {
		t.Errorf("500 characters: %d %s", w.Code, w.Body)
	}
}
