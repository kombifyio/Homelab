package jobs

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

func secKeyFile(t *testing.T) string {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "id")
	if err := os.WriteFile(p, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSecDiagnosticsNeverReadsKeyPath(t *testing.T) {
	key := secKeyFile(t)
	notKey := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(notKey, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{key, notKey, "/nonexistent/x"} {
		methods, err := runtimeDiagnosticsSSHAuthMethods(&RuntimeActionTarget{Host: "h", KeyPath: p})
		if err != nil {
			t.Fatalf("%s: KeyPath dereferenced (error oracle): %v", p, err)
		}
		if len(methods) != 0 {
			t.Fatalf("%s: KeyPath read into %d auth methods", p, len(methods))
		}
	}
}

func TestSecPayloadKeyPathStripped(t *testing.T) {
	for _, k := range []string{"key_path", "ssh_key_path", "runtime_ssh_key_path"} {
		values := map[string]interface{}{"host": "h", k: "/etc/shadow"}
		target := managedRuntimeTargetFromRuntimeMap(values, "job-payload")
		if target == nil || target.SSHKeyPath != "" {
			t.Fatalf("%s: payload key path kept: %+v", k, target)
		}
		nested := managedRuntimeTargetFromRuntimeMap(map[string]interface{}{"runtime_target": map[string]interface{}{"host": "h", k: "/etc/shadow"}}, "job-result")
		if nested == nil || nested.SSHKeyPath != "" {
			t.Fatalf("%s: nested key path kept", k)
		}
		if a := runtimeActionTargetFromManagedRuntimeTarget(target); a == nil || a.KeyPath != "" {
			t.Fatalf("%s: key path reached runtime action target", k)
		}
		if m := ManagedRuntimeTargetFromMetadata(map[string]string{"host": "h", k: "/etc/shadow"}); m != nil && m.SSHKeyPath != "" {
			t.Fatalf("%s: metadata key path kept", k)
		}
	}
}

func TestSecKeyPathIsNoCredential(t *testing.T) {
	keyPathOnly := &RuntimeActionTarget{Host: "h", KeyPath: "/etc/shadow"}
	if runtimeActionTargetHasSSHCredential(keyPathOnly) {
		t.Fatal("key path alone counted as an SSH credential")
	}
	if runtimeDiagnosticsTargetMap(keyPathOnly)["has_key"] != false {
		t.Fatal("diagnostics report has_key for a key path alone")
	}
	provider := &RuntimeActionTarget{Host: "h", ProviderPrivateKey: "provider-key-material"}
	if !runtimeActionTargetHasSSHCredential(provider) {
		t.Fatal("provider private key not counted as an SSH credential")
	}
	if runtimeDiagnosticsTargetMap(provider)["has_key"] != true {
		t.Fatal("diagnostics omit the provider private key from has_key")
	}
}
