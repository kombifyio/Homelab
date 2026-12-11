package secrets_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/pkg/secrets"
)

func TestStorageRedactionCredentialNames(t *testing.T) {
	for _, key := range []string{"password", "registration_token", "client_secret", "private-key", "api_key", "apiKey", "provider_api_key", "access_key", "accessKey", "secret_access_key", "authorization", "proxy-authorization", "credentials"} {
		t.Run(key, func(t *testing.T) {
			input := map[string]any{key: "synthetic-material", "host": "node.example"}
			want := map[string]any{"host": "node.example"}
			if got := secrets.RedactConfigForStorage(input); !reflect.DeepEqual(got, want) {
				t.Error("configuration retains credential material")
			}
			if got, _ := secrets.StripPlaintextSecretValues(input); !reflect.DeepEqual(got, want) {
				t.Error("runtime summary retains credential material")
			}
		})
	}
}

func TestStorageRedactionTypedContainers(t *testing.T) {
	input := map[string]any{
		"metadata": map[string]string{"password": "synthetic-password", "host": "node.example"},
		"nodes":    []map[string]any{{"token": "synthetic-token", "id": "node-1"}},
		"peers":    []map[string]string{{"secret": "synthetic-secret", "name": "peer-1"}},
	}
	before, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"metadata":{"host":"node.example"},"nodes":[{"id":"node-1"}],"peers":[{"name":"peer-1"}]}`
	for name, sanitize := range map[string]func(map[string]any) map[string]any{
		"configuration": secrets.RedactConfigForStorage,
		"runtime summary": func(in map[string]any) map[string]any {
			out, dropped := secrets.StripPlaintextSecretValues(in)
			if len(dropped) != 3 {
				t.Error("runtime summary did not report all dropped credentials")
			}
			return out
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := json.Marshal(sanitize(input))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Error("serialized storage document retains credentials or loses non-secret fields")
			}
			after, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Error("redaction mutated the execution document")
			}
		})
	}
}

func TestRuntimeStoragePreservesSecretMetadataAndCiphertext(t *testing.T) {
	input := map[string]any{
		"registration_token":     "enc:v1:synthetic-envelope",
		"token_expires_at":       "2030-01-01T00:00:00Z",
		"token_present":          true,
		"api_key_ref":            "wallet://synthetic-reference",
		"access_key_id":          "synthetic-identifier",
		"authorization_endpoint": "https://identity.example/authorize",
		"api_key_url":            "https://provider.example/keys",
		"credential_generation":  "2",
		"secret_hash":            strings.Repeat("a", 64),
		"private_ipv4":           "10.0.0.5",
		"private_network_id":     "network-1",
		"nested":                 []any{map[string]any{"password": "synthetic-password", "secret_reference": "wallet://another-reference"}},
	}
	want := map[string]any{
		"registration_token":     "enc:v1:synthetic-envelope",
		"token_expires_at":       "2030-01-01T00:00:00Z",
		"token_present":          true,
		"api_key_ref":            "wallet://synthetic-reference",
		"access_key_id":          "synthetic-identifier",
		"authorization_endpoint": "https://identity.example/authorize",
		"api_key_url":            "https://provider.example/keys",
		"credential_generation":  "2",
		"secret_hash":            strings.Repeat("a", 64),
		"private_ipv4":           "10.0.0.5",
		"private_network_id":     "network-1",
		"nested":                 []any{map[string]any{"secret_reference": "wallet://another-reference"}},
	}
	got, dropped := secrets.StripPlaintextSecretValues(input)
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(dropped, []string{"nested[].password"}) {
		t.Error("runtime storage must remove plaintext while preserving secret metadata and ciphertext")
	}
}

func TestConfigurationStoragePreservesCredentialReferences(t *testing.T) {
	input := map[string]any{
		"api_key_ref":                  "wallet://synthetic-reference",
		"access_key_id":                "synthetic-identifier",
		"authorization_endpoint":       "https://identity.example/authorize",
		"credential_generation":        2,
		"credential_mode":              "wallet",
		"server_remote_credential_ref": "wallet://server-reference",
	}
	if got := secrets.RedactConfigForStorage(input); !reflect.DeepEqual(got, input) {
		t.Error("configuration must retain non-secret credential references and metadata for later rollouts")
	}
}

func TestRawStorageRejectsCredentialMarkers(t *testing.T) {
	for _, key := range []string{"provider_api_key", "access-key", "privateKey", "authorization", "credentials"} {
		t.Run(key, func(t *testing.T) {
			if !secrets.RawContainsSensitiveMarker(key + " = synthetic-material") {
				t.Error("unparsed configuration could retain credential material")
			}
		})
	}
	if secrets.RawContainsSensitiveMarker("host = node.example") {
		t.Error("non-secret configuration should remain available")
	}
}
