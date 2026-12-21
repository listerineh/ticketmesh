package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// The admin is seeded by compose (AUTH_DEV_SEED_ADMIN). Test credentials for
// the local stack only.
func adminCreds() map[string]string {
	email := os.Getenv("E2E_ADMIN_EMAIL")
	if email == "" {
		email = "admin@ticketmesh.test"
	}
	pw := os.Getenv("E2E_ADMIN_PASSWORD")
	if pw == "" {
		pw = "local-admin-password"
	}
	return map[string]string{"email": email, "password": pw}
}

// TestAdminCreatesABusiness is C8 end to end: gateway → auth. The member logs
// in with role business and the business_id claim; nobody else may create one.
func TestAdminCreatesABusiness(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	member := map[string]string{"email": "owner-" + suffix() + "@ticketmesh.test", "password": "a-long-member-password"}
	body := map[string]any{"name": "E2E productions " + suffix(), "member": member}

	resp, b := do(t, http.MethodPost, base+"/v1/admin/businesses", body, bearer(admin))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, b)
	}
	var created struct {
		ID     string
		Member struct{ ID string }
	}
	_ = json.Unmarshal(b, &created)

	c := claimsOf(t, login(t, base, member))
	roles, _ := c["roles"].([]any)
	if len(roles) != 1 || roles[0] != "business" || c["business_id"] != created.ID || c["sub"] != created.Member.ID {
		t.Fatalf("member claims %v, business %s", c, created.ID)
	}

	t.Run("a taken email is a conflict", func(t *testing.T) {
		if r, b := do(t, http.MethodPost, base+"/v1/admin/businesses", body, bearer(admin)); r.StatusCode != http.StatusConflict {
			t.Fatalf("got %d %s", r.StatusCode, b)
		}
	})
	t.Run("the list shows it first, with its member (C20)", func(t *testing.T) {
		r, b := do(t, http.MethodGet, base+"/v1/admin/businesses?limit=5", nil, bearer(admin))
		if r.StatusCode != http.StatusOK {
			t.Fatalf("list: %d %s", r.StatusCode, b)
		}
		var page struct {
			Items []struct {
				ID     string
				Member struct{ ID, Email string }
			}
			NextCursor *string
		}
		_ = json.Unmarshal(b, &page)
		if len(page.Items) == 0 || page.Items[0].ID != created.ID || page.Items[0].Member.Email != member["email"] {
			t.Fatalf("newest first: %s", b)
		}
		if page.NextCursor != nil {
			r, b := do(t, http.MethodGet, base+"/v1/admin/businesses?limit=5&cursor="+*page.NextCursor, nil, bearer(admin))
			if r.StatusCode != http.StatusOK || strings.Contains(string(b), created.ID) {
				t.Fatalf("next page: %d %s", r.StatusCode, b)
			}
		}
		for name, h := range map[string]map[string]string{
			"anonymous": nil, "buyer": bearer(newBuyer(t, base)), "member": bearer(login(t, base, member)),
		} {
			want := http.StatusForbidden
			if h == nil {
				want = http.StatusUnauthorized
			}
			if r, b := do(t, http.MethodGet, base+"/v1/admin/businesses", nil, h); r.StatusCode != want {
				t.Errorf("%s: %d %s", name, r.StatusCode, b)
			}
		}
	})
	t.Run("buyers, members and anonymous callers are refused", func(t *testing.T) {
		other := map[string]any{"name": "Nope", "member": map[string]string{"email": "nope-" + suffix() + "@ticketmesh.test", "password": "a-long-member-password"}}
		for name, tc := range map[string]struct {
			headers map[string]string
			status  int
		}{
			"anonymous": {nil, http.StatusUnauthorized},
			"buyer":     {bearer(newBuyer(t, base)), http.StatusForbidden},
			"member":    {bearer(login(t, base, member)), http.StatusForbidden},
		} {
			if r, b := do(t, http.MethodPost, base+"/v1/admin/businesses", other, tc.headers); r.StatusCode != tc.status {
				t.Errorf("%s: %d %s", name, r.StatusCode, b)
			}
		}
	})
}

// newBusinessMember has the admin create a business with a fresh member, and logs the member in.
func newBusinessMember(t *testing.T, base, admin string) (token, business string) {
	t.Helper()
	member := map[string]string{"email": "member-" + suffix() + "@ticketmesh.test", "password": "a-long-member-password"}
	r, b := do(t, http.MethodPost, base+"/v1/admin/businesses", map[string]any{"name": "E2E " + suffix(), "member": member}, bearer(admin))
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("create business: %d %s", r.StatusCode, b)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(b, &created)
	return login(t, base, member), created.ID
}

