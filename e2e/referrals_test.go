package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestBusinessReferralCodes is phase 15, TicketStudio's F5 slice (a), task a2c: a business makes
// referral codes for its published events through the gateway (C16). promotions learns who owns
// an event from catalog.event.published, so the first code waits for that message; a draft, a
// rival's event and an unknown one are all 404, a code is unique across the platform, and the
// list pages the newest first. Slice (b), task b2: a link opened (C17) answers where the code
// leads, counts a visitor once a code and UTC day, and never counts a code that is off.
func TestBusinessReferralCodes(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	owner, _ := newBusinessMember(t, base, admin)
	rival, _ := newBusinessMember(t, base, admin)

	type referral struct {
		Code     string `json:"code"`
		EventID  string `json:"eventId"`
		Label    string `json:"label"`
		Discount *struct {
			Kind    string `json:"kind"`
			Percent int    `json:"percent"`
		} `json:"discount"`
		Active bool `json:"active"`
		Used   bool `json:"used"`
	}
	type page struct {
		Items      []referral `json:"items"`
		NextCursor *string    `json:"nextCursor"`
	}
	codeOf := func(body []byte) string {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		return e.Error.Code
	}
	newEvent := func(publish bool) string {
		t.Helper()
		r, b := do(t, http.MethodPost, base+"/v1/events", event("e2e-ref-"+suffix()), bearer(owner))
		var d draft
		if r.StatusCode != http.StatusCreated || json.Unmarshal(b, &d) != nil {
			t.Fatalf("create: %d %s", r.StatusCode, b)
		}
		if publish {
			if r, b := do(t, http.MethodPost, base+"/v1/events/"+d.ID+"/publish", nil, bearer(owner)); r.StatusCode != http.StatusOK {
				t.Fatalf("publish: %d %s", r.StatusCode, b)
			}
		}
		return d.ID
	}
	referrals := func(id string) string { return base + "/v1/business/events/" + id + "/referrals" }
	code := func(prefix string) string { return prefix + "-" + strings.ToUpper(suffix()) } // 4 + 1 + 8 characters
	body := func(c string) map[string]any {
		return map[string]any{"code": c, "label": "Radio Cuenca", "discount": map[string]any{"kind": "percent", "percent": 20}, "maxTickets": 50}
	}

	published, draftID := newEvent(true), newEvent(false)
	radio := code("RDIO")

	// The first code waits for catalog.event.published to reach promotions.
	var created referral
	start := time.Now()
	eventually(t, 10*time.Second, func() string {
		r, b := do(t, http.MethodPost, referrals(published), body(radio), bearer(owner))
		if r.StatusCode != http.StatusCreated {
			return r.Status + " " + string(b)
		}
		if r.Header.Get("Location") != "/v1/business/events/"+published+"/referrals/"+radio || json.Unmarshal(b, &created) != nil {
			return "location " + r.Header.Get("Location") + ", body " + string(b)
		}
		return ""
	})
	t.Logf("publish → first code accepted: %s", time.Since(start).Round(time.Millisecond))
	if created.EventID != published || !created.Active || created.Used || created.Discount == nil || created.Discount.Percent != 20 {
		t.Fatalf("created %+v", created)
	}

	t.Run("a code is unique across the platform", func(t *testing.T) {
		r, b := do(t, http.MethodPost, referrals(published), body(radio), bearer(owner))
		if r.StatusCode != http.StatusConflict || codeOf(b) != "code_taken" {
			t.Fatalf("%d %s", r.StatusCode, b)
		}
	})
	t.Run("a draft, a rival's event and an unknown one are 404", func(t *testing.T) {
		for name, c := range map[string]struct{ id, token string }{
			"draft":         {draftID, owner},
			"rival's event": {published, rival},
			"unknown event": {"e0000000-0000-4000-8000-00000000dead", owner},
		} {
			if r, b := do(t, http.MethodPost, referrals(c.id), body(code("OTHR")), bearer(c.token)); r.StatusCode != http.StatusNotFound {
				t.Errorf("create on %s: %d %s", name, r.StatusCode, b)
			}
			if r, b := do(t, http.MethodGet, referrals(c.id), nil, bearer(c.token)); r.StatusCode != http.StatusNotFound {
				t.Errorf("list on %s: %d %s", name, r.StatusCode, b)
			}
		}
		if r, b := do(t, http.MethodPatch, referrals(published)+"/"+radio, map[string]any{"active": false}, bearer(rival)); r.StatusCode != http.StatusNotFound {
			t.Errorf("a rival's patch: %d %s", r.StatusCode, b)
		}
	})
	t.Run("the list pages the newest first", func(t *testing.T) {
		plain := code("PLAN")
		r, b := do(t, http.MethodPost, referrals(published), map[string]any{"code": plain, "label": "Instagram", "discount": nil, "maxTickets": nil}, bearer(owner))
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("second code: %d %s", r.StatusCode, b)
		}
		var first, second page
		r, b = do(t, http.MethodGet, referrals(published)+"?limit=1", nil, bearer(owner))
		if r.StatusCode != http.StatusOK || json.Unmarshal(b, &first) != nil || len(first.Items) != 1 || first.Items[0].Code != plain || first.NextCursor == nil {
			t.Fatalf("first page: %d %s", r.StatusCode, b)
		}
		r, b = do(t, http.MethodGet, referrals(published)+"?limit=1&cursor="+*first.NextCursor, nil, bearer(owner))
		if r.StatusCode != http.StatusOK || json.Unmarshal(b, &second) != nil || len(second.Items) != 1 || second.Items[0].Code != radio || second.NextCursor != nil {
			t.Fatalf("second page: %d %s", r.StatusCode, b)
		}
		if r, b := do(t, http.MethodGet, referrals(published)+"?cursor=not-ours", nil, bearer(owner)); r.StatusCode != http.StatusBadRequest || codeOf(b) != "invalid_cursor" {
			t.Fatalf("a bad cursor: %d %s", r.StatusCode, b)
		}
	})
	t.Run("a patch turns a code off and renames it", func(t *testing.T) {
		r, b := do(t, http.MethodPatch, referrals(published)+"/"+radio, map[string]any{"label": "Radio", "active": false}, bearer(owner))
		var got referral
		if r.StatusCode != http.StatusOK || json.Unmarshal(b, &got) != nil || got.Label != "Radio" || got.Active || got.Discount == nil {
			t.Fatalf("%d %s", r.StatusCode, b)
		}
		if r, b := do(t, http.MethodPatch, referrals(published)+"/"+radio, map[string]any{}, bearer(owner)); r.StatusCode != http.StatusBadRequest || codeOf(b) != "validation_failed" {
			t.Fatalf("an empty patch: %d %s", r.StatusCode, b)
		}
	})
	t.Run("a link opened leads to the event and counts once a visitor and day (C17)", func(t *testing.T) {
		r, b := do(t, http.MethodGet, base+"/v1/events/"+published, nil, nil)
		var ev struct{ Slug string }
		if r.StatusCode != http.StatusOK || json.Unmarshal(b, &ev) != nil || ev.Slug == "" {
			t.Fatalf("the event: %d %s", r.StatusCode, b)
		}
		link := code("LINK")
		if r, b := do(t, http.MethodPost, referrals(published), body(link), bearer(owner)); r.StatusCode != http.StatusCreated {
			t.Fatalf("the code: %d %s", r.StatusCode, b)
		}
		type visit struct {
			Code      string `json:"code"`
			Active    bool   `json:"active"`
			EventID   string `json:"eventId"`
			EventSlug string `json:"eventSlug"`
			Counted   bool   `json:"counted"`
		}
		ana, ben := map[string]any{"visitorHash": strings.Repeat("a", 64)}, map[string]any{"visitorHash": strings.Repeat("b", 64)}
		raw, _ := json.Marshal(ana)
		if err := validateContract("promotions.visit", raw); err != nil {
			t.Fatal(err)
		}
		open := func(c string, who map[string]any) visit {
			t.Helper()
			// Public: TicketStudio's BFF calls it with no token.
			r, b := do(t, http.MethodPost, base+"/v1/referrals/"+c+"/visits", who, nil)
			var v visit
			if r.StatusCode != http.StatusOK || json.Unmarshal(b, &v) != nil {
				t.Fatalf("visit %s: %d %s", c, r.StatusCode, b)
			}
			return v
		}
		first := open(strings.ToLower(link), ana)
		if first.Code != link || first.EventID != published || first.EventSlug != ev.Slug || !first.Active || !first.Counted {
			t.Fatalf("first visit, the code typed in lower case: %+v", first)
		}
		if again := open(link, ana); again.Counted {
			t.Fatalf("the same visitor again that day counted: %+v", again)
		}
		if other := open(link, ben); !other.Counted {
			t.Fatalf("another visitor did not count: %+v", other)
		}
		if r, b := do(t, http.MethodPatch, referrals(published)+"/"+link, map[string]any{"active": false}, bearer(owner)); r.StatusCode != http.StatusOK {
			t.Fatalf("turn off: %d %s", r.StatusCode, b)
		}
		if off := open(link, map[string]any{"visitorHash": strings.Repeat("c", 64)}); off.Active || off.Counted || off.EventSlug != ev.Slug {
			t.Fatalf("a code that is off still leads to the event, uncounted: %+v", off)
		}
		if r, b := do(t, http.MethodPost, base+"/v1/referrals/NOPE-"+strings.ToUpper(suffix())+"/visits", ana, nil); r.StatusCode != http.StatusNotFound || codeOf(b) != "not_found" {
			t.Fatalf("an unknown code: %d %s", r.StatusCode, b)
		}
		if r, b := do(t, http.MethodPost, base+"/v1/referrals/"+link+"/visits", map[string]any{"visitorHash": "203.0.113.7"}, nil); r.StatusCode != http.StatusBadRequest || codeOf(b) != "validation_failed" {
			t.Fatalf("an IP for a visitor: %d %s", r.StatusCode, b)
		}
	})
	t.Run("buyers and anonymous callers are refused", func(t *testing.T) {
		buyer := newBuyer(t, base)
		if r, b := do(t, http.MethodGet, referrals(published), nil, bearer(buyer)); r.StatusCode != http.StatusForbidden {
			t.Errorf("buyer: %d %s", r.StatusCode, b)
		}
		if r, b := do(t, http.MethodPost, referrals(published), body(code("ANON")), nil); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("anonymous: %d %s", r.StatusCode, b)
		}
	})
}
