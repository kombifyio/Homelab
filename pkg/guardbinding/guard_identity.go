package guardbinding

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/internal/privatefs"
)

// GuardIdentityFile contains only the server, worker and household of the
// enrollment that supplied the executor's signing pins. None of them admits a
// command.
const GuardIdentityFile = "guard-identity.json"

type GuardIdentity struct {
	ServerID string `json:"server_id"`
	WorkerID string `json:"worker_id"`
	// TenantID is the household. It is empty when the enrollment named none;
	// whatever needs it then refuses.
	TenantID string `json:"tenant_id,omitempty"`
}

var guardLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func (id GuardIdentity) Valid() bool {
	return guardLabel.MatchString(id.ServerID) && guardLabel.MatchString(id.WorkerID) &&
		len(id.TenantID) <= 256 && strings.TrimSpace(id.TenantID) == id.TenantID
}

func (id GuardIdentity) AgreesWith(other GuardIdentity) bool {
	return (other.ServerID == "" || other.ServerID == id.ServerID) &&
		(other.WorkerID == "" || other.WorkerID == id.WorkerID) &&
		(other.TenantID == "" || id.TenantID == "" || other.TenantID == id.TenantID)
}

// CapturePins is for the root-owned enrollment gate only. Invalidate the
// previous labels before replacing the keys. An interrupted re-pair or an
// older enrollment with incomplete labels must never keep the old identity.
func CapturePins(root *os.Root, keys []PinnedKey, id GuardIdentity) error {
	encoded, err := EncodePins(keys)
	if err != nil {
		return err
	}
	if err := root.Remove(GuardIdentityFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := privatefs.Replace(root, PinFile, encoded, 0o600); err != nil {
		return err
	}
	if len(keys) == 0 || !id.Valid() {
		return nil
	}
	labels, err := json.Marshal(id)
	if err != nil {
		return err
	}
	return privatefs.Replace(root, GuardIdentityFile, labels, 0o600)
}

func ReadGuardIdentity(dir string) (GuardIdentity, error) {
	root, err := privatefs.Open(dir)
	if err != nil {
		return GuardIdentity{}, err
	}
	defer root.Close()
	info, err := root.Lstat(GuardIdentityFile)
	if err != nil {
		return GuardIdentity{}, err
	}
	if info.Size() > 2048 || info.Mode() != 0o600 {
		return GuardIdentity{}, privatefs.ErrUnsafeCustody
	}
	raw, err := privatefs.ReadFile(root, GuardIdentityFile)
	if err != nil {
		return GuardIdentity{}, err
	}
	var id GuardIdentity
	if json.Unmarshal(raw, &id) != nil || !id.Valid() {
		return GuardIdentity{}, privatefs.ErrUnsafeCustody
	}
	expected, err := json.Marshal(id)
	if err != nil || !bytes.Equal(raw, expected) {
		return GuardIdentity{}, privatefs.ErrUnsafeCustody
	}
	return id, nil
}
