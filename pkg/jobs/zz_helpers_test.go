package jobs

// Helpers of retired unit tests that the remaining boundary tests of this package still use.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"

	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testAdvancedTrustBundle = `{"keys":[{"issuerId":"homelab.test","keyId":"ed25519://sha256/` +
	`56475aa75463474c0285df5dbf2bcab73da651358839e9b77481b2eab107708c","publicKey":"A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg"}],` +
	`"schemaVersion":"stackkit.advanced-trust-bundle/v1"}`

// staticAdvancedIssuer serves the test bundle and accepts every binding.
type staticAdvancedIssuer struct{}

func (staticAdvancedIssuer) TrustBundle() []byte { return []byte(testAdvancedTrustBundle) }

func (staticAdvancedIssuer) RecordTrustBinding(context.Context, advancedissuer.TrustBinding) error {
	return nil
}

func (staticAdvancedIssuer) TrustBindingFor(context.Context, string, string) (advancedissuer.TrustBinding, error) {
	return advancedissuer.TrustBinding{StackID: "cloud-stack", OwnerRef: "owner/local/00112233445566778899aabbccddeeff"}, nil
}

func (staticAdvancedIssuer) Issue(_ context.Context, request advancedissuer.Request) (advancedissuer.Capability, error) {
	return advancedissuer.Capability{ID: "capability-1", Operations: request.Operations, Raw: []byte(`{"allowedOperations":["` + strings.Join(request.Operations, `","`) + `"]}`)}, nil
}

// releaseWithAdvancedCatalog resolves an artifact pin whose release ships the
// stackkit.advanced-operations/v1 catalog beside the pin, as the image does.
func releaseWithAdvancedCatalog(t *testing.T, executable ...[]byte) stackkitrelease.Release {
	return releaseWithAdvancedCatalogVersion(t, "v0.47.0", executable...)
}

func releaseWithAdvancedCatalogVersion(t *testing.T, version string, executable ...[]byte) stackkitrelease.Release {
	t.Helper()
	root := t.TempDir()
	binary := filepath.Join(root, "stackkit")
	content := []byte("stand-in")
	if len(executable) > 0 {
		content = executable[0]
	}
	if err := os.WriteFile(binary, content, 0o700); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	pin, _ := json.Marshal(map[string]any{
		"schemaVersion": stackkitrelease.PinSchemaVersion, "kit": "basement-kit", "version": version,
		"platform":      map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH},
		"archiveSha256": strings.Repeat("a", 64), "indexSha256": strings.Repeat("b", 64),
		"binarySha256": hex.EncodeToString(digest[:]), "binaryPath": binary,
	})
	pinPath := filepath.Join(root, "stackkits-release-pin.json")
	if err := os.WriteFile(pinPath, pin, 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, err := os.ReadFile(filepath.Join("..", "..", "internal", "stackkitrelease", "testdata", "advanced-operations-v0.50.0.json")) // #nosec G304 G703 -- fixed repository fixture.
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(filepath.Join(root, stackkitrelease.AdvancedOperationsFileName), catalog, 0o600); writeErr != nil { // #nosec G703 -- test temp directory.
		t.Fatal(writeErr)
	}
	release, err := (stackkitrelease.Cache{Root: root}).ResolvePin(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	return release
}
