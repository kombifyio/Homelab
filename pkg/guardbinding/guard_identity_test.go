package guardbinding

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kombifyio/homelab/internal/privatefs"
)

func TestGuardIdentityFollowsRootPins(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "executor")
	root, err := privatefs.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	signer, err := NewSignerFromSeed(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	keys := signer.PublicKeys()
	path := filepath.Join(dir, GuardIdentityFile)
	id := GuardIdentity{ServerID: "srv-1", WorkerID: "worker-1"}
	write := func(id GuardIdentity, keys []PinnedKey) {
		t.Helper()
		if err := CapturePins(root, keys, id); err != nil {
			t.Fatal(err)
		}
	}
	write(id, keys)
	if got, err := ReadGuardIdentity(dir); err != nil || got != id {
		t.Fatal("the enrolled worker and server must be pinned together")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"server_id":"srv-1","worker_id":"worker-1"}` {
		t.Fatal("the identity file may carry only the two public labels")
	}
	if !id.AgreesWith(GuardIdentity{ServerID: "srv-1"}) || id.AgreesWith(GuardIdentity{WorkerID: "worker-2"}) || id.AgreesWith(GuardIdentity{ServerID: "srv-2"}) {
		t.Fatal("conflict in an enrollment wrapper was overlooked")
	}
	for _, bad := range []GuardIdentity{{}, {ServerID: "srv-1"}, {ServerID: "srv-1", WorkerID: "worker/2"}} {
		write(id, keys)
		write(bad, keys)
		if _, err := ReadGuardIdentity(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("incomplete re-pair kept the old identity")
		}
		if pins, err := ReadPins(filepath.Join(dir, PinFile)); err != nil || len(pins) != 1 || pins[0] != keys[0] {
			t.Fatal("legacy enrollment lost the ordinary binding pin")
		}
	}
	write(id, nil)
	if _, err := ReadGuardIdentity(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an unpinned enrollment was advertised")
	}
	write(GuardIdentity{ServerID: "srv-2", WorkerID: "worker-2"}, keys)
	if got, err := ReadGuardIdentity(dir); err != nil || got.ServerID != "srv-2" || got.WorkerID != "worker-2" {
		t.Fatal("re-pair was not reflected")
	}
	if err := os.WriteFile(path, []byte(`{"server_id":"srv-2","worker_id":"worker-2","tenant":"other"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadGuardIdentity(dir); err == nil {
		t.Fatal("an extra field was accepted")
	}
	write(id, keys)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadGuardIdentity(dir); err == nil {
		t.Fatal("a public file was accepted")
	}
	write(id, keys)
	if err := os.Link(path, path+".second"); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadGuardIdentity(dir); err == nil {
		t.Fatal("a second link was accepted")
	}
}
