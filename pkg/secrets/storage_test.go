package secrets_test

import (
	"testing"

	"github.com/kombifyio/homelab/pkg/secrets"
)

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
