package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type problem struct {
	Kind, ID, Subject, Consumer, Error string
	OrderID                            *string
	Retries                            int
}

// TestADeadLetterIsRetriedFromTheConsole is C26 and C24 end to end (phase 16, TicketStudio's F6
// slice d, task d4): a message two consumers cannot read is a problem of each; an admin sends it
// again once, with a reason that the audit log keeps; and it comes back one retry later.
func TestADeadLetterIsRetriedFromTheConsole(t *testing.T) {
	base := gatewayURL(t)
	adminToken := login(t, base, adminCreds())
	admin := bearer(adminToken)
	owner, _ := newBusinessMember(t, base, adminToken)
	problems := base + "/v1/admin/reports/problems"

	// No service sends a broken message, so this one goes straight to the bus.
	message, order := newID(), newID()
	publish(t, "orders.refund.requested", fmt.Sprintf(`{"id":"%s","data":{"orderId":"%s"}}`, message, order))

	letters := func(retries int) map[string]problem {
		t.Helper()
		var found map[string]problem
		eventually(t, 30*time.Second, func() string {
			r, b := do(t, http.MethodGet, problems+"?limit=100", nil, admin)
			var page struct{ Items []problem }
			if r.StatusCode != http.StatusOK || json.Unmarshal(b, &page) != nil {
				return fmt.Sprintf("problems: %d %s", r.StatusCode, b)
			}
			found = map[string]problem{}
			for _, p := range page.Items {
				if p.OrderID != nil && *p.OrderID == order {
					if p.Retries != retries {
						return fmt.Sprintf("still %+v", p)
					}
					found[p.Consumer] = p
				}
			}
			if len(found) != 2 {
				return fmt.Sprintf("letters: %+v", found)
			}
			return ""
		})
		return found
	}
	first, ok := letters(0)["payments-refunds"]
	if !ok || first.Kind != "dead_letter" || first.Subject != "orders.refund.requested" || first.Error == "" {
		t.Fatalf("payments' letter: %+v", first)
	}

	retry := problems + "/" + first.ID + "/retry"
	reason := map[string]any{"reason": "The message was fixed, e2e"}
	mustKeep(t, "admin.problem-retry", reason)
	r, b := do(t, http.MethodPost, retry, reason, admin)
	var row struct {
		ID, Reason string
		Actor      struct{ Email string }
		Target     struct{ ID string }
	}
	if r.StatusCode != http.StatusOK || json.Unmarshal(b, &row) != nil || row.Target.ID != first.ID || row.Actor.Email == "" || row.Reason != reason["reason"] {
		t.Fatalf("retry: %d %s", r.StatusCode, b)
	}
	if second := letters(1)["payments-refunds"]; second.ID == first.ID {
		t.Errorf("the same letter came back: %+v", second)
	}

	for _, c := range []struct {
		name, method, url string
		body              any
		headers           map[string]string
		want              int
	}{
		{"a second retry", http.MethodPost, retry, reason, admin, http.StatusConflict},
		{"no reason", http.MethodPost, retry, map[string]any{"reason": " "}, admin, http.StatusBadRequest},
		{"an unknown letter", http.MethodPost, problems + "/" + newID() + "/retry", reason, admin, http.StatusNotFound},
		{"a member retries", http.MethodPost, retry, reason, bearer(owner), http.StatusForbidden},
		{"nobody retries", http.MethodPost, retry, reason, nil, http.StatusUnauthorized},
		{"a member lists", http.MethodGet, problems, nil, bearer(owner), http.StatusForbidden},
		{"a bad cursor", http.MethodGet, problems + "?cursor=nope", nil, admin, http.StatusBadRequest},
		{"a member reads the retries", http.MethodGet, base + "/v1/admin/audit/retries", nil, bearer(owner), http.StatusForbidden},
		{"a member reads the businesses", http.MethodGet, base + "/v1/admin/audit/businesses", nil, bearer(owner), http.StatusForbidden},
	} {
		if r, b := do(t, c.method, c.url, c.body, c.headers); r.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, r.StatusCode, b, c.want)
		}
	}

	r, b = do(t, http.MethodGet, base+"/v1/admin/audit/retries?limit=5", nil, admin)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(b), row.ID) {
		t.Errorf("the retry is not in the audit log: %d %s", r.StatusCode, b)
	}
}

// TestTheAuditLogNamesWhoCreatedABusiness is C24 for auth, the row phase 13 was missing.
func TestTheAuditLogNamesWhoCreatedABusiness(t *testing.T) {
	base := gatewayURL(t)
	adminToken := login(t, base, adminCreds())
	_, business := newBusinessMember(t, base, adminToken)
	r, b := do(t, http.MethodGet, base+"/v1/admin/audit/businesses?limit=20", nil, bearer(adminToken))
	var page struct {
		Items []struct {
			Actor  struct{ Email string }
			Target struct{ ID string }
		}
	}
	if r.StatusCode != http.StatusOK || json.Unmarshal(b, &page) != nil {
		t.Fatalf("audit: %d %s", r.StatusCode, b)
	}
	for _, row := range page.Items {
		if row.Target.ID == business {
			if row.Actor.Email == "" {
				t.Errorf("nobody created it: %+v", row)
			}
			return
		}
	}
	t.Fatalf("business %s has no audit row: %s", business, b)
}

// newID is a UUID no other run has used.
func newID() string { return "e2e00000-0000-4000-8000-0000" + suffix() }

// publish sends a message from inside the NATS container, as the bus has no port on the host. It
// speaks NATS' text protocol: the PONG says the server has read everything before the PING.
func publish(t *testing.T, subject, body string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "compose", "exec", "-T", "nats", "sh", "-c", "(cat; sleep 1) | nc 127.0.0.1 4222")
	cmd.Dir = ".."
	cmd.Stdin = strings.NewReader(fmt.Sprintf("CONNECT {\"verbose\":false}\r\nPUB %s %d\r\n%s\r\nPING\r\n", subject, len(body), body))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PONG") || strings.Contains(string(out), "-ERR") {
		t.Fatalf("publish: %v %s", err, out)
	}
}
