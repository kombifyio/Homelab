package guardlayout

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/kombifyio/homelab/internal/privatefs"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// prepareExecutorDirectories leaves every existing daemon inode untouched.
// Custody is transferred only after the executor answers and the supervisor
// has stopped the daemon that could still write it.
func prepareExecutorDirectories(opts *Options) error {
	for _, path := range []string{configRoot, stateRoot, "/usr/local/libexec"} {
		if err := os.MkdirAll(opts.path(path), 0o755); err != nil {
			return err
		}
	}
	// The executor hides Guard custody with a mandatory InaccessiblePaths
	// mount. Its namespace cannot start on a fresh host until that anchor
	// exists. Create only a missing empty directory; an existing daemon's
	// ownership, permissions and contents stay untouched until the verified
	// executor and supervised custody transfer below take over.
	anchor, err := os.OpenRoot(opts.path(stateRoot))
	if err != nil {
		return err
	}
	defer anchor.Close()
	if err := anchor.Mkdir("guard", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := anchor.Lstat("guard")
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: Guard namespace anchor must be a directory", privatefs.ErrUnsafeCustody)
	}
	root, err := privatefs.Open(opts.path(ExecutorStateDir))
	if err != nil {
		return err
	}
	return root.Close()
}

func transferDaemonCustody(opts *Options, uid, gid int) error {
	type entry struct {
		path      string
		mode      os.FileMode
		uid, gid  int
		recursive bool
	}
	entries := []entry{
		{configRoot, 0o750, 0, gid, false},
		{stateRoot, 0o755, 0, 0, false},
		{GuardStateDir, 0o700, uid, gid, true},
		{HandoffDir, 0o700, uid, gid, true},
		{"/usr/local/libexec", 0o755, 0, 0, false},
	}
	for _, e := range entries {
		full := opts.path(e.path)
		if err := os.MkdirAll(full, e.mode); err != nil {
			return err
		}
		if err := os.Chmod(full, e.mode); err != nil {
			return err
		}
		if err := opts.Chown(full, e.uid, e.gid); err != nil {
			return err
		}
		if e.recursive {
			if err := chownTree(opts, full, e.uid, e.gid); err != nil {
				return err
			}
		}
	}
	// The enrollment is the Guard's credential; only the daemon user reads it.
	enrollment := opts.path(enrollmentFile)
	if info, err := os.Lstat(enrollment); err == nil {
		if !info.Mode().IsRegular() || linkCount(info) > 1 {
			return errors.New("the enrollment must be a single-link regular file")
		}
		if err := captureBindingPins(opts, enrollment, info); err != nil {
			return err
		}
		if err := os.Chmod(enrollment, 0o600); err != nil {
			return err
		}
		if err := opts.Chown(enrollment, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

// adoptRootWrittenEnrollment hands a split installation an enrollment root
// wrote since the last layout run, such as after a re-pairing with sudo: it
// re-pins its binding keys and gives the file to the daemon user. An enrollment
// the daemon user already owns is left alone and never re-pinned.
func adoptRootWrittenEnrollment(opts *Options, uid, gid int) error {
	enrollment := opts.path(enrollmentFile)
	info, err := os.Lstat(enrollment)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || linkCount(info) > 1 {
		return errors.New("the enrollment must be a single-link regular file")
	}
	if !ownedByCaller(info) {
		return nil
	}
	if err := captureBindingPins(opts, enrollment, info); err != nil {
		return err
	}
	if err := os.Chmod(enrollment, 0o600); err != nil {
		return err
	}
	return opts.Chown(enrollment, uid, gid)
}

// captureBindingPins copies the enrollment's binding keys into the executor's
// root-only pin file. Only an enrollment this (root) process owns is trusted:
// once the daemon user owns it, the daemon could have rewritten it, so a later
// run keeps the pins it already has.
func captureBindingPins(opts *Options, enrollment string, info fs.FileInfo) error {
	if !ownedByCaller(info) {
		return nil
	}
	file, err := os.Open(enrollment) // #nosec G304 -- fixed Guard path checked before and after open.
	if err != nil {
		return err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) || !ownedByCaller(current) || !current.Mode().IsRegular() || linkCount(current) != 1 {
		return errors.New("the enrollment changed before pairing")
	}
	const limit = 1 << 20 // same bound as publishRootEnrollment
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	defer clear(data)
	if err != nil || len(data) > limit {
		return errors.New("the enrollment cannot be read within its limit")
	}
	// The enrollment is the redemption response, usually in its {"data": ...}
	// envelope; the daemon reads it the same way (parseAgentEnrollment).
	type enrollmentKeys struct {
		guardbinding.GuardIdentity
		Channel        guardbinding.GuardIdentity `json:"channel_bootstrap"`
		RuntimeAgentID string                     `json:"runtime_agent_id"`
		AgentToken     string                     `json:"agent_token"`
		Keys           []guardbinding.PinnedKey   `json:"binding_signing_keys"`
		Identity       struct {
			Enrollment int64 `json:"enrollment"`
		} `json:"identity"`
	}
	var doc struct {
		enrollmentKeys
		Data enrollmentKeys `json:"data"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("read binding keys from the enrollment: %w", err)
	}
	selection := doc.enrollmentKeys
	if doc.Data.RuntimeAgentID != "" || doc.Data.AgentToken != "" {
		selection = doc.Data
	}
	// Use only the envelope that supplied the pins. Server and worker are
	// separate from runtime_agent_id on older Guard registrations.
	id := selection.GuardIdentity
	if id.TenantID == "" {
		id.TenantID = selection.Channel.TenantID
	}
	if !id.AgreesWith(doc.GuardIdentity) || !id.AgreesWith(doc.Channel) ||
		!id.AgreesWith(doc.Data.GuardIdentity) || !id.AgreesWith(doc.Data.Channel) {
		id = guardbinding.GuardIdentity{}
	}
	id.Enrollment = selection.Identity.Enrollment
	root, err := privatefs.Open(opts.path(ExecutorStateDir))
	if err != nil {
		return err
	}
	defer root.Close()
	return guardbinding.CapturePins(root, selection.Keys, id)
}
