package journal

import (
	"errors"
	"os"
	"strings"

	"github.com/kombifyio/homelab/internal/privatefs"
)

// Decommission ends the journal of a server whose identity the control plane
// revoked. Acknowledged entries and every deduplication tombstone are removed:
// the control plane holds the receipts, and nothing will be admitted again.
// Evidence that was never acknowledged is the only thing kept, because it
// cannot be re-created; it stays until it is acknowledged or handed off (the
// operator exports or discards the directory). When nothing is left the log is
// destroyed. It returns how many unacknowledged entries remain.
func (s *Store) Decommission() (kept int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denied != nil {
		// A journal that could not be read or written keeps its evidence untouched.
		return len(s.entries), s.denied
	}
	for id, e := range s.entries {
		if e.State == StateAcked {
			delete(s.entries, id)
		}
	}
	s.tombs = map[string]tombstone{}
	if len(s.entries) > 0 {
		if s.file == nil {
			return len(s.entries), errors.New("journal is closed")
		}
		return len(s.entries), s.compactLocked()
	}
	return 0, s.destroyLogLocked()
}

// destroyLogLocked overwrites the log with zeros, syncs it and removes it.
func (s *Store) destroyLogLocked() error {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	path := logName
	if info, statErr := s.root.Stat(path); statErr == nil && info.Mode().IsRegular() {
		if handle, openErr := privatefs.OpenFile(s.root, path, os.O_WRONLY, 0); openErr == nil {
			_ = zeroFile(handle, info.Size())
			_ = handle.Close()
		}
	}
	if removeErr := s.root.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return removeErr
	}
	s.size = 0
	return nil
}

// HandOff removes every entry of tenantID, whatever its state, after the
// caller archived them under a custodian-confirmed cross-tenant handoff
// (guardbinding.TenantHandoffReceipt). Deduplication tombstones go as well: a
// handoff runs only on a decommissioned Guard, which admits nothing until it
// is paired again. When no entry of another tenant remains the log is
// overwritten and destroyed; otherwise it is rewritten without the removed
// entries. It returns how many entries were removed.
func (s *Store) HandOff(tenantID string) (removed int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denied != nil {
		return 0, s.denied
	}
	if strings.TrimSpace(tenantID) == "" {
		return 0, errors.New("a handoff names the prior tenant")
	}
	for id, e := range s.entries {
		if e.Intent.TenantID == tenantID {
			delete(s.entries, id)
			removed++
		}
	}
	s.tombs = map[string]tombstone{}
	if len(s.entries) == 0 {
		return removed, s.destroyLogLocked()
	}
	if s.file == nil {
		return removed, errors.New("journal is closed")
	}
	// The rewrite replaces the log by rename, which would leave the removed
	// payloads in the old file's blocks: keep a handle on the old file and
	// overwrite it once the rewrite is durable.
	old, err := privatefs.OpenFile(s.root, logName, os.O_WRONLY, 0)
	if err != nil {
		return removed, err
	}
	defer old.Close()
	info, err := old.Stat()
	if err != nil {
		return removed, err
	}
	if err := s.compactLocked(); err != nil {
		return removed, err
	}
	return removed, zeroFile(old, info.Size())
}

// RelabelTenant moves every entry of from to to after an operator-staged
// same-subject tenant rebind (guardidentity.TenantRebindDirective): the
// person is the same, only the tenant label of their binding changed, so the
// entries, outcomes and fences continue under the canonical tenant instead of
// being held as a predecessor's. It never applies between two people; that is
// HandOff. The log is rewritten; it returns how many entries moved.
func (s *Store) RelabelTenant(from, to string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denied != nil {
		return 0, s.denied
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if from == "" || to == "" || from == to {
		return 0, errors.New("a tenant relabel names two different tenants")
	}
	moved := 0
	for _, e := range s.entries {
		if e.Intent.TenantID == from {
			e.Intent.TenantID = to
			moved++
		}
	}
	if moved == 0 {
		return 0, nil
	}
	if s.file == nil {
		return moved, errors.New("journal is closed")
	}
	return moved, s.compactLocked()
}

func zeroFile(handle *os.File, size int64) error {
	zeros := make([]byte, 1<<20)
	for offset := int64(0); offset < size; {
		chunk := min(size-offset, int64(len(zeros)))
		if _, err := handle.WriteAt(zeros[:chunk], offset); err != nil {
			return err
		}
		offset += chunk
	}
	return handle.Sync()
}
