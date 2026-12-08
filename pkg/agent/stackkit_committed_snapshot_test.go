package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func TestCommittedBaselineObservationBindsTheExactWorkspace(t *testing.T) {
	workspace := t.TempDir()
	raw := []byte(`{"metadata":{"stackId":"stack"},"workloads":{}}`)
	if err := os.WriteFile(filepath.Join(workspace, "stack-spec.yaml"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	command := &agentpb.StackKitCommand{SpecPath: "stack-spec.yaml"}
	result := &agentpb.StackKitResult{Success: true, WorkspaceRevision: "sha256:" + hex.EncodeToString(sum[:]), CommandResultJson: []byte(`{"data":{}}`)}
	if err := attachCommittedStackSpecSnapshot(workspace, command, result); err != nil {
		t.Fatal(err)
	}
	if _, err := stackkitcommand.CommittedBaselineSpec(result); err != nil {
		t.Fatal(err)
	}
	result.WorkspaceRevision = "sha256:foreign"
	if err := attachCommittedStackSpecSnapshot(workspace, command, result); err == nil {
		t.Fatal("foreign workspace revision admitted")
	}
	if err := os.Remove(filepath.Join(workspace, "stack-spec.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "outside"), filepath.Join(workspace, "stack-spec.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := attachCommittedStackSpecSnapshot(workspace, command, result); err == nil {
		t.Fatal("symlink admitted as baseline")
	}
}

func TestStackKitChildEnvironmentStripsAllServiceAuthVars(t *testing.T) {
	input := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/tmp/home",
		"SERVICE_AUTH_SECRET=hs256-secret",
		"SERVICE_AUTH_SECRET_NEXT=hs256-next",
		"SERVICE_AUTH_ED25519_PRIVATE_KEY=homelab-1=seed",
		"SERVICE_AUTH_ED25519_PRIVATE_KEY_STAGED=homelab-2=seed",
		"SERVICE_AUTH_ED25519_PUBLIC_KEYS=cloud:c-1=pub",
		"SERVICE_AUTH_REQUIRE_ED25519=true",
		"service_auth_ed25519_private_key=lowercase-seed",
		"HOMELAB_ENCRYPTION_KEY=enc",
		"KOMBIFY_TOKEN=tok",
		"STACKKIT_ADMIN_TOKEN=adm",
	}
	got := stackKitChildEnvironment(input)
	want := []string{"PATH=/usr/bin:/bin", "HOME=/tmp/home"}
	if !slices.Equal(got, want) {
		t.Fatalf("stackKitChildEnvironment = %v, want %v", got, want)
	}
}
