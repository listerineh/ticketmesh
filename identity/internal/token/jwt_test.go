package token

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	keyOnce           sync.Once
	testKey, otherKey *rsa.PrivateKey
)

func keys(t *testing.T) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	keyOnce.Do(func() {
		testKey, _ = rsa.GenerateKey(rand.Reader, 2048)
		otherKey, _ = rsa.GenerateKey(rand.Reader, 2048)
	})
	return testKey, otherKey
}

var now = time.Unix(1_800_000_000, 0)

func validClaims() Claims {
	return Claims{
		Issuer: "http://auth:8081", Subject: "user-1", Audience: Audience{"ticketmesh"},
		IssuedAt: now.Unix(), NotBefore: now.Unix(), ExpiresAt: now.Add(15 * time.Minute).Unix(),
		ID: "jti-1", Roles: []string{"organizer"},
	}
}

func verifier(pub *rsa.PublicKey, kid string) Verifier {
	return Verifier{
		Keys: func(k string) (*rsa.PublicKey, bool) {
			if k == kid {
				return pub, true
			}
			return nil, false
		},
		Issuer: "http://auth:8081", Audience: "ticketmesh", Leeway: 30 * time.Second,
		Now: func() time.Time { return now },
	}
}

// forge builds a token from raw header and claims JSON with any signature.
func forge(headerJSON, claimsJSON string, sig []byte) string {
	return b64.EncodeToString([]byte(headerJSON)) + "." + b64.EncodeToString([]byte(claimsJSON)) + "." + b64.EncodeToString(sig)
}

