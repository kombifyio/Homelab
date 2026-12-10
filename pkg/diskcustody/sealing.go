package diskcustody

import (
	"bytes"

	"github.com/kombifyio/homelab/pkg/auth"
)

// Custody content is sealed at rest (platform-scsolm): stack spec files,
// stack directory archives and the tenant-free control-plane archive hold
// spec YAML, OpenTofu state, PocketBase databases and generated files with
// passwords, tokens and private keys. Each content column stores the enc:v1
// envelope of pkg/auth (AES-256-GCM under HOMELAB_ENCRYPTION_KEY) over the
// file bytes. The sha256 column keeps the digest of the plaintext, so the
// row key and every digest comparison stay the same; byte_size is the stored
// (sealed) length, because migration 174 checks byte_size = octet_length(content).
//
// A row written before sealing holds plaintext: a read opens it as it is,
// and the boot reseal pass (reseal.go) seals it in place.

// sealedPrefix is the enc:v1 envelope marker as stored bytes.
var sealedPrefix = []byte(auth.EncryptedPrefix)

// sealedPrefixSQL is the same marker as a bytea literal ('enc:v1:').
const sealedPrefixSQL = `'\x656e633a76313a'::bytea`

// custodyEncryptor is the installation's content key; nil without one.
func custodyEncryptor() *auth.SecretEncryptor {
	return auth.GetEncryptor()
}

// sealContent seals file bytes. Without a key it fails closed: plaintext is
// never written.
func sealContent(enc *auth.SecretEncryptor, data []byte) ([]byte, error) {
	if enc == nil {
		return nil, auth.ErrNoEncryptionKey
	}
	sealed, err := enc.Encrypt(string(data))
	if err != nil {
		return nil, err
	}
	return []byte(sealed), nil
}

// sealContentDeterministic seals like sealContent with a nonce derived from
// the file bytes (auth.EncryptDeterministic). The tenant-free archive uses it:
// the application role may not read that table, and the digest routine
// returns only the digest of the stored bytes, so a stored row is verified by
// comparing that digest with the digest of this sealed copy.
func sealContentDeterministic(enc *auth.SecretEncryptor, data []byte) ([]byte, error) {
	if enc == nil {
		return nil, auth.ErrNoEncryptionKey
	}
	sealed, err := enc.EncryptDeterministic(string(data))
	if err != nil {
		return nil, err
	}
	return []byte(sealed), nil
}

// openContent returns the file bytes of stored content: sealed content is
// opened, a plaintext row from before sealing is returned as it is.
func openContent(enc *auth.SecretEncryptor, stored []byte) ([]byte, error) {
	if !isSealed(stored) {
		return stored, nil
	}
	if enc == nil {
		return nil, auth.ErrNoEncryptionKey
	}
	plain, err := enc.Decrypt(string(stored))
	if err != nil {
		return nil, err
	}
	return []byte(plain), nil
}

func isSealed(stored []byte) bool {
	return bytes.HasPrefix(stored, sealedPrefix)
}
