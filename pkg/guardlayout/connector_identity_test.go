//go:build linux

package guardlayout

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// The executor may receive labels from exactly the enrollment whose signing
// keys were captured. Re-applying the layout must not trust a daemon rewrite.
func TestHomeGuardCapture(t *testing.T) {
	opts := &Options{Root: t.TempDir()}
	path := opts.path(EnrollmentFile)
	executor := opts.path(ExecutorStateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		t.Fatal(err)
	}
	signer, err := guardbinding.NewSignerFromSeed(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	paired := func(server, worker string) map[string]any {
		return map[string]any{"runtime_agent_id": "runtime", "worker_id": worker, "server_id": server, "binding_signing_keys": signer.PublicKeys(),
			"channel_bootstrap": map[string]string{"server_id": server, "worker_id": worker}, "private": "never-export"}
	}
	install := func(value any) os.FileInfo {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := captureBindingPins(opts, path, info); err != nil {
			t.Fatal(err)
		}
		return info
	}
	expect := func(server, worker string) {
		t.Helper()
		got, err := guardbinding.ReadGuardIdentity(executor)
		if server == "" {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatal("an incomplete or ambiguous enrollment kept the previous identity")
			}
		} else if err != nil || got.ServerID != server || got.WorkerID != worker {
			t.Fatal("executor identity did not follow root enrollment")
		}
		pins, err := guardbinding.ReadPins(filepath.Join(executor, guardbinding.PinFile))
		if err != nil || len(pins) != 1 || pins[0] != signer.PublicKeys()[0] {
			t.Fatal("ordinary binding pin lost")
		}
	}
	install(paired("srv-1", "worker-1"))
	expect("srv-1", "worker-1")
	info := install(map[string]any{"data": paired("srv-2", "worker-2")})
	expect("srv-2", "worker-2")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := captureBindingPins(opts, path, info); err == nil {
		t.Fatal("a replaced file was read as an approved enrollment")
	}
	expect("srv-2", "worker-2")
	wrapped := map[string]any{"server_id": "other", "data": paired("srv-2", "worker-2")}
	install(wrapped)
	expect("", "")
	other := paired("srv-3", "worker-3")
	other["channel_bootstrap"] = map[string]string{"server_id": "srv-4"}
	install(other)
	expect("", "")
	legacy := paired("srv-3", "worker-3")
	delete(legacy, "worker_id")
	install(legacy)
	expect("", "")
}
