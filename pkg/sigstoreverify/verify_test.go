package sigstoreverify

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestRejectsForgedBundle(t *testing.T) {
	verifier, err := New(Options{Identity: Identity{Issuer: "https://token.actions.githubusercontent.com", SANRegexp: "^https://github.com/example/workflow$"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := verifier.Verify([]byte("feed"), []byte(`{}`)); err == nil {
		t.Fatal("forged bundle accepted")
	}
}

func TestPinnedGitHubPrivateRootAndSubjectVerifier(t *testing.T) {
	sum := sha256.Sum256(bytes.TrimSpace(githubTrustedRoot))
	if got := hex.EncodeToString(sum[:]); got != PinnedGitHubTrustedRootSHA256 {
		t.Fatalf("pinned GitHub root digest = %s, want %s", got, PinnedGitHubTrustedRootSHA256)
	}
	verifier, err := New(Options{
		GitHubPrivateInstance: true,
		PredicateType:         "https://slsa.dev/provenance/v1",
		SubjectName:           "feed.json",
		Identity: Identity{
			Issuer:    "https://token.actions.githubusercontent.com",
			SANRegexp: `^https://github\.com/example-org/example-repo/\.github/workflows/application-releases-feed\.yml@refs/heads/main$`,
		},
	})
	if err != nil {
		t.Fatalf("construct GitHub private verifier: %v", err)
	}
	if err := verifier.Verify([]byte(`{"schemaVersion":"stackkit.application-releases/v1"}`), []byte(`{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`)); err == nil {
		t.Fatal("forged GitHub private bundle accepted")
	}
}
