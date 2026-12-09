package e2e

import (
	"encoding/json"
	"net/http"
	"os"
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
