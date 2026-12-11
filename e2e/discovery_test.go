package e2e

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

// Lists by city (C12) and the cities on sale (C13), through the gateway and the catalog sidecar,
// both public. A city of its own per run keeps other tests' events out of the counts.
func TestListsByCityThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	city := "E2E Ciudad Á " + suffix()
	key := "e2e ciudad a " + city[len("E2E Ciudad Á "):]
	var ids []string
	for i, startsAt := range []string{"2027-06-02T20:00:00-05:00", "2027-06-01T20:00:00-05:00"} {
		ev := event("e2e-city-" + suffix())
		ev["startsAt"] = startsAt
		// Two spellings of one city.
		ev["venue"] = map[string]any{"name": "Teatro", "city": map[bool]string{true: city, false: "  " + key + " "}[i == 0]}
		resp, body := do(t, http.MethodPost, base+"/v1/events", ev, asOrganizer(t))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create: %d %s", resp.StatusCode, body)
		}
		var created catalogEvent
		_ = json.Unmarshal(body, &created)
		if resp, body := do(t, http.MethodPost, base+"/v1/events/"+created.ID+"/publish", nil, asOrganizer(t)); resp.StatusCode != http.StatusOK {
			t.Fatalf("publish: %d %s", resp.StatusCode, body)
		}
		ids = append(ids, created.ID)
	}

	resp, body := do(t, http.MethodGet, base+"/v1/events?status=published&city="+url.QueryEscape(key), nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list by city: %d %s", resp.StatusCode, body)
	}
	var page struct{ Items []catalogEvent }
	_ = json.Unmarshal(body, &page)
	if len(page.Items) != 2 || page.Items[0].ID != ids[1] || page.Items[1].ID != ids[0] {
		t.Fatalf("city %q lists %+v, want %v soonest first", key, page.Items, []string{ids[1], ids[0]})
	}

	resp, body = do(t, http.MethodGet, base+"/v1/events/cities", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cities: %d %s", resp.StatusCode, body)
	}
	var cities struct {
		Items []struct {
			Key    string
			Name   string
			Events int
		}
	}
	_ = json.Unmarshal(body, &cities)
	found := false
	for _, c := range cities.Items {
		if c.Key == key {
			found = true
			// The soonest event wrote it in lower case; catalog stores the city trimmed.
			if c.Events != 2 || c.Name != key {
				t.Fatalf("city %+v, want 2 events named %q, as its soonest event writes it", c, key)
			}
		}
	}
	if !found {
		t.Fatalf("city %q not in %s", key, body)
	}

	if resp, body := do(t, http.MethodGet, base+"/v1/events?from=tomorrow", nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad from: %d %s", resp.StatusCode, body)
	}
}
