package e2e

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
)

type draft struct {
	ID          string         `json:"id"`
	Slug        string         `json:"slug"`
	Status      string         `json:"status"`
	Version     int            `json:"version"`
	Capacity    int            `json:"capacity"`
	Description *string        `json:"description"`
	SeatMap     map[string]any `json:"seatMap"`
}

// TestBusinessDraftsAnEvent is C11's drafts end to end (TicketStudio F3 slice d): a business
// member starts a draft from its details, fills it in with PATCH at the version it read, is
// told what publishing still needs, and publishes. Another business never sees it, a stale
// version is refused, and a published event's layout no longer changes.
func TestBusinessDraftsAnEvent(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	owner, _ := newBusinessMember(t, base, admin)
	rival, _ := newBusinessMember(t, base, admin)

	// expect checks the status and reads a draft from the body.
	expect := func(want int, resp *http.Response, body []byte) draft {
		t.Helper()
		var d draft
		if resp.StatusCode != want || json.Unmarshal(body, &d) != nil {
			t.Fatalf("want %d: %d %s", want, resp.StatusCode, body)
		}
		return d
	}
	errorOf := func(body []byte) (code string, details json.RawMessage) {
		var e struct {
			Error struct {
				Code    string          `json:"code"`
				Details json.RawMessage `json:"details"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		return e.Error.Code, e.Error.Details
	}
	patch := func(id, token string, body map[string]any) (*http.Response, []byte) {
		return do(t, http.MethodPatch, base+"/v1/events/"+id, body, bearer(token))
	}

	slug := "e2e-draft-" + suffix()
	r, b := do(t, http.MethodPost, base+"/v1/events", map[string]any{
		"slug": slug, "name": "E2E draft", "startsAt": "2027-06-01T20:00:00-05:00", "currency": "USD",
		"description": "Two bands.",
	}, bearer(owner))
	id := expect(http.StatusCreated, r, b).ID
	r, b = do(t, http.MethodGet, base+"/v1/business/events/"+id, nil, bearer(owner))
	if d := expect(http.StatusOK, r, b); d.Status != "draft" || d.Version != 1 || d.Capacity != 0 || d.SeatMap != nil {
		t.Fatalf("a new draft: %+v", d)
	}

	t.Run("another business gets 404 reading or patching it", func(t *testing.T) {
		if r, b := do(t, http.MethodGet, base+"/v1/business/events/"+id, nil, bearer(rival)); r.StatusCode != http.StatusNotFound {
			t.Errorf("read: %d %s", r.StatusCode, b)
		}
		if r, b := patch(id, rival, map[string]any{"version": 1, "name": "Mine"}); r.StatusCode != http.StatusNotFound {
			t.Errorf("patch: %d %s", r.StatusCode, b)
		}
	})

	t.Run("the public never reads it and a buyer cannot patch it", func(t *testing.T) {
		if r, _ := do(t, http.MethodGet, base+"/v1/events/"+id, nil, nil); r.StatusCode != http.StatusNotFound {
			t.Errorf("public read: %d", r.StatusCode)
		}
		if r, b := patch(id, newBuyer(t, base), map[string]any{"version": 1}); r.StatusCode != http.StatusForbidden {
			t.Errorf("buyer patch: %d %s", r.StatusCode, b)
		}
	})

	whole := event(slug)
	unpriced := map[string]any{"blocks": []any{
		map[string]any{"kind": "standing", "id": "pista", "name": "Pista", "capacity": 50},
	}}
	r, b = patch(id, owner, map[string]any{"version": 1, "venue": whole["venue"], "seatMap": unpriced, "description": nil})
	if d := expect(http.StatusOK, r, b); d.Version != 2 || d.Capacity != 50 || d.Description != nil || d.Slug != slug {
		t.Fatalf("after a patch: %+v", d)
	}

	t.Run("a stale version is 409 version_conflict", func(t *testing.T) {
		r, b := patch(id, owner, map[string]any{"version": 1, "name": "Late"})
		if code, _ := errorOf(b); r.StatusCode != http.StatusConflict || code != "version_conflict" {
			t.Errorf("%d %s", r.StatusCode, b)
		}
	})

	r, b = do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, bearer(owner))
	code, details := errorOf(b)
	var incomplete struct{ Missing []string }
	_ = json.Unmarshal(details, &incomplete)
	if r.StatusCode != http.StatusUnprocessableEntity || code != "event_incomplete" || !slices.Equal(incomplete.Missing, []string{"prices", "limits"}) {
		t.Fatalf("publish incomplete: %d %s", r.StatusCode, b)
	}

	r, b = patch(id, owner, map[string]any{"version": 2, "seatMap": whole["seatMap"], "limits": whole["limits"]})
	done := expect(http.StatusOK, r, b)
	r, b = do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, bearer(owner))
	if p := expect(http.StatusOK, r, b); p.Status != "published" || p.Version != done.Version+1 || p.Capacity != 40 {
		t.Fatalf("published: %+v", p)
	}
	r, b = patch(id, owner, map[string]any{"version": done.Version + 1, "seatMap": whole["seatMap"]})
	if code, _ := errorOf(b); r.StatusCode != http.StatusConflict || code != "event_not_draft" {
		t.Errorf("layout patch after publish: %d %s", r.StatusCode, b)
	}
}
