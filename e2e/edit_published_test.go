package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestBusinessEditsAPublishedEvent is F3 slice e, task e1: once published, an event's name, date
// and description still change, at the version it was read at, and the public page shows the
// change at once. Its layout, prices and limits made its inventory, so a patch that names any
// of them is 409 event_not_draft, and nothing changes.
func TestBusinessEditsAPublishedEvent(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	owner, _ := newBusinessMember(t, base, admin)
	rival, _ := newBusinessMember(t, base, admin)

	read := func(want int, resp *http.Response, body []byte) (d struct {
		draft
		Name     string `json:"name"`
		StartsAt string `json:"startsAt"`
	}) {
		t.Helper()
		if resp.StatusCode != want || json.Unmarshal(body, &d) != nil {
			t.Fatalf("want %d: %d %s", want, resp.StatusCode, body)
		}
		return d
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
	patch := func(id, token string, body map[string]any) (*http.Response, []byte) {
		return do(t, http.MethodPatch, base+"/v1/events/"+id, body, bearer(token))
	}

	whole := event("e2e-edit-" + suffix())
	r, b := do(t, http.MethodPost, base+"/v1/events", whole, bearer(owner))
	id := read(http.StatusCreated, r, b).ID
	r, b = do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, bearer(owner))
	pub := read(http.StatusOK, r, b)

	r, b = patch(id, owner, map[string]any{
		"version": pub.Version, "name": "E2E renamed", "startsAt": "2027-07-01T21:00:00-05:00", "description": "Doors at 19:00.",
	})
	edited := read(http.StatusOK, r, b)
	if edited.Status != "published" || edited.Version != pub.Version+1 || edited.Name != "E2E renamed" || edited.Capacity != pub.Capacity {
		t.Fatalf("after a details patch: %+v", edited)
	}
	r, b = do(t, http.MethodGet, base+"/v1/events/"+id, nil, nil)
	if p := read(http.StatusOK, r, b); p.Name != "E2E renamed" || p.StartsAt != "2027-07-02T02:00:00.000Z" || p.Description == nil || *p.Description != "Doors at 19:00." {
		t.Errorf("the public page: %+v", p)
	}

	for name, fields := range map[string]map[string]any{
		"the layout": {"seatMap": whole["seatMap"]},
		"the venue":  {"venue": whole["venue"]},
		"the limits": {"limits": map[string]any{"maxPerOrder": 2}},
		"a mix":      {"name": "Sneaky", "seatMap": whole["seatMap"]},
	} {
		t.Run(name+" is 409 event_not_draft", func(t *testing.T) {
			body := map[string]any{"version": edited.Version}
			for k, v := range fields {
				body[k] = v
			}
			if r, b := patch(id, owner, body); r.StatusCode != http.StatusConflict || codeOf(b) != "event_not_draft" {
				t.Errorf("%d %s", r.StatusCode, b)
			}
		})
	}

	t.Run("a stale version is 409 version_conflict", func(t *testing.T) {
		if r, b := patch(id, owner, map[string]any{"version": pub.Version, "name": "Late"}); r.StatusCode != http.StatusConflict || codeOf(b) != "version_conflict" {
			t.Errorf("%d %s", r.StatusCode, b)
		}
	})

	t.Run("another business gets 404", func(t *testing.T) {
		if r, b := patch(id, rival, map[string]any{"version": edited.Version, "name": "Mine"}); r.StatusCode != http.StatusNotFound {
			t.Errorf("%d %s", r.StatusCode, b)
		}
	})

	r, b = do(t, http.MethodGet, base+"/v1/business/events/"+id, nil, bearer(owner))
	if final := read(http.StatusOK, r, b); final.Version != edited.Version || final.Name != "E2E renamed" {
		t.Errorf("the refused patches changed it: %+v", final)
	}
}
