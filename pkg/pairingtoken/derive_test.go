package pairingtoken

import (
	"bytes"
	"testing"
)

func testSeed(fill byte) []byte {
	return bytes.Repeat([]byte{fill}, 32)
}

// Separator injection must not let one (tenant, scope) pair impersonate another.
func TestDeriveResistsSeparatorAmbiguity(t *testing.T) {
	left, _, err := Derive(testSeed(0x55), "ab", "cd")
	if err != nil {
		t.Fatalf("left derive: %v", err)
	}
	right, _, err := Derive(testSeed(0x55), "a", "bcd")
	if err != nil {
		t.Fatalf("right derive: %v", err)
	}
	if left == right {
		t.Fatal("concatenation ambiguity: (\"ab\",\"cd\") and (\"a\",\"bcd\") derived the same token")
	}
}

// A missing or placeholder secret must fail rather than mint a guessable
// capability that would enroll an attacker's host into the tenant.
func TestDeriveRefusesWeakOrUnboundInput(t *testing.T) {
	for name, tc := range map[string]struct {
		seed    []byte
		tenant  string
		scope   string
		wantErr error
	}{
		"nil seed":         {nil, "tenant-demo", "op_1", ErrWeakDeriveSeed},
		"short seed":       {bytes.Repeat([]byte{0x66}, 31), "tenant-demo", "op_1", ErrWeakDeriveSeed},
		"empty tenant":     {testSeed(0x77), "", "op_1", ErrInvalidToken},
		"control tenant":   {testSeed(0x77), "tenant\x00demo", "op_1", ErrInvalidToken},
		"empty scope":      {testSeed(0x77), "tenant-demo", "", ErrEmptyDeriveScope},
		"blank-only scope": {testSeed(0x77), "tenant-demo", "   ", ErrEmptyDeriveScope},
	} {
		t.Run(name, func(t *testing.T) {
			raw, hash, err := Derive(tc.seed, tc.tenant, tc.scope)
			if err != tc.wantErr {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if raw != "" || hash != "" {
				t.Fatalf("a refused derivation still returned material: raw=%q hash=%q", raw, hash)
			}
		})
	}
}
