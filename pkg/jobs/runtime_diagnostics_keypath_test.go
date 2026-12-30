package jobs

import (
	"encoding/json"
	"strings"
	"testing"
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
