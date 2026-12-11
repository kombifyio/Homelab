//go:build !guardqualification

package guardrelease

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
)

// A default build verifies only the release workflow. A certificate of a
// qualification-workflow run, signed by the same public-good Sigstore and
// otherwise well formed, is refused: no production Guard trusts a harness run.
func TestDefaultBuildRefusesAQualificationRunSigner(t *testing.T) {
	pinned, err := pinnedIdentity()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := newCertificateIdentity(pinned)
	if err != nil {
		t.Fatal(err)
	}
	cert := func(workflow, ref string) certificate.Summary {
		signer := "https://github.com/kombifyio/Homelab/.github/workflows/" + workflow + "@" + ref
		return certificate.Summary{
			SubjectAlternativeName: signer,
			Extensions: certificate.Extensions{
				Issuer: GitHubOIDCIssuer, BuildSignerURI: signer, BuildTrigger: "workflow_dispatch", RunnerEnvironment: "github-hosted",
				SourceRepositoryURI: releaseRepositoryURI, SourceRepositoryOwnerURI: "https://github.com/kombifyio",
				SourceRepositoryRef: ref, SourceRepositoryDigest: "0123456789abcdef0123456789abcdef01234567",
			},
		}
	}
	if err := identity.Verify(cert("guard-release.yml", "refs/heads/main")); err != nil {
		t.Fatalf("the release workflow was refused: %v", err)
	}
	if err := identity.Verify(cert("guard-qualification.yml", "refs/heads/main")); err == nil {
		t.Fatal("a guard-qualification run was admitted by a default build")
	}
}

func TestNativeBuildBindsParentSlotAndFourSubjects(t *testing.T) {
	b := &BuildProvenance{Schema: "guard.native-build/v1", SourceSHA: strings.Repeat("a", 40), SourceTree: strings.Repeat("b", 40),
		ExecutorSHA: strings.Repeat("c", 40), ExecutorWorkflow: "kombifyio/Homelab/.github/workflows/guard-release.yml@refs/heads/main",
		ParentRunID: 10, ParentAttempt: 1, PlanDigest: "sha256:" + strings.Repeat("d", 64), PlanArtifactID: 123, PlanArchiveDigest: "sha256:" + strings.Repeat("e", 64),
		PlanArtifactName: "delivery-plan-10-1", CompilerRef: strings.Repeat("f", 40), ChildRunID: 20, ChildAttempt: 1,
		BindingName: fmt.Sprintf("delivery-dispatch-10-1-%x", sha256.Sum256([]byte(`["homelab-service","runtime-service","publish",0]`))), BindingDigest: "sha256:" + strings.Repeat("1", 64), Subjects: map[string]BuildSubject{}}
	for _, name := range []string{"homelab-linux-amd64", "homelab-linux-arm64", "stackkit-runtime-linux-amd64.tar.gz", "stackkit-runtime-linux-arm64.tar.gz"} {
		b.Subjects[name] = BuildSubject{SHA256: strings.Repeat("2", 64), Size: 123}
	}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*BuildProvenance){func(b *BuildProvenance) { b.ParentRunID++ }, func(b *BuildProvenance) { b.ParentAttempt++ },
		func(b *BuildProvenance) { b.BindingName = "delivery-dispatch-10-1-" + strings.Repeat("3", 64) }, func(b *BuildProvenance) { b.ExecutorWorkflow = "other" },
		func(b *BuildProvenance) { b.ChildAttempt = 2 }} {
		altered := *b
		mutate(&altered)
		if err := altered.Validate(); err == nil {
			t.Fatal("changed native build authority was accepted")
		}
	}
	delete(b.Subjects, "homelab-linux-amd64")
	b.Subjects["foreign-file"] = BuildSubject{SHA256: strings.Repeat("2", 64), Size: 123}
	if err := b.Validate(); err == nil {
		t.Fatal("substituted build subject was accepted")
	}
}

func TestManifestRejectsAmbiguousSignedObjects(t *testing.T) {
	for _, raw := range []string{`{"buildProvenance":{"sourceSha":"a","sourceSha":"b"}}`, `{"artifacts":[],"artifacts":[]}`, strings.Repeat("[", 66) + "0" + strings.Repeat("]", 66)} {
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Fatal("ambiguous or unbounded signed object was accepted")
		}
	}
	if err := uniqueManifestKeys([]byte(`{"subjects":{"file":{"size":1}},"list":[{"x":true}]}`)); err != nil {
		t.Fatal(err)
	}
}

