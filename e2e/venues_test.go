package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// venueBody is a C10 venue: details and one saved layout, blocks without prices.
func venueBody(name string) map[string]any {
	return map[string]any{
		"name":        name,
		"address":     "E2E avenue 1",
		"city":        "Quito",
		"coordinates": map[string]any{"lat": -0.18, "lng": -78.47},
		"layouts": []any{map[string]any{
			"id":   "standard",
			"name": "Standard",
			"blocks": []any{
				map[string]any{"kind": "seated", "id": "platea", "name": "Platea", "rows": []any{map[string]any{"label": "A", "seats": 10, "gaps": []int{5}}}},
				map[string]any{"kind": "standing", "id": "pista", "name": "Pista", "capacity": 40},
			},
		}},
	}
}

type venue struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version int    `json:"version"`
}

// TestBusinessKeepsItsVenues is C10's acceptance (TicketStudio F3 task c2): a business saves a
// venue, reads and edits it with its version; a stale save is 409; another business gets 404,
// a buyer 403, and the list is the business's own, the last changed first.
func TestBusinessKeepsItsVenues(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	owner, _ := newBusinessMember(t, base, admin)
	rival, _ := newBusinessMember(t, base, admin)

	r, b := do(t, http.MethodPost, base+"/v1/business/venues", venueBody("E2E hall"), bearer(owner))
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", r.StatusCode, b)
	}
	var created venue
	_ = json.Unmarshal(b, &created)
	if created.Version != 1 || strings.Contains(string(b), "businessId") {
		t.Fatalf("created venue: %s", b)
	}
	at := base + "/v1/business/venues/" + created.ID

	if r, b := do(t, http.MethodGet, at, nil, bearer(owner)); r.StatusCode != http.StatusOK {
		t.Fatalf("read: %d %s", r.StatusCode, b)
	}
	saved := venueBody("E2E hall, renamed")
	saved["version"] = 1
	r, b = do(t, http.MethodPut, at, saved, bearer(owner))
	var after venue
	_ = json.Unmarshal(b, &after)
	if r.StatusCode != http.StatusOK || after.Version != 2 || after.Name != "E2E hall, renamed" {
		t.Fatalf("save: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodPut, at, saved, bearer(owner)); r.StatusCode != http.StatusConflict {
		t.Fatalf("a stale save: %d %s", r.StatusCode, b)
	}

	if r, b := do(t, http.MethodGet, at, nil, bearer(rival)); r.StatusCode != http.StatusNotFound {
		t.Fatalf("another business reads: %d %s", r.StatusCode, b)
	}
	rivalSave := venueBody("Taken")
	rivalSave["version"] = 2
	if r, b := do(t, http.MethodPut, at, rivalSave, bearer(rival)); r.StatusCode != http.StatusNotFound {
		t.Fatalf("another business saves: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodGet, base+"/v1/business/venues", nil, bearer(newBuyer(t, base))); r.StatusCode != http.StatusForbidden {
		t.Fatalf("a buyer lists: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodPost, base+"/v1/business/venues", venueBody("No"), nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous creates: %d %s", r.StatusCode, b)
	}
	priced := venueBody("Priced")
	priced["layouts"].([]any)[0].(map[string]any)["blocks"].([]any)[1].(map[string]any)["priceCents"] = 1500
	if r, b := do(t, http.MethodPost, base+"/v1/business/venues", priced, bearer(owner)); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("a saved layout with a price: %d %s", r.StatusCode, b)
	}

	r, b = do(t, http.MethodPost, base+"/v1/business/venues", venueBody("E2E second hall"), bearer(owner))
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("second venue: %d %s", r.StatusCode, b)
	}
	var second venue
	_ = json.Unmarshal(b, &second)
	r, b = do(t, http.MethodGet, base+"/v1/business/venues", nil, bearer(owner))
	var page struct {
		Items      []venue `json:"items"`
		NextCursor *string `json:"nextCursor"`
	}
	_ = json.Unmarshal(b, &page)
	if r.StatusCode != http.StatusOK || len(page.Items) != 2 || page.Items[0].ID != second.ID || page.Items[1].ID != created.ID {
		t.Fatalf("my venues, the last changed first: %d %s", r.StatusCode, b)
	}
	r, b = do(t, http.MethodGet, base+"/v1/business/venues", nil, bearer(rival))
	_ = json.Unmarshal(b, &page)
	if r.StatusCode != http.StatusOK || len(page.Items) != 0 {
		t.Fatalf("another business's list: %d %s", r.StatusCode, b)
	}
}
