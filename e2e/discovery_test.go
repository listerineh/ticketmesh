package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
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

// An event's pin (C15, TicketStudio F4 slice b): a business sets it on a draft with PATCH, it is
// published with the event and read back by anyone, its city is centred on it in C13, and once
// published it no longer moves.
func TestEventPinThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	owner, _ := newBusinessMember(t, base, login(t, base, adminCreds()))
	city := "E2E Pin " + suffix()
	ev := event("e2e-pin-" + suffix())
	ev["venue"] = map[string]any{"name": "Teatro", "city": city}
	resp, body := do(t, http.MethodPost, base+"/v1/events", ev, bearer(owner))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var created catalogEvent
	_ = json.Unmarshal(body, &created)

	pin := map[string]any{"lat": -0.21289, "lng": -78.49428}
	venue := map[string]any{"name": "Teatro", "city": city, "coordinates": pin}
	if resp, body := do(t, http.MethodPatch, base+"/v1/events/"+created.ID, map[string]any{"version": 1, "venue": venue}, bearer(owner)); resp.StatusCode != http.StatusOK {
		t.Fatalf("patch the pin: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, http.MethodPost, base+"/v1/events/"+created.ID+"/publish", nil, bearer(owner)); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}

	resp, body = do(t, http.MethodGet, base+"/v1/events/"+created.ID, nil, nil)
	var read struct {
		Venue struct{ Coordinates *struct{ Lat, Lng float64 } }
	}
	_ = json.Unmarshal(body, &read)
	if resp.StatusCode != http.StatusOK || read.Venue.Coordinates == nil || read.Venue.Coordinates.Lat != -0.21289 || read.Venue.Coordinates.Lng != -78.49428 {
		t.Fatalf("public read: %d %s, want the pin", resp.StatusCode, body)
	}
	if bytes.Contains(body, []byte(`"location"`)) {
		t.Fatalf("the pin's GeoJSON copy is shown: %s", body)
	}

	_, body = do(t, http.MethodGet, base+"/v1/events/cities", nil, nil)
	var cities struct {
		Items []struct {
			Key    string
			Center *struct{ Lat, Lng float64 }
		}
	}
	_ = json.Unmarshal(body, &cities)
	key := "e2e pin " + city[len("E2E Pin "):]
	centred := false
	for _, c := range cities.Items {
		if c.Key == key {
			centred = c.Center != nil && c.Center.Lat == -0.21289 && c.Center.Lng == -78.49428
		}
	}
	if !centred {
		t.Fatalf("city %q is not centred on its event's pin: %s", key, body)
	}

	moved := map[string]any{"name": "Teatro", "city": city, "coordinates": map[string]any{"lat": 0, "lng": 0}}
	if resp, body := do(t, http.MethodPatch, base+"/v1/events/"+created.ID, map[string]any{"version": 2, "venue": moved}, bearer(owner)); resp.StatusCode != http.StatusConflict || !bytes.Contains(body, []byte("event_not_draft")) {
		t.Fatalf("moving a published event's pin: %d %s, want 409 event_not_draft", resp.StatusCode, body)
	}
}

// Events near a point (C14, TicketStudio F4 slice c), through the gateway and the catalog sidecar,
// public: catalog's 2dsphere index and $geoNear. A point of its own per run, in the Southern
// Ocean, keeps other runs' pins out of the radius.
func TestEventsNearThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	lat, lng := -60-rand.Float64()*5, -170+rand.Float64()*100
	// A degree of latitude is 111.319 km on $geoNear's sphere.
	pinAt := func(km float64) map[string]any { return map[string]any{"lat": lat + km/111.319, "lng": lng} }
	var ids []string
	for _, km := range []float64{3, 0.5} {
		ev := event("e2e-near-" + suffix())
		ev["venue"] = map[string]any{"name": "Teatro", "city": "E2E Near", "coordinates": pinAt(km)}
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

	near := func(radiusKm int) []struct {
		ID             string
		DistanceMetres int
	} {
		t.Helper()
		resp, body := do(t, http.MethodGet, fmt.Sprintf("%s/v1/events/near?lat=%f&lng=%f&radiusKm=%d", base, lat, lng, radiusKm), nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("near: %d %s", resp.StatusCode, body)
		}
		var page struct {
			Items []struct {
				ID             string
				DistanceMetres int
			}
		}
		_ = json.Unmarshal(body, &page)
		return page.Items
	}
	if got := near(1); len(got) != 1 || got[0].ID != ids[1] || got[0].DistanceMetres < 490 || got[0].DistanceMetres > 510 {
		t.Fatalf("within 1 km: %+v, want only %s at about 500 m", got, ids[1])
	}
	if got := near(5); len(got) != 2 || got[0].ID != ids[1] || got[1].ID != ids[0] || got[1].DistanceMetres < 2990 || got[1].DistanceMetres > 3010 {
		t.Fatalf("within 5 km: %+v, want %v nearest first", got, []string{ids[1], ids[0]})
	}

	if resp, body := do(t, http.MethodGet, base+"/v1/events/near?lat=91&lng=0", nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad point: %d %s", resp.StatusCode, body)
	}
}

// Cache headers on the public reads (B14, TicketStudio F4 slice c): catalog's Cache-Control and
// ETag come through the sidecar and the gateway, a request with that tag gets 304 with no body,
// and a write gets neither.
func TestPublicReadsAreCacheableThroughGateway(t *testing.T) {
	base := gatewayURL(t)
	const cache = "public, max-age=0, s-maxage=60, stale-while-revalidate=300"
	ev := event("e2e-cache-" + suffix())
	resp, body := do(t, http.MethodPost, base+"/v1/events", ev, asOrganizer(t))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Cache-Control") != "" || resp.Header.Get("ETag") != "" {
		t.Fatalf("a write is cacheable: %q %q", resp.Header.Get("Cache-Control"), resp.Header.Get("ETag"))
	}
	var created catalogEvent
	_ = json.Unmarshal(body, &created)
	if resp, body := do(t, http.MethodPost, base+"/v1/events/"+created.ID+"/publish", nil, asOrganizer(t)); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", resp.StatusCode, body)
	}

	for _, path := range []string{"/v1/events?status=published&limit=1", "/v1/events/cities", "/v1/events/near?lat=0&lng=0", "/v1/events/" + created.ID, "/v1/events/slug/" + ev["slug"].(string)} {
		resp, body := do(t, http.MethodGet, base+path, nil, nil)
		etag := resp.Header.Get("ETag")
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != cache || etag == "" {
			t.Fatalf("%s: %d cache-control %q etag %q %s", path, resp.StatusCode, resp.Header.Get("Cache-Control"), etag, body)
		}
		if path != "/v1/events/"+created.ID {
			continue
		}
		again, body := do(t, http.MethodGet, base+path, nil, map[string]string{"If-None-Match": etag})
		if again.StatusCode != http.StatusNotModified || len(body) != 0 || again.Header.Get("ETag") != etag {
			t.Fatalf("revalidating %s: %d etag %q body %q, want 304 and no body", path, again.StatusCode, again.Header.Get("ETag"), body)
		}
	}
}
