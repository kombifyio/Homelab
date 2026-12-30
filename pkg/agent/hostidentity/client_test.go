package hostidentity

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func establishAgainst(t *testing.T, bound bool, handler http.HandlerFunc) (*Client, Mode, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	manager, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	if bound {
		if err := manager.SetState(StateBound, ""); err != nil {
			t.Fatal(err)
		}
	}
	client, err := NewClient(ClientConfig{
		Manager: manager, AgentToken: "credential",
		Endpoints: Endpoints{TokenURL: server.URL + "/token", BindURL: server.URL + "/bind", RotateURL: server.URL + "/rotate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mode, err := client.Establish(context.Background())
	return client, mode, err
}

// A Guard that holds a bound key is never talked back onto its bearer
// credential by a control plane that claims to know no host identity.
func TestBoundGuardRefusesToFallBackToBearerWhenIdentityIsReportedUnsupported(t *testing.T) {
	_, mode, err := establishAgainst(t, true, func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) })
	if !errors.Is(err, ErrDowngradeRefused) || mode != ModeLegacy {
		t.Fatalf("Establish = %v, %v; want ErrDowngradeRefused", mode, err)
	}
	// A server that never bound a key keeps the compatibility behavior.
	if _, _, err := establishAgainst(t, false, func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) }); err != nil {
		t.Fatalf("unbound Guard against a control plane without identity = %v", err)
	}
}

// After the control plane revokes the identity the Guard destroys every secret
// that could authenticate the server: the key, the staged rotation key, a
// persisted pairing capability and the enrollment files that carry the worker
// credential. The record stays, revoked, so a restart idles.
func TestDecommissionDestroysEveryCredentialOfARevokedGuard(t *testing.T) {
	dir := t.TempDir()
	manager, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.StageRotation(); err != nil {
		t.Fatal(err)
	}
	if err := manager.SaveBootstrap(Bootstrap{Server: "https://homelab.example", Token: "kpt1.capability-that-must-not-linger"}); err != nil {
		t.Fatal(err)
	}
	enrollment := filepath.Join(t.TempDir(), "agent-enrollment.json")
	for _, path := range []string{enrollment, filepath.Join(dir, EnrollmentFileName)} {
		if err := os.WriteFile(path, []byte(`{"agent_token":"tsra.secret"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.SetState(StateRevoked, "guard_identity_revoked"); err != nil {
		t.Fatal(err)
	}

	if err := manager.Decommission(enrollment); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(dir, "identity.key"), filepath.Join(dir, "identity.key.next"), filepath.Join(dir, "bootstrap.json"),
		filepath.Join(dir, EnrollmentFileName), enrollment,
	} {
		if info, statErr := os.Stat(path); statErr == nil && info.Size() > 0 {
			t.Fatalf("%s still holds %d bytes", filepath.Base(path), info.Size())
		}
	}
	if record := manager.Record(); record.State != StateRevoked || record.KeyThumbprint != "" || manager.Key() != nil {
		t.Fatalf("record after decommission = %+v", record)
	}
	if err := manager.Decommission(enrollment); err != nil {
		t.Fatalf("repeating the decommission failed: %v", err)
	}
}
