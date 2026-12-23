//go:build linux

package nodeproof

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the authorization boundary in isolated root-owned custody; this
// does not claim that Product Apply took place.
func TestAppliedProfileEvidenceRevalidation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned isolated evidence")
	}
	dir, err := os.MkdirTemp("/var/lib", "ril-profile-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	authority := filepath.Join(dir, "authority")
	workspace := filepath.Join(dir, "workspace")
	for _, p := range []string{authority, workspace} {
		if err = os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	record := profileAuthority{Schema: "kombify.ril-applied-profile.v2", Profile: "standard", Workspace: workspace, PlanHash: "sha256:" + strings.Repeat("a", 64), ResultHash: "sha256:" + strings.Repeat("b", 64)}
	for i := 0; i < 7; i++ {
		p := filepath.Join(workspace, string(rune('a'+i)))
		data := []byte{byte(i)}
		if err = os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		record.Evidence = append(record.Evidence, profileEvidence{Path: p, Digest: "sha256:" + hex.EncodeToString(sum[:])})
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(authority, ProfileAuthorityFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = admitHostedProfile(authority); err != nil {
		t.Fatalf("unchanged applied authority: %v", err)
	}
	if err = os.WriteFile(record.Evidence[0].Path, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = admitHostedProfile(authority); err == nil {
		t.Fatal("changed evidence admitted")
	}
	if err = os.Remove(filepath.Join(authority, ProfileAuthorityFile)); err != nil {
		t.Fatal(err)
	}
	if err = admitHostedProfile(authority); err == nil {
		t.Fatal("missing authority admitted")
	}
}

// A home in a person's own folder is admitted by the executor's record alone:
// only for the applied Standard plan, and only while its evidence is unchanged.
func TestPersonalHomeProfile(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root-owned isolated custody")
	}
	dir, err := os.MkdirTemp("/var/lib", "ril-personal-home-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	authority, home := filepath.Join(dir, "authority"), filepath.Join(dir, "my-homelab")
	if err := os.Mkdir(authority, 0o700); err != nil {
		t.Fatal(err)
	}
	hash := "sha256:" + strings.Repeat("a", 64)
	write := func(relative, content string) {
		t.Helper()
		name := filepath.Join(home, relative)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		for step := name; step != dir; step = filepath.Dir(step) {
			if err := os.Lchown(step, 1000, 1000); err != nil {
				t.Fatal(err)
			}
		}
	}
	apply := func(planHash, at string) (name, content string) {
		content = `{"kind":"VerifiedApplyResult","binding":{"planHash":"` + planHash + `"},"appliedAt":"` + at + `"}`
		sum := sha256.Sum256([]byte(content))
		return hex.EncodeToString(sum[:]), content
	}
	digest, result := apply(hash, "2026-12-22T10:00:00Z")
	plan := `{"planHash":"` + hash + `"}`
	for relative, content := range map[string]string{
		"deploy/.stackkit/resolved-plan.json": plan, "deploy/.stackkit/generation-manifest.json": "{}", "deploy/.stackkit/generation-receipt.json": "{}",
		".stackkit/evidence/apply/results/" + digest + ".json": result, ".stackkit/evidence/apply/receipts/" + digest + ".json": "{}",
		".stackkit/custody/owner.json": "{}", ".stackkit/custody/owner-key.json": "{}",
	} {
		write(relative, content)
	}
	publish := func() error {
		return publishPersonalHome(t.Context(), home, authority, func(context.Context) (func(), error) { return func() {}, nil })
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if err := admitHostedProfile(authority); err != nil {
		t.Fatalf("applied personal home: %v", err)
	}
	// The person changed the plan: the earlier record ends, and no other apply
	// proves the new one.
	write("deploy/.stackkit/resolved-plan.json", `{"planHash":"sha256:`+strings.Repeat("c", 64)+`"}`)
	if err := admitHostedProfile(authority); err == nil {
		t.Fatal("changed plan admitted")
	}
	if err := publish(); !errors.Is(err, errNoAppliedPlan) {
		t.Fatalf("plan without its own apply: %v", err)
	}
	// A Full Local home never opens the way to kombify's services and ends an
	// earlier record.
	write("deploy/.stackkit/resolved-plan.json", `{"planHash":"`+hash+`","dataProfile":"full-local"}`)
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if err := admitHostedProfile(authority); !errors.Is(err, ErrHostedProfileNotApplied) {
		t.Fatalf("Full Local home: %v", err)
	}
	// A saved copy behind a link in the place of the home is not the home.
	write("deploy/.stackkit/resolved-plan.json", plan)
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(home, home+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home+"-saved", home); err != nil {
		t.Fatal(err)
	}
	if err := admitHostedProfile(authority); err == nil {
		t.Fatal("linked home admitted")
	}
	if err := os.Remove(home); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(home+"-saved", home); err != nil {
		t.Fatal(err)
	}
	// The old plan put back after a later apply of another one proves nothing.
	later, laterResult := apply("sha256:"+strings.Repeat("d", 64), "2026-12-22T11:00:00Z")
	write(".stackkit/evidence/apply/results/"+later+".json", laterResult)
	if err := publish(); !errors.Is(err, errNoAppliedPlan) {
		t.Fatalf("plan that is not the last applied one: %v", err)
	}
	if err := os.Remove(filepath.Join(home, ".stackkit/evidence/apply/results", later+".json")); err != nil {
		t.Fatal(err)
	}
	// A linked evidence file is never followed.
	manifest := filepath.Join(home, "deploy/.stackkit/generation-manifest.json")
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", manifest); err != nil {
		t.Fatal(err)
	}
	if err := publish(); err == nil {
		t.Fatal("linked evidence published")
	}
}
