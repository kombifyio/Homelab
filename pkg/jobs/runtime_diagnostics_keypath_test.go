package jobs

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

const diagKeyPathCanary = "/etc/kombify-3a34g13-diag-canary"

// runtimeActionTargetFromWire decodes a runtime target the way it crosses a
// service boundary, with a key path a caller might try to smuggle in.
func runtimeActionTargetFromWire(t *testing.T, extra string) *RuntimeActionTarget {
	t.Helper()
	var target RuntimeActionTarget
	raw := `{"host":"h","key_path":"` + diagKeyPathCanary + `","keyPath":"` + diagKeyPathCanary + `"` + extra + `}`
	if err := json.Unmarshal([]byte(raw), &target); err != nil {
		t.Fatal(err)
	}
	return &target
}

func assertNoKeyPathCanary(t *testing.T, label string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s: marshal: %v", label, err)
	}
	if strings.Contains(string(b), diagKeyPathCanary) {
		t.Fatalf("%s: key path carried: %s", label, b)
	}
}

func TestSecDiagnosticsNeverReadsKeyPath(t *testing.T) {
	target := runtimeActionTargetFromWire(t, "")
	assertNoKeyPathCanary(t, "decoded runtime target", target)
	methods, err := runtimeDiagnosticsSSHAuthMethods(target)
	if err != nil {
		t.Fatalf("key path dereferenced (error oracle): %v", err)
	}
	if len(methods) != 0 {
		t.Fatalf("key path read into %d auth methods", len(methods))
	}
}

func TestSecPayloadKeyPathStripped(t *testing.T) {
	for _, k := range []string{"key_path", "ssh_key_path", "runtime_ssh_key_path"} {
		values := map[string]interface{}{"host": "h", k: diagKeyPathCanary}
		target := managedRuntimeTargetFromRuntimeMap(values, "job-payload")
		if target == nil {
			t.Fatalf("%s: payload target lost", k)
		}
		assertNoKeyPathCanary(t, k+" payload", target)
		nested := managedRuntimeTargetFromRuntimeMap(map[string]interface{}{"runtime_target": map[string]interface{}{"host": "h", k: diagKeyPathCanary}}, "job-result")
		if nested == nil {
			t.Fatalf("%s: nested target lost", k)
		}
		assertNoKeyPathCanary(t, k+" nested", nested)
		if a := runtimeActionTargetFromManagedRuntimeTarget(target); a == nil {
			t.Fatalf("%s: runtime action target lost", k)
		} else {
			assertNoKeyPathCanary(t, k+" runtime action target", a)
		}
		if m := ManagedRuntimeTargetFromMetadata(map[string]string{"host": "h", k: diagKeyPathCanary}); m != nil {
			assertNoKeyPathCanary(t, k+" metadata", m)
		}
	}
}

func TestSecKeyPathIsNoCredential(t *testing.T) {
	keyPathOnly := runtimeActionTargetFromWire(t, "")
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

// TestSecDiagnosticsNeverReadsValidKeyFile points key_path at a real, readable
// SSH private key, so a future read that swallowed missing-file errors would
// still be caught: the file must never become an auth method.
func TestSecDiagnosticsNeverReadsValidKeyFile(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	var target RuntimeActionTarget
	raw, _ := json.Marshal(map[string]string{"host": "h", "key_path": keyFile, "keyPath": keyFile, "ssh_key_path": keyFile})
	if err := json.Unmarshal(raw, &target); err != nil {
		t.Fatal(err)
	}
	methods, err := runtimeDiagnosticsSSHAuthMethods(&target)
	if err != nil {
		t.Fatalf("key file dereferenced (error oracle): %v", err)
	}
	if len(methods) != 0 {
		t.Fatalf("readable key file became %d auth methods", len(methods))
	}
	if runtimeActionTargetHasSSHCredential(&target) {
		t.Fatal("readable key file counted as an SSH credential")
	}
}
