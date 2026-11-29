package token

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// SigningKey is a private key with its kid.
type SigningKey struct {
	Kid string
	Key *rsa.PrivateKey
}

// KeySet holds every key in a directory. The newest file signs; all of them
// verify and are published in JWKS.
//
// Rotation is "add a file": new tokens get the new key at the next Reload,
// while tokens signed with the old one stay valid as long as its file
// remains. Remove an old file only after the longest token TTL has passed.
type KeySet struct {
	dir string

	mu     sync.RWMutex
	signer SigningKey
	keys   map[string]*rsa.PrivateKey
}

// LoadKeySet reads every *.pem in dir. File names sort by creation time
// (keygen names them <unix-seconds>-<kid>.pem), so the last one signs.
func LoadKeySet(dir string) (*KeySet, error) {
	ks := &KeySet{dir: dir}
	if err := ks.Reload(); err != nil {
		return nil, err
	}
	return ks, nil
}

// Reload re-reads the directory. On error the previous keys stay in use.
func (ks *KeySet) Reload() error {
	entries, err := os.ReadDir(ks.dir)
	if err != nil {
		return fmt.Errorf("keys: %w", err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".pem") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("keys: no .pem files in %s", ks.dir)
	}
	slices.Sort(names)

	keys := make(map[string]*rsa.PrivateKey, len(names))
	var signer SigningKey
	for _, name := range names {
		key, err := readPrivateKey(filepath.Join(ks.dir, name))
		if err != nil {
			return fmt.Errorf("keys: %s: %w", name, err)
		}
		kid := Thumbprint(&key.PublicKey)
		keys[kid] = key
		signer = SigningKey{Kid: kid, Key: key}
	}

	ks.mu.Lock()
	ks.keys, ks.signer = keys, signer
	ks.mu.Unlock()
	return nil
}

// Signer returns the key new tokens are signed with.
func (ks *KeySet) Signer() SigningKey {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	return ks.signer
}

// Lookup implements KeyLookup over every key in the set.
func (ks *KeySet) Lookup(kid string) (*rsa.PublicKey, bool) {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	k, ok := ks.keys[kid]
	if !ok {
		return nil, false
	}
	return &k.PublicKey, true
}

// JWKS returns the public half of every key.
func (ks *KeySet) JWKS() JWKS {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	doc := JWKS{Keys: make([]JWK, 0, len(ks.keys))}
	for _, k := range ks.keys {
		doc.Keys = append(doc.Keys, PublicJWK(&k.PublicKey))
	}
	slices.SortFunc(doc.Keys, func(a, b JWK) int { return strings.Compare(a.Kid, b.Kid) })
	return doc
}

func readPrivateKey(path string) (*rsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("want a PKCS#8 \"PRIVATE KEY\" PEM block")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA key")
	}
	if key.N.BitLen() < MinRSABits {
		return nil, fmt.Errorf("RSA key is %d bits, need %d", key.N.BitLen(), MinRSABits)
	}
	return key, nil
}

// GenerateKeyFile writes a new 3072-bit RSA key to dir as
// <unix-seconds>-<kid>.pem with mode 0600 and returns its kid.
func GenerateKeyFile(dir string, now time.Time) (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	kid := Thumbprint(&key.PublicKey)
	path := filepath.Join(dir, fmt.Sprintf("%d-%s.pem", now.Unix(), kid[:12]))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if err := pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der}); err != nil {
		_ = f.Close()
		return "", err
	}
	return kid, f.Close()
}
