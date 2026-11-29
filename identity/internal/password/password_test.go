package password

import (
	"errors"
	"strings"
	"testing"
)

// Cheap parameters keep the suite fast; Default is exercised once.
var fast = Params{MemoryKiB: 1024, Time: 1, Threads: 1}

func TestHashAndVerify(t *testing.T) {
	h, err := Hash("correct horse battery", Default)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected encoding %q", h)
	}
	if err := Verify("correct horse battery", h); err != nil {
		t.Fatalf("right password: %v", err)
	}
	if err := Verify("correct horse batterY", h); !errors.Is(err, ErrMismatch) {
		t.Fatalf("wrong password: %v", err)
	}
}

func TestSaltIsRandom(t *testing.T) {
	a, _ := Hash("same password here", fast)
	b, _ := Hash("same password here", fast)
	if a == b {
		t.Fatal("two hashes of the same password are equal: salt is not random")
	}
}

func TestOldParamsStillVerify(t *testing.T) {
	old, _ := Hash("rotated cost params", fast)
	if err := Verify("rotated cost params", old); err != nil {
		t.Fatalf("hash made with other params: %v", err)
	}
}

func TestMalformed(t *testing.T) {
	good, _ := Hash("x-password-123", fast)
	parts := strings.Split(good, "$")
	for name, h := range map[string]string{
		"empty":          "",
		"bcrypt":         "$2a$10$abcdefghijklmnopqrstuv",
		"wrong version":  strings.Replace(good, "v=19", "v=16", 1),
		"huge memory":    "$argon2id$v=19$m=99999999,t=2,p=1$" + parts[4] + "$" + parts[5],
		"zero time":      "$argon2id$v=19$m=1024,t=0,p=1$" + parts[4] + "$" + parts[5],
		"bad salt":       "$argon2id$v=19$m=1024,t=1,p=1$!!!$" + parts[5],
		"truncated hash": "$argon2id$v=19$m=1024,t=1,p=1$" + parts[4] + "$abc",
	} {
		t.Run(name, func(t *testing.T) {
			if err := Verify("x-password-123", h); !errors.Is(err, ErrMalformed) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestVerifyDummyAlwaysFails(t *testing.T) {
	if err := VerifyDummy("ticketmesh-timing-equaliser"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("dummy verify returned %v", err)
	}
}
