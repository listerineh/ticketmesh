// Package password hashes and verifies passwords with argon2id.
//
// Hashes use the PHC string format, which stores the parameters next to the
// hash: $argon2id$v=19$m=19456,t=2,p=1$<salt>$<hash>. Raising the cost later
// does not break old hashes, because each one carries its own parameters.
package password

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Params are argon2id cost parameters.
type Params struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
}

// Default is the OWASP Password Storage Cheat Sheet minimum for argon2id:
// 19 MiB of memory, 2 iterations, 1 degree of parallelism.
var Default = Params{MemoryKiB: 19 * 1024, Time: 2, Threads: 1}

const (
	saltLen = 16
	keyLen  = 32
	// MinLength and MaxLength bound what users may choose. The upper bound
	// stops someone from making us hash megabytes per request.
	MinLength = 12
	MaxLength = 128
)

var (
	ErrMismatch  = errors.New("password: mismatch")
	ErrMalformed = errors.New("password: malformed hash")
)

var enc = base64.RawStdEncoding

// Hash returns the PHC-encoded argon2id hash of pw.
func Hash(pw string, p Params) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, p.Time, p.MemoryKiB, p.Threads, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.MemoryKiB, p.Time, p.Threads, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// Verify checks pw against a PHC-encoded hash in constant time.
func Verify(pw, encoded string) error {
	parts := strings.Split(encoded, "$")
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, hash
	if len(parts) != 6 || parts[1] != "argon2id" {
		return ErrMalformed
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return ErrMalformed
	}
	var p Params
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.MemoryKiB, &p.Time, &p.Threads); err != nil {
		return ErrMalformed
	}
	// Refuse absurd parameters from a corrupted row instead of burning CPU.
	if p.MemoryKiB == 0 || p.MemoryKiB > 1<<20 || p.Time == 0 || p.Time > 10 || p.Threads == 0 {
		return ErrMalformed
	}
	salt, err := enc.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return ErrMalformed
	}
	want, err := enc.DecodeString(parts[5])
	if err != nil || len(want) < 16 {
		return ErrMalformed
	}
	got := argon2.IDKey([]byte(pw), salt, p.Time, p.MemoryKiB, p.Threads, uint32(len(want)))
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return ErrMismatch
	}
	return nil
}

// dummy is verified when a login names an unknown user, so "no such user"
// and "wrong password" take the same time and cannot be told apart.
var dummy, _ = Hash("ticketmesh-timing-equaliser", Default)

// VerifyDummy spends the same time as a real Verify and always fails.
func VerifyDummy(pw string) error {
	_ = Verify(pw, dummy)
	return ErrMismatch
}
