package stackkitrelease

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyCapabilityBoundToBinaryDigest(t *testing.T) {
	old := strings.NewReader("old release without capability declaration")
	before, err := digestArchiveReader(old, int64(old.Len()))
	if err != nil || before.verifyExpectedPlan {
		t.Fatalf("old binary admitted: %v", err)
	}
	binary := "prefix" + verifyPlanManifest + "suffix"
	input := strings.NewReader(binary)
	actual, err := digestArchiveReader(input, int64(input.Len()))
	if err != nil || !actual.verifyExpectedPlan || actual.sha256 == before.sha256 {
		t.Fatalf("new binary not bound to digest: %v", err)
	}
	scanner := &capabilityScanner{}
	marker := []byte(verifyPlanManifest)
	_, _ = scanner.Write(marker[:11])
	_, _ = scanner.Write(marker[11:])
	if scanner.matches != 1 {
		t.Fatal("declaration split across reads was missed")
	}
	duplicate := strings.NewReader(binary + binary)
	duplicateDigest, err := digestArchiveReader(duplicate, int64(duplicate.Len()))
	if err != nil || duplicateDigest.verifyExpectedPlan {
		t.Fatal("ambiguous duplicate declaration admitted")
	}
	path := filepath.Join(t.TempDir(), "binary")
	if err := os.WriteFile(path, []byte(binary), 0600); err != nil {
		t.Fatal(err)
	}
	admitted, err := verifyCapabilitiesBinary(path, actual.sha256)
	if err != nil || !admitted.verifyExpectedPlan {
		t.Fatalf("matching binary refused: %v", err)
	}
	if _, err := verifyCapabilitiesBinary(path, before.sha256); err == nil {
		t.Fatal("binary admitted against a different signed digest")
	}
	missing, err := verifyCapabilitiesBinary(path+"-missing", actual.sha256)
	if err != nil || missing.verifyExpectedPlan || missing.restartOwnerStop || len(missing.rilPrimitiveHashes) != 0 {
		t.Fatal("missing legacy binary granted capability")
	}
}

