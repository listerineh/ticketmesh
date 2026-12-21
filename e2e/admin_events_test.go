package e2e

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

// TestAdminReadsEveryEvent is C21 end to end (F6 slice b): gateway → catalog for
// /v1/admin/events, gateway → auth for C20's ids=. A member's draft shows in the
// admin list with its business, found by business and by its name with the
// accents and case changed; the business is named through C20; nobody but an
// admin reads either.
func TestAdminReadsEveryEvent(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	memberToken, business := newBusinessMember(t, base, admin)
	tag := suffix()
	body := event("e2e-admin-" + tag)
	body["name"] = "Árbol de canción " + tag
	r, b := do(t, http.MethodPost, base+"/v1/events", body, bearer(memberToken))
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", r.StatusCode, b)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(b, &created)

	type row struct{ ID, Status, BusinessID string }
	list := func(t *testing.T, query string) []row {
		t.Helper()
		r, b := do(t, http.MethodGet, base+"/v1/admin/events?"+query, nil, bearer(admin))
		if r.StatusCode != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, r.StatusCode, b)
		}
		var page struct{ Items []row }
		_ = json.Unmarshal(b, &page)
		return page.Items
	}

	t.Run("the draft is listed with its business, by business and by name", func(t *testing.T) {
		byBusiness := list(t, "business="+business)
		if len(byBusiness) != 1 || byBusiness[0] != (row{created.ID, "draft", business}) {
			t.Fatalf("by business: %+v", byBusiness)
		}
		byName := list(t, "status=draft&q="+url.QueryEscape("ARBOL DE CANCION "+tag))
		if len(byName) != 1 || byName[0].ID != created.ID {
			t.Fatalf("by name: %+v", byName)
		}
		if r, b := do(t, http.MethodGet, base+"/v1/admin/events?limit=1", nil, bearer(admin)); r.StatusCode != http.StatusOK {
			t.Fatalf("first page: %d %s", r.StatusCode, b)
		}
	})
	t.Run("one event by id, and its business named by C20's ids", func(t *testing.T) {
		r, b := do(t, http.MethodGet, base+"/v1/admin/events/"+created.ID, nil, bearer(admin))
		if r.StatusCode != http.StatusOK {
			t.Fatalf("by id: %d %s", r.StatusCode, b)
		}
		r, b = do(t, http.MethodGet, base+"/v1/admin/businesses?ids="+business, nil, bearer(admin))
		var named struct{ Items []struct{ ID string } }
		_ = json.Unmarshal(b, &named)
		if r.StatusCode != http.StatusOK || len(named.Items) != 1 || named.Items[0].ID != business {
			t.Fatalf("ids: %d %s", r.StatusCode, b)
		}
	})
	t.Run("buyers, members and anonymous callers are refused", func(t *testing.T) {
		for name, h := range map[string]map[string]string{
			"anonymous": nil, "buyer": bearer(newBuyer(t, base)), "member": bearer(memberToken),
		} {
			want := http.StatusForbidden
			if h == nil {
				want = http.StatusUnauthorized
			}
			for _, path := range []string{"/v1/admin/events", "/v1/admin/events/" + created.ID} {
				if r, b := do(t, http.MethodGet, base+path, nil, h); r.StatusCode != want {
					t.Errorf("%s %s: %d %s", name, path, r.StatusCode, b)
				}
			}
		}
	})
}
