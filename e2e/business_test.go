package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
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

// TestBusinessesOwnTheirEvents is phase 11's acceptance: an admin creates two
// businesses; a member of the first creates and publishes an event; a member of
// the second cannot publish it; a buyer cannot create one. The seeded organizer
// is a business member too, with its own business.
func TestBusinessesOwnTheirEvents(t *testing.T) {
	base := gatewayURL(t)
	admin := login(t, base, adminCreds())
	newMember := func(t *testing.T) (token, business string) {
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
	ownerToken, ownerBusiness := newMember(t)
	rivalToken, _ := newMember(t)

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
