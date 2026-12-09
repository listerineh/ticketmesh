package token

import (
	"testing"
	"time"
)

func TestRefreshTokens(t *testing.T) {
	dir := t.TempDir()
	if _, err := GenerateKeyFile(dir, time.Unix(1_800_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	ks, err := LoadKeySet(dir)
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if _, err := GenerateKeyFile(other, time.Unix(1_800_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	ks2, err := LoadKeySet(other)
	if err != nil {
		t.Fatal(err)
	}

	a, b := NewRefresh(), NewRefresh()
	if a == b || !WellFormedRefresh(a) {
		t.Fatalf("new tokens: %q %q", a, b)
	}
	next := NextRefresh(ks.Signer(), a)
	if !WellFormedRefresh(next) || next == a {
		t.Fatalf("successor %q", next)
	}
	if NextRefresh(ks.Signer(), a) != next {
		t.Fatal("the successor must be the same every time")
	}
	if NextRefresh(ks.Signer(), b) == next {
		t.Fatal("two tokens share a successor")
	}
	if NextRefresh(ks2.Signer(), a) == next {
		t.Fatal("another key must give another successor")
	}
	for _, bad := range []string{"", "short", a + "x", a[:42] + "!"} {
		if WellFormedRefresh(bad) {
			t.Errorf("%q passed as a refresh token", bad)
		}
	}
	if len(HashRefresh(a)) != 32 {
		t.Fatal("hash length")
	}
}
