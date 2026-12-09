package token

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
)

// Refresh tokens (ADR 0010) are opaque: 32 bytes, base64url without padding.
// Only their SHA-256 is stored; a high-entropy token needs no slow hash.

// RefreshLen is the length of a refresh token as text.
const RefreshLen = 43

// NewRefresh returns a random refresh token, the first of a family.
func NewRefresh() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return base64.RawURLEncoding.EncodeToString(b)
}

// NextRefresh derives the successor of a refresh token. Spending one token
// twice within the grace window therefore answers the same successor, and
// nothing but the hash is ever stored. The key is the signing key's, put
// through a hash with its own label, so the two uses never share a key; only
// auth, which holds the private key, can compute it.
func NextRefresh(signer SigningKey, current string) string {
	key := sha256.Sum256(append([]byte("ticketmesh/refresh/v1\x00"), x509.MarshalPKCS1PrivateKey(signer.Key)...))
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(current))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// HashRefresh is what the store keeps of a refresh token.
func HashRefresh(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

// WellFormedRefresh reports whether t could be a refresh token, so garbage
// never reaches the database.
func WellFormedRefresh(t string) bool {
	if len(t) != RefreshLen {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(t)
	return err == nil
}
