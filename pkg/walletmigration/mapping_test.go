package walletmigration

import (
	"testing"

	"github.com/kombifyio/homelab/pkg/auth"
)

func testEncryptor(t *testing.T) *auth.SecretEncryptor {
	t.Helper()
	encryptor, err := auth.NewSecretEncryptor([]byte("walletmigration-test-key-32-byte"))
	if err != nil {
		t.Fatal(err)
	}
	return encryptor
}

func sealed(t *testing.T, plaintext string) string {
	t.Helper()
	value, err := testEncryptor(t).Encrypt(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
