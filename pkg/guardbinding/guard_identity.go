package guardbinding

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/privatefs"
)

// GuardIdentityFile contains only the server, worker and household of the
// enrollment that supplied the executor's signing pins. None of them admits a
// command.
const GuardIdentityFile = "guard-identity.json"

// GuardEnrollmentFile holds the number of that enrollment. It is a file of its
// own because StackKits reads GuardIdentityFile byte for byte.
const GuardEnrollmentFile = "guard-enrollment"

type GuardIdentity struct {
	ServerID string `json:"server_id"`
	WorkerID string `json:"worker_id"`
	// TenantID is the household. It is empty when the enrollment named none;
	// whatever needs it then refuses.
	TenantID string `json:"tenant_id,omitempty"`
	// Enrollment rises whenever the server is enrolled again. It is 0 when the
	// enrollment named none, as those of earlier releases; the first signed
	// statement that names one then supplies it (KeepEnrollment). It is
	// enrollmentUnreadable when a number is kept but cannot be read.
	Enrollment int64 `json:"-"`
}

// enrollmentUnreadable is not "none": an earlier statement could pass there.
const enrollmentUnreadable = -1

var errEnrollmentUnreadable = errors.New("the kept enrollment number cannot be read")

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
	unlock, err := lockEnrollment(root)
	if err != nil {
		return err
	}
	defer unlock()
	for _, name := range []string{GuardIdentityFile, GuardEnrollmentFile} {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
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
	if id.Enrollment > 0 {
		if err := privatefs.Replace(root, GuardEnrollmentFile, strconv.AppendInt(nil, id.Enrollment, 10), 0o600); err != nil {
			return err
		}
	}
	return privatefs.Replace(root, GuardIdentityFile, labels, 0o600)
}

func ReadGuardIdentity(dir string) (GuardIdentity, error) {
	root, err := privatefs.Open(dir)
	if err != nil {
		return GuardIdentity{}, err
	}
	defer root.Close()
	return readGuardIdentity(root)
}

func readGuardIdentity(root *os.Root) (GuardIdentity, error) {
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
	id.Enrollment = readEnrollment(root)
	return id, nil
}

// KeepEnrollment records the enrollment a verified statement named for id. Only
// the control plane signs one, so root may learn it there. Reading what is kept,
// comparing and writing are one step for every executor and for a new
// enrollment: the number never goes down, and a server enrolled again since id
// was read is refused.
func KeepEnrollment(dir string, id GuardIdentity, enrollment int64) error {
	root, err := privatefs.Open(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	unlock, err := lockEnrollment(root)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := readGuardIdentity(root)
	if err != nil {
		return err
	}
	kept := current.Enrollment
	current.Enrollment = id.Enrollment
	switch {
	case kept == enrollmentUnreadable:
		return errEnrollmentUnreadable
	case current != id || kept < id.Enrollment || kept > enrollment:
		return errors.New("this server was enrolled again meanwhile")
	case kept == enrollment:
		return nil
	}
	return privatefs.Replace(root, GuardEnrollmentFile, strconv.AppendInt(nil, enrollment, 10), 0o600)
}

// readEnrollment answers 0 only when no number is kept. Commands that do not
// need it go on without a readable one.
func readEnrollment(root *os.Root) int64 {
	info, err := root.Lstat(GuardEnrollmentFile)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil || info.Size() > 20 || info.Mode() != 0o600 {
		return enrollmentUnreadable
	}
	raw, err := privatefs.ReadFile(root, GuardEnrollmentFile)
	if err != nil {
		return enrollmentUnreadable
	}
	number, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || number < 1 {
		return enrollmentUnreadable
	}
	return number
}
