// Package token issues and verifies the access tokens used across
// ticketmesh: JWTs signed with RS256 only.
//
// It is deliberately narrow. A general JWT library has to support many
// algorithms, and that flexibility is where the classic bugs live (alg=none,
// HS256 with the RSA public key as the secret). Here the algorithm is fixed,
// so the header can only confirm it, never choose it.
package token

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AlgRS256 is the only signing algorithm this package produces or accepts.
const AlgRS256 = "RS256"

// Verification errors. Callers map all of them to 401; the distinction is
// for logs and tests.
var (
	ErrMalformed      = errors.New("token: malformed")
	ErrUnsupportedAlg = errors.New("token: unsupported algorithm")
	ErrUnknownKey     = errors.New("token: unknown key id")
	ErrBadSignature   = errors.New("token: bad signature")
	ErrExpired        = errors.New("token: expired")
	ErrNotYetValid    = errors.New("token: not yet valid")
	ErrIssuer         = errors.New("token: wrong issuer")
	ErrAudience       = errors.New("token: wrong audience")
)

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid"`
}

// Claims carried by a ticketmesh access token.
type Claims struct {
	Issuer    string   `json:"iss"`
	Subject   string   `json:"sub"`
	Audience  Audience `json:"aud"`
	ExpiresAt int64    `json:"exp"`
	NotBefore int64    `json:"nbf"`
	IssuedAt  int64    `json:"iat"`
	ID        string   `json:"jti"`
	Roles     []string `json:"roles"`
	// BusinessID is set for business members (ADR 0010).
	BusinessID string `json:"business_id,omitempty"`
	// Set by Google ID tokens (Pub/Sub push, Cloud Scheduler), and by ours since
	// F6 slice b so the sidecar can name the actor in the audit log (C24).
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified,omitempty"`
}

// HasRole reports whether the claims grant role.
func (c Claims) HasRole(role string) bool { return slices.Contains(c.Roles, role) }

// Audience accepts both forms RFC 7519 allows: a string or an array.
type Audience []string

func (a *Audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = Audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

func (a Audience) MarshalJSON() ([]byte, error) {
	if len(a) == 1 {
		return json.Marshal(a[0])
	}
	return json.Marshal([]string(a))
}

// Sign returns a compact JWS for claims, signed with key and tagged with kid.
func Sign(key *rsa.PrivateKey, kid string, c Claims) (string, error) {
	if key.N.BitLen() < MinRSABits {
		return "", fmt.Errorf("token: signing key is %d bits, need %d", key.N.BitLen(), MinRSABits)
	}
	h, err := json.Marshal(header{Alg: AlgRS256, Typ: "JWT", Kid: kid})
	if err != nil {
		return "", err
	}
	p, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signingInput := b64.EncodeToString(h) + "." + b64.EncodeToString(p)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("token: sign: %w", err)
	}
	return signingInput + "." + b64.EncodeToString(sig), nil
}

// KeyLookup returns the public key for a kid.
type KeyLookup func(kid string) (*rsa.PublicKey, bool)

// Verifier checks tokens against a key set, an issuer and an audience.
type Verifier struct {
	Keys     KeyLookup
	Issuer   string
	Audience string
	// Leeway tolerates small clock differences between issuer and verifier.
	Leeway time.Duration
	Now    func() time.Time
}

// Verify returns the claims of a valid token. The order matters: the
// algorithm is checked first, the signature second, and only then are the
// claims parsed and trusted.
func (v Verifier) Verify(raw string) (Claims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Claims{}, ErrMalformed
	}

	hb, err := b64.DecodeString(parts[0])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return Claims{}, ErrMalformed
	}
	if h.Alg != AlgRS256 {
		return Claims{}, fmt.Errorf("%w: %q", ErrUnsupportedAlg, h.Alg)
	}
	if h.Typ != "" && h.Typ != "JWT" {
		return Claims{}, ErrMalformed
	}
	pub, ok := v.Keys(h.Kid)
	if !ok {
		return Claims{}, ErrUnknownKey
	}

	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return Claims{}, ErrBadSignature
	}

	pb, err := b64.DecodeString(parts[1])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	var c Claims
	if err := json.Unmarshal(pb, &c); err != nil || c.Subject == "" || c.ExpiresAt == 0 {
		return Claims{}, ErrMalformed
	}

	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	t := now()
	if t.After(time.Unix(c.ExpiresAt, 0).Add(v.Leeway)) {
		return Claims{}, ErrExpired
	}
	if c.NotBefore != 0 && t.Add(v.Leeway).Before(time.Unix(c.NotBefore, 0)) {
		return Claims{}, ErrNotYetValid
	}
	if c.Issuer != v.Issuer {
		return Claims{}, ErrIssuer
	}
	if !slices.Contains(c.Audience, v.Audience) {
		return Claims{}, ErrAudience
	}
	return c, nil
}

// NewID returns a random token ID (jti).
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