func TestRoundTrip(t *testing.T) {
	key, _ := keys(t)
	kid := Thumbprint(&key.PublicKey)
	raw, err := Sign(key, kid, validClaims())
	if err != nil {
		t.Fatal(err)
	}
	got, err := verifier(&key.PublicKey, kid).Verify(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "user-1" || !got.HasRole("organizer") || got.HasRole("admin") {
		t.Fatalf("claims = %+v", got)
	}
}

func TestVerifyRejects(t *testing.T) {
	key, other := keys(t)
	kid := Thumbprint(&key.PublicKey)
	v := verifier(&key.PublicKey, kid)
	sign := func(c Claims) string {
		raw, err := Sign(key, kid, c)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	with := func(f func(*Claims)) string { c := validClaims(); f(&c); return sign(c) }

	good := sign(validClaims())
	parts := strings.Split(good, ".")
	claimsJSON, _ := json.Marshal(validClaims())

	// alg confusion: HS256 "signed" with the RSA public key as the HMAC secret.
	pubDER, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	hsHeader := `{"alg":"HS256","typ":"JWT","kid":"` + kid + `"}`
	mac := hmac.New(sha256.New, pubDER)
	mac.Write([]byte(b64.EncodeToString([]byte(hsHeader)) + "." + b64.EncodeToString(claimsJSON)))
	hsToken := forge(hsHeader, string(claimsJSON), mac.Sum(nil))

	// A valid signature from a key we do not trust, but claiming our kid.
	otherSigned, _ := Sign(other, kid, validClaims())

	// Payload swapped after signing (privilege escalation attempt).
	escalated := validClaims()
	escalated.Roles = []string{"admin"}
	escalatedJSON, _ := json.Marshal(escalated)
	tampered := parts[0] + "." + b64.EncodeToString(escalatedJSON) + "." + parts[2]

	tests := []struct {
		name string
		raw  string
		want error
	}{
		{"empty", "", ErrMalformed},
		{"two segments", parts[0] + "." + parts[1], ErrMalformed},
		{"garbage header", "!!!." + parts[1] + "." + parts[2], ErrMalformed},
		{"alg none", forge(`{"alg":"none","typ":"JWT","kid":"`+kid+`"}`, string(claimsJSON), []byte("x")), ErrUnsupportedAlg},
		{"alg none, empty signature", parts[0][:0] + b64.EncodeToString([]byte(`{"alg":"none"}`)) + "." + parts[1] + ".", ErrMalformed},
		{"alg HS256 confusion", hsToken, ErrUnsupportedAlg},
		{"alg lowercase rs256", forge(`{"alg":"rs256","kid":"`+kid+`"}`, string(claimsJSON), []byte("x")), ErrUnsupportedAlg},
		{"unknown kid", forge(`{"alg":"RS256","kid":"nope"}`, string(claimsJSON), []byte("x")), ErrUnknownKey},
		{"signed by another key", otherSigned, ErrBadSignature},
		{"payload tampered", tampered, ErrBadSignature},
		{"expired beyond leeway", with(func(c *Claims) { c.ExpiresAt = now.Add(-31 * time.Second).Unix() }), ErrExpired},
		{"not yet valid", with(func(c *Claims) { c.NotBefore = now.Add(time.Minute).Unix() }), ErrNotYetValid},
		{"wrong issuer", with(func(c *Claims) { c.Issuer = "http://evil" }), ErrIssuer},
		{"wrong audience", with(func(c *Claims) { c.Audience = Audience{"other-service"} }), ErrAudience},
		{"missing subject", with(func(c *Claims) { c.Subject = "" }), ErrMalformed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Verify(tc.raw)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestLeewayAcceptsSmallClockSkew(t *testing.T) {
	key, _ := keys(t)
	kid := Thumbprint(&key.PublicKey)
	c := validClaims()
	c.ExpiresAt = now.Add(-20 * time.Second).Unix() // expired 20s ago, leeway is 30s
	raw, _ := Sign(key, kid, c)
	if _, err := verifier(&key.PublicKey, kid).Verify(raw); err != nil {
		t.Fatalf("within leeway: %v", err)
	}
}

func TestAudienceAcceptsArray(t *testing.T) {
	key, _ := keys(t)
	kid := Thumbprint(&key.PublicKey)
	c := validClaims()
	c.Audience = Audience{"other", "ticketmesh"}
	raw, _ := Sign(key, kid, c)
	if _, err := verifier(&key.PublicKey, kid).Verify(raw); err != nil {
		t.Fatal(err)
	}
}

func TestWeakKeysRejected(t *testing.T) {
	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Skip("platform refuses to generate 1024-bit keys:", err)
	}
	if _, err := Sign(weak, "k", validClaims()); err == nil {
		t.Error("signed with a 1024-bit key")
	}
	jwks, _ := json.Marshal(JWKS{Keys: []JWK{PublicJWK(&weak.PublicKey)}})
	if _, err := ParseJWKS(jwks); err == nil {
		t.Error("JWKS accepted a 1024-bit key")
	}
}

func TestJWKSRoundTripAndThumbprint(t *testing.T) {
	key, _ := keys(t)
	doc, _ := json.Marshal(JWKS{Keys: []JWK{PublicJWK(&key.PublicKey), {Kty: "EC", Kid: "ignored"}}})
	got, err := ParseJWKS(doc)
	if err != nil {
		t.Fatal(err)
	}
	kid := Thumbprint(&key.PublicKey)
	if len(got) != 1 || got[kid] == nil || got[kid].N.Cmp(key.N) != 0 {
		t.Fatalf("parsed %v", got)
	}
	if len(kid) != 43 { // base64url of a SHA-256 digest, no padding
		t.Errorf("thumbprint %q has length %d", kid, len(kid))
	}
}

// TestRotation: the newest file signs, older keys still verify, and both are
// published, so tokens issued before a rotation keep working.
func TestRotation(t *testing.T) {
	dir := t.TempDir()
	oldKid, err := GenerateKeyFile(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := LoadKeySet(dir)
	if err != nil {
		t.Fatal(err)
	}
	before := ks.Signer()
	oldToken, _ := Sign(before.Key, before.Kid, validClaims())

	newKid, err := GenerateKeyFile(dir, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := ks.Reload(); err != nil {
		t.Fatal(err)
	}
	if ks.Signer().Kid != newKid || before.Kid != oldKid {
		t.Fatalf("signer = %s, want the newest key %s", ks.Signer().Kid, newKid)
	}
	if n := len(ks.JWKS().Keys); n != 2 {
		t.Fatalf("JWKS has %d keys, want both", n)
	}
	v := Verifier{Keys: ks.Lookup, Issuer: "http://auth:8081", Audience: "ticketmesh", Now: func() time.Time { return now }}
	if _, err := v.Verify(oldToken); err != nil {
		t.Fatalf("token from before the rotation: %v", err)
	}

	info, _ := os.Stat(filepath.Join(dir, mustGlob(t, dir)))
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v, want 0600", info.Mode().Perm())
	}
}

func mustGlob(t *testing.T, dir string) string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "*.pem"))
	if len(m) == 0 {
		t.Fatal("no key files")
	}
	return filepath.Base(m[0])
}
