package sidecar

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Access is what a route requires.
type Access struct {
	Public bool   // no token needed
	Role   string // "" means any authenticated caller
	// Google: a Google-signed OIDC token from an allowed service account
	// (Pub/Sub push, Cloud Scheduler), not a ticketmesh token.
	Google bool
}

// Rule maps a method and path prefix to an access requirement.
type Rule struct {
	Method string // HTTP method, or "*" for any
	Prefix string
	Access Access
}

var knownMethods = map[string]bool{
	"*": true, http.MethodGet: true, http.MethodHead: true, http.MethodPost: true,
	http.MethodPut: true, http.MethodPatch: true, http.MethodDelete: true,
}

// Policy is an ordered rule list. Routes that match no rule are denied:
// a new endpoint is closed until someone writes its rule.
type Policy struct{ rules []Rule }

// ParsePolicy parses "METHOD /prefix=rule;..." where rule is one of
// public, authenticated, role:<name> or google. Example:
//
//	GET /v1/events=public;POST /v1/events=role:organizer
func ParsePolicy(s string) (Policy, error) {
	var p Policy
	for _, raw := range strings.Split(s, ";") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		route, access, ok := strings.Cut(raw, "=")
		method, prefix, ok2 := strings.Cut(strings.TrimSpace(route), " ")
		if !ok || !ok2 {
			return Policy{}, fmt.Errorf("policy %q: want \"METHOD /prefix=rule\"", raw)
		}
		method = strings.ToUpper(strings.TrimSpace(method))
		prefix = strings.TrimSpace(prefix)
		if !knownMethods[method] {
			return Policy{}, fmt.Errorf("policy %q: unknown method %s", raw, method)
		}
		if !strings.HasPrefix(prefix, "/") {
			return Policy{}, fmt.Errorf("policy %q: prefix must start with /", raw)
		}
		var a Access
		switch access = strings.TrimSpace(access); {
		case access == "public":
			a.Public = true
		case access == "authenticated":
		case access == "google":
			a.Google = true
		case strings.HasPrefix(access, "role:") && len(access) > len("role:"):
			a.Role = strings.TrimPrefix(access, "role:")
		default:
			return Policy{}, fmt.Errorf("policy %q: rule must be public, authenticated, role:<name> or google", raw)
		}
		p.rules = append(p.rules, Rule{Method: method, Prefix: strings.TrimSuffix(prefix, "/"), Access: a})
	}
	if len(p.rules) == 0 {
		return Policy{}, fmt.Errorf("policy: no rules")
	}
	// Most specific first: longer prefix, then an exact method before "*".
	sort.SliceStable(p.rules, func(i, j int) bool {
		a, b := p.rules[i], p.rules[j]
		if len(a.Prefix) != len(b.Prefix) {
			return len(a.Prefix) > len(b.Prefix)
		}
		return a.Method != "*" && b.Method == "*"
	})
	return p, nil
}

// Match returns the rule for a request, or false when none applies (deny).
func (p Policy) Match(method, path string) (Rule, bool) {
	for _, r := range p.rules {
		if r.Method != "*" && r.Method != method {
			continue
		}
		if r.Prefix == "" || path == r.Prefix || strings.HasPrefix(path, r.Prefix+"/") {
			return r, true
		}
	}
	return Rule{}, false
}