func TestSupportedWindowRejectsRaisedFloorAndKeepsRevocation(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	history := make([]PublishedRelease, 12)
	for i := range history {
		history[i] = PublishedRelease{Tag: fmt.Sprintf("guard-v1.0.%d", i), PublishedAt: now.Add(-time.Duration(120-i) * 24 * time.Hour)}
	}
	boundary, err := SupportedWindowBoundary(history, "guard-v", now)
	if err != nil || boundary != "1.0.2" {
		t.Fatalf("count boundary = %s, %v", boundary, err)
	}
	// All twelve releases are younger than ninety days; versions 0 and 1
	// must remain supported even though they are outside the newest ten.
	for i := range history {
		history[i].PublishedAt = now.Add(-time.Duration(89-i) * 24 * time.Hour)
	}
	boundary, err = SupportedWindowBoundary(history, "guard-v", now)
	if err != nil || boundary != "1.0.0" {
		t.Fatalf("age boundary = %s, %v", boundary, err)
	}
	m := &Manifest{MinimumAdmittedVersion: "1.0.2"}
	if err := m.ValidateSupportedWindow(history, now, nil); err == nil {
		t.Fatal("floor excluded an in-window release")
	}
	m.MinimumAdmittedVersion = "1.0.0"
	if err := m.ValidateSupportedWindow(history, now, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateSupportedWindow(nil, now, nil); err == nil {
		t.Fatal("missing publication history admitted")
	}
	if err := m.ValidateSupportedWindow([]PublishedRelease{{Tag: "guard-v1.0.0", PublishedAt: now}}, now, nil); err == nil {
		t.Fatal("latest-only floor admitted for a one-release channel")
	}
	m.RevokedVersions = []string{"1.0.0"}
	if denial := m.Admit("1.0.0", strings.Repeat("a", 64)); denial == nil || denial.Code != CodeRevoked {
		t.Fatal("in-window revoked version admitted")
	}
	m.RevokedVersions = nil
	m.RevokedDigests = []string{strings.Repeat("a", 64)}
	if denial := m.Admit("1.0.0", strings.Repeat("a", 64)); denial == nil || denial.Code != CodeRevoked {
		t.Fatal("in-window revoked digest admitted")
	}
	f := Floor{IssuedAt: now, MinimumAdmittedVersion: "1.0.0"}
	if _, denial := f.Accept(&Manifest{IssuedAt: now.Add(-time.Second)}); denial == nil || denial.Code != CodeManifestSuperseded {
		t.Fatal("anti-rollback changed")
	}
}

func TestSupportedWindowKeepsEstablishedSecurityFloor(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	history := []PublishedRelease{
		{Tag: "guard-v0.41.3", PublishedAt: now.Add(-60 * 24 * time.Hour)},
		{Tag: "guard-v0.56.8", PublishedAt: now.Add(-24 * time.Hour)},
	}
	retained := &Manifest{MinimumAdmittedVersion: "0.42.19"}
	current := &Manifest{MinimumAdmittedVersion: "0.42.19"}
	if err := current.ValidateSupportedWindow(history, now, retained); err != nil {
		t.Fatalf("unchanged signed security floor blocked publication: %v", err)
	}
	if err := current.ValidateSupportedWindow(history, now, nil); err == nil {
		t.Fatal("an unproved historical security floor was admitted")
	}
	current.MinimumAdmittedVersion = "0.42.18"
	if err := current.ValidateSupportedWindow(history, now, retained); err == nil {
		t.Fatal("the established security revocation floor was lowered")
	}

}

func TestSupportedWindowRejectsRaisedEstablishedFloor(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	history := []PublishedRelease{
		{Tag: "guard-v0.41.3", PublishedAt: now.Add(-60 * 24 * time.Hour)},
		{Tag: "guard-v0.56.8", PublishedAt: now.Add(-24 * time.Hour)},
	}
	retained := &Manifest{MinimumAdmittedVersion: "0.42.19"}
	current := &Manifest{MinimumAdmittedVersion: "0.43.0"}
	if err := current.ValidateSupportedWindow(history, now, retained); err == nil {
		t.Fatal("new security floor excluded an in-window release")
	}
}
