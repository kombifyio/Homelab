package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestSecretEncryptor_EncryptDecrypt(t *testing.T) {
	// Generate a 32-byte key (AES-256)
	key := []byte("test-key-must-be-32-bytes-long!!")

	enc, err := NewSecretEncryptor(key)
	if err != nil {
		t.Fatalf("NewSecretEncryptor failed: %v", err)
	}

	tests := []struct {
		name      string
		plaintext string
	}{
		{"empty", ""},
		{"simple", "hello world"},
		{"password", "super-secret-password-123!@#"},
		{"unicode", "日本語テスト🎉"},
		{"long", strings.Repeat("a", 10000)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.plaintext == "" {
				// Empty string handled specially
				result, err := EncryptIfNeeded(enc, "")
				if err != nil || result != "" {
					t.Errorf("Empty string should return empty")
				}
				return
			}

			encrypted, err := enc.Encrypt(tt.plaintext)
			if err != nil {
				t.Fatalf("Encrypt failed: %v", err)
			}

			// Verify prefix
			if !strings.HasPrefix(encrypted, EncryptedPrefix) {
				t.Errorf("Encrypted value should have prefix %q", EncryptedPrefix)
			}

			// Verify IsEncrypted
			if !IsEncrypted(encrypted) {
				t.Error("IsEncrypted should return true for encrypted value")
			}

			// Decrypt
			decrypted, err := enc.Decrypt(encrypted)
			if err != nil {
				t.Fatalf("Decrypt failed: %v", err)
			}

			if decrypted != tt.plaintext {
				t.Errorf("Decrypted value = %q, want %q", decrypted, tt.plaintext)
			}
		})
	}
}

func TestSecretEncryptor_InvalidCiphertext(t *testing.T) {
	key := []byte("test-key-must-be-32-bytes-long!!")
	enc, _ := NewSecretEncryptor(key)

	tests := []struct {
		name       string
		ciphertext string
	}{
		{"no_prefix", "not-encrypted-value"},
		{"wrong_prefix", "enc:v2:invalid"},
		{"invalid_base64", EncryptedPrefix + "not-valid-base64!!!"},
		{"truncated", EncryptedPrefix + "dG9v"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := enc.Decrypt(tt.ciphertext)
			if err == nil {
				t.Error("Expected error for invalid ciphertext")
			}
		})
	}
}

func TestEncryptionKeyEnv_WrongLengthFailsClosed(t *testing.T) {
	t.Setenv(EncryptionKeyEnvVar, "")
	if err := ValidateEncryptionKeyEnv(); err != nil {
		t.Fatalf("empty env should validate cleanly, got %v", err)
	}

	// Wrong length must fail closed with ErrKeyTooShort rather than ErrNoEncryptionKey.
	t.Setenv(EncryptionKeyEnvVar, "short-wrong-length-key")
	if err := ValidateEncryptionKeyEnv(); !errors.Is(err, ErrKeyTooShort) {
		t.Fatalf("ValidateEncryptionKeyEnv() = %v, want ErrKeyTooShort", err)
	}
	if _, err := ConfiguredEncryptor(); !errors.Is(err, ErrKeyTooShort) {
		t.Fatalf("ConfiguredEncryptor() = %v, want ErrKeyTooShort", err)
	}
	if _, err := EncryptIfNeeded(nil, "secret"); !errors.Is(err, ErrKeyTooShort) {
		t.Fatalf("EncryptIfNeeded(nil, secret) with wrong-length env = %v, want ErrKeyTooShort", err)
	}
	if _, err := DecryptIfNeeded(nil, EncryptedPrefix+"dG9v"); !errors.Is(err, ErrKeyTooShort) {
		t.Fatalf("DecryptIfNeeded(nil, enc) with wrong-length env = %v, want ErrKeyTooShort", err)
	}

	// Overlong key (>32 bytes) must also fail closed with ErrKeyTooShort.
	t.Setenv(EncryptionKeyEnvVar, strings.Repeat("k", 64))
	if err := ValidateEncryptionKeyEnv(); !errors.Is(err, ErrKeyTooShort) {
		t.Fatalf("ValidateEncryptionKeyEnv(64 bytes) = %v, want ErrKeyTooShort", err)
	}

	// Exact 32-byte key validates cleanly.
	t.Setenv(EncryptionKeyEnvVar, strings.Repeat("k", 32))
	if err := ValidateEncryptionKeyEnv(); err != nil {
		t.Fatalf("ValidateEncryptionKeyEnv(32 bytes) = %v, want nil", err)
	}
}