func TestManagedRestartRequiresBothOwnerStopMarkersAndPinnedPrimitive(t *testing.T) {
	const restartHash = "sha256:2867f83c897822c1eacb127cfe850ab5f8d610bf38078aa0dab2ad4105634693"
	const restartMarker = "stackkit.ril-primitive-contract/v2:restart-service:" + restartHash + ":end-stackkit.ril-primitive-contract"
	parts := []string{verifyPlanManifest, rilPrimitiveManifest, restartMarker, serviceOwnerStopManifest, adoptedOwnerStopManifest}
	build := func(omit, duplicate int) string {
		var out strings.Builder
		for i, marker := range parts {
			if i != omit {
				out.WriteString(marker)
				if i == duplicate {
					out.WriteString(marker)
				}
			}
		}
		return out.String()
	}
	cases := []struct {
		name                       string
		omit, duplicate            int
		wantPlan, wantRIL          bool
		wantOwnerStop, wantManaged bool
	}{
		{"all declarations", -1, -1, true, true, true, true},
		{"missing plan", 0, -1, false, true, true, false},
		{"duplicate plan", -1, 0, false, true, true, false},
		{"missing primitive capability", 1, -1, true, false, true, false},
		{"duplicate primitive capability", -1, 1, true, false, true, false},
		{"missing restart primitive", 2, -1, true, false, true, false},
		{"duplicate restart primitive", -1, 2, true, false, true, false},
		{"missing managed owner stop", 3, -1, true, true, false, false},
		{"duplicate managed owner stop", -1, 3, true, true, false, false},
		{"missing adopted owner stop", 4, -1, true, true, false, false},
		{"duplicate adopted owner stop", -1, 4, true, true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := build(tc.omit, tc.duplicate)
			input := strings.NewReader(raw)
			digest, err := digestArchiveReader(input, int64(input.Len()))
			if err != nil {
				t.Fatal(err)
			}
			release := Release{verifyExpectedPlan: digest.verifyExpectedPlan, restartOwnerStop: digest.restartOwnerStop, rilPrimitiveHashes: digest.rilPrimitiveHashes}
			if digest.verifyExpectedPlan != tc.wantPlan || digest.restartOwnerStop != tc.wantOwnerStop ||
				release.RILPrimitiveSupported("restart-service") != tc.wantRIL || release.ManagedRestartSupported() != tc.wantManaged {
				t.Fatalf("plan=%t owner-stop=%t primitive=%t managed=%t", digest.verifyExpectedPlan, digest.restartOwnerStop,
					release.RILPrimitiveSupported("restart-service"), release.ManagedRestartSupported())
			}
			if tc.wantRIL && release.RILPrimitiveHash("restart-service") != restartHash {
				t.Fatal("owner-stop qualification changed the ordinary restart capability")
			}
		})
	}
	raw := build(-1, -1)
	scanner := &capabilityScanner{}
	for _, b := range []byte(raw) {
		if _, err := scanner.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	chunked := scanner.fileDigest(make([]byte, 32), int64(len(raw)))
	if !chunked.verifyExpectedPlan || !chunked.restartOwnerStop || chunked.rilPrimitiveHashes["restart-service"] != restartHash {
		t.Fatal("split declarations did not retain all capabilities")
	}
	full := strings.NewReader(raw)
	digest, err := digestArchiveReader(full, int64(full.Len()))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "binary")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	pinned, err := verifyCapabilitiesBinary(path, digest.sha256)
	if err != nil || !pinned.restartOwnerStop || !pinned.verifyExpectedPlan || pinned.rilPrimitiveHashes["restart-service"] != restartHash {
		t.Fatalf("matching signed binary lost capability: %v", err)
	}
	if _, err := verifyCapabilitiesBinary(path, strings.Repeat("0", 64)); err == nil {
		t.Fatal("mismatched signed binary granted owner-stop capability")
	}
	if missing, err := verifyCapabilitiesBinary(path+"-missing", digest.sha256); err != nil ||
		missing.restartOwnerStop || missing.verifyExpectedPlan || len(missing.rilPrimitiveHashes) != 0 {
		t.Fatal("missing binary granted capability")
	}
	for _, hash := range []string{"", "not-a-digest", "sha256:" + strings.Repeat("A", 64)} {
		release := Release{verifyExpectedPlan: true, restartOwnerStop: true, rilPrimitiveHashes: map[string]string{"restart-service": hash}}
		if release.ManagedRestartSupported() {
			t.Fatalf("invalid restart hash %q granted automatic recovery", hash)
		}
	}
}

func TestRILPrimitiveCapabilityRequiresUniqueDigestBoundMarkers(t *testing.T) {
	const verifyHash = "sha256:8d38857c71ceec1b2558aa842dd04f31ec116e3dd0e7dd48eec3e592bccefabe"
	const restartHash = "sha256:2867f83c897822c1eacb127cfe850ab5f8d610bf38078aa0dab2ad4105634693"
	marker := func(id, hash string) string {
		return "stackkit.ril-primitive-contract/v2:" + id + ":" + hash + ":end-stackkit.ril-primitive-contract"
	}
	scanner := &capabilityScanner{}
	raw := []byte(rilPrimitiveManifest + marker("verify-stackkit-state", verifyHash) + "\x00" + marker("restart-service", restartHash) + marker("apply-stackkit-change", verifyHash))
	for _, b := range raw {
		_, _ = scanner.Write([]byte{b})
	}
	release := Release{rilPrimitiveHashes: scanner.qualifiedRILHashes()}
	if release.RILPrimitiveHash("verify-stackkit-state") != verifyHash || release.RILPrimitiveHash("restart-service") != restartHash || !release.RILPrimitiveSupported("restart-service") {
		t.Fatal("split signed per-primitive capability was not retained")
	}
	if release.RILPrimitiveSupported("update-service") || release.RILPrimitiveSupported("apply-stackkit-change") {
		t.Fatal("a primitive without its own executor-bound marker became supported")
	}
	_, _ = scanner.Write([]byte(marker("restart-service", restartHash)))
	if scanner.qualifiedRILHashes() != nil {
		t.Fatal("duplicate primitive authority was admitted")
	}
	old := strings.NewReader(verifyPlanManifest + "stackkit.ril-primitive-contract/v1:" + verifyHash + ":end-stackkit.ril-primitive-contract")
	digest, err := digestArchiveReader(old, int64(old.Len()))
	if err != nil || digest.rilPrimitiveHashes != nil {
		t.Fatal("old binary gained RIL primitive capability")
	}
}
