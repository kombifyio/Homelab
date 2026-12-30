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