// TestBusinessesOwnTheirEvents is phase 11's acceptance: an admin creates two
// businesses; a member of the first creates and publishes an event; a member of
// the second cannot publish it; a buyer cannot create one. The seeded organizer
// is a business member too, with its own business.
func TestBusinessesOwnTheirEvents(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	ownerToken, ownerBusiness := newBusinessMember(t, base, admin)
	rivalToken, _ := newBusinessMember(t, base, admin)

	r, b := do(t, http.MethodPost, base+"/v1/events", event("e2e-biz-"+suffix()), bearer(ownerToken))
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("member creates: %d %s", r.StatusCode, b)
	}
	var ev map[string]any
	_ = json.Unmarshal(b, &ev)
	id, _ := ev["id"].(string)
	if _, shown := ev["businessId"]; shown {
		t.Errorf("the owning business leaked into the answer: %s", b)
	}

	if r, b := do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, bearer(rivalToken)); r.StatusCode != http.StatusForbidden {
		t.Fatalf("another business publishes: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, asOrganizer(t)); r.StatusCode != http.StatusForbidden {
		t.Fatalf("the seeded organizer (another business) publishes: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodPost, base+"/v1/events/"+id+"/publish", nil, bearer(ownerToken)); r.StatusCode != http.StatusOK {
		t.Fatalf("the owner publishes: %d %s", r.StatusCode, b)
	}
	if r, b := do(t, http.MethodPost, base+"/v1/events", event("e2e-biz-"+suffix()), bearer(newBuyer(t, base))); r.StatusCode != http.StatusForbidden {
		t.Fatalf("a buyer creates: %d %s", r.StatusCode, b)
	}

	org := claimsOf(t, strings.TrimPrefix(asOrganizer(t)["Authorization"], "Bearer "))
	if roles, _ := org["roles"].([]any); len(roles) != 1 || roles[0] != "business" || org["business_id"] == "" || org["business_id"] == ownerBusiness {
		t.Errorf("seeded organizer claims %v", org)
	}
}

type businessPage struct {
	Items      []catalogEvent `json:"items"`
	NextCursor *string        `json:"nextCursor"`
}

func businessEvents(t *testing.T, base, token, query string) (int, businessPage, string) {
	t.Helper()
	r, b := do(t, http.MethodGet, base+"/v1/business/events"+query, nil, bearer(token))
	var page businessPage
	_ = json.Unmarshal(b, &page)
	return r.StatusCode, page, string(b)
}

// TestBusinessListsItsEvents is C11 end to end (F3 slice b): gateway → sidecar → catalog. A
// member lists its business's events in every status, newest first, a page at a time; another
// business sees none of them; a buyer is refused; the public never reads the draft.
func TestBusinessListsItsEvents(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	owner, _ := newBusinessMember(t, base, admin)
	rival, _ := newBusinessMember(t, base, admin)

	var ids []string
	for range 3 {
		r, b := do(t, http.MethodPost, base+"/v1/events", event("e2e-mine-"+suffix()), bearer(owner))
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("create: %d %s", r.StatusCode, b)
		}
		var ev catalogEvent
		_ = json.Unmarshal(b, &ev)
		ids = append(ids, ev.ID)
		time.Sleep(5 * time.Millisecond) // distinct creation times
	}
	if r, b := do(t, http.MethodPost, base+"/v1/events/"+ids[1]+"/publish", nil, bearer(owner)); r.StatusCode != http.StatusOK {
		t.Fatalf("publish: %d %s", r.StatusCode, b)
	}

	status, one, raw := businessEvents(t, base, owner, "?limit=2")
	if status != http.StatusOK || len(one.Items) != 2 || one.NextCursor == nil {
		t.Fatalf("page one: %d %s", status, raw)
	}
	if one.Items[0].ID != ids[2] || one.Items[0].Status != "draft" || one.Items[1].ID != ids[1] || one.Items[1].Status != "published" {
		t.Fatalf("page one is not newest first with drafts: %s", raw)
	}
	if strings.Contains(raw, "businessId") {
		t.Errorf("the owning business leaked: %s", raw)
	}
	status, two, raw := businessEvents(t, base, owner, "?limit=2&cursor="+*one.NextCursor)
	if status != http.StatusOK || len(two.Items) != 1 || two.Items[0].ID != ids[0] || two.NextCursor != nil {
		t.Fatalf("page two: %d %s", status, raw)
	}

	if status, page, raw := businessEvents(t, base, rival, ""); status != http.StatusOK || len(page.Items) != 0 {
		t.Fatalf("another business sees: %d %s", status, raw)
	}
	if status, _, raw := businessEvents(t, base, newBuyer(t, base), ""); status != http.StatusForbidden {
		t.Fatalf("a buyer lists: %d %s", status, raw)
	}
	if r, b := do(t, http.MethodGet, base+"/v1/business/events", nil, nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous lists: %d %s", r.StatusCode, b)
	}
	if status, _, raw := businessEvents(t, base, owner, "?cursor=not-ours"); status != http.StatusBadRequest {
		t.Fatalf("a bad cursor: %d %s", status, raw)
	}
	if r, b := do(t, http.MethodGet, base+"/v1/events/"+ids[0], nil, nil); r.StatusCode != http.StatusNotFound {
		t.Fatalf("the public reads a draft: %d %s", r.StatusCode, b)
	}
}
