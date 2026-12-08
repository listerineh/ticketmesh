package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

type orderPage struct {
	Items      []orderOut `json:"items"`
	NextCursor *string    `json:"nextCursor"`
}

func myOrders(t *testing.T, base, token string, query url.Values) (*http.Response, orderPage, string) {
	t.Helper()
	resp, raw := do(t, http.MethodGet, base+"/v1/orders?"+query.Encode(), nil, bearer(token))
	var p orderPage
	_ = json.Unmarshal(raw, &p)
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	return resp, p, e.Error.Code
}

// TestMyOrdersThroughTheGateway is slice (e)'s C6: GET /v1/orders lists the
// caller's orders newest first, a page at a time by an opaque cursor, and
// never anyone else's.
func TestMyOrdersThroughTheGateway(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	ana, bo := newBuyer(t, base), newBuyer(t, base)

	var placed []string // oldest first
	for i := 1; i <= 3; i++ {
		resp, o := placeOrder(t, base, ana, fmt.Sprintf("c6-ana-%d-%s", i, suffix()), ev, fmt.Sprintf("platea-A-%d", i))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("order %d: %d %+v", i, resp.StatusCode, o)
		}
		placed = append(placed, o.OrderID)
	}

	t.Run("newest first, two then one", func(t *testing.T) {
		r, first, _ := myOrders(t, base, ana, url.Values{"limit": {"2"}})
		if r.StatusCode != http.StatusOK || len(first.Items) != 2 || first.NextCursor == nil {
			t.Fatalf("page 1: %d %+v", r.StatusCode, first)
		}
		if first.Items[0].OrderID != placed[2] || first.Items[1].OrderID != placed[1] {
			t.Fatalf("page 1 order: %+v, placed %v", first.Items, placed)
		}
		r, second, _ := myOrders(t, base, ana, url.Values{"limit": {"2"}, "cursor": {*first.NextCursor}})
		if r.StatusCode != http.StatusOK || len(second.Items) != 1 || second.Items[0].OrderID != placed[0] || second.NextCursor != nil {
			t.Fatalf("page 2: %d %+v", r.StatusCode, second)
		}
	})

	t.Run("another buyer sees none of them", func(t *testing.T) {
		r, p, _ := myOrders(t, base, bo, url.Values{})
		if r.StatusCode != http.StatusOK || len(p.Items) != 0 || p.NextCursor != nil {
			t.Fatalf("bo: %d %+v", r.StatusCode, p)
		}
	})

	t.Run("a tampered cursor and a bad limit are 400", func(t *testing.T) {
		if r, _, code := myOrders(t, base, ana, url.Values{"cursor": {"bm90IGpzb24"}}); r.StatusCode != http.StatusBadRequest || code != "invalid_cursor" {
			t.Fatalf("cursor: %d %q", r.StatusCode, code)
		}
		if r, _, code := myOrders(t, base, ana, url.Values{"limit": {"51"}}); r.StatusCode != http.StatusBadRequest || code != "validation_failed" {
			t.Fatalf("limit: %d %q", r.StatusCode, code)
		}
	})

	t.Run("without a token it is 401", func(t *testing.T) {
		if r, b := do(t, http.MethodGet, base+"/v1/orders", nil, nil); r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous: %d %s", r.StatusCode, b)
		}
	})
}
