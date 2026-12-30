package journal

import (
	"encoding/binary"
	"sort"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

// Compact drops acknowledged entries into deduplication tombstones, drops
// tombstones whose horizon passed, and rewrites the log atomically.
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.compactLocked()
}

func (s *Store) horizon(e *entryState) time.Time {
	byAuthority := e.Intent.AuthorityExpiresAt.Add(s.opts.ClockMargin)
	byAck := e.ackedAt.Add(s.opts.MinTombstone)
	if byAck.After(byAuthority) {
		return byAck
	}
	return byAuthority
}

func (s *Store) compactLocked() error {
	if s.denied != nil {
		return s.denied
	}
	now := s.opts.Now()
	var records []record
	if s.highGen > 0 {
		records = append(records, record{Kind: "gen", At: now, Generation: s.highGen})
	}
	tombs := map[string]tombstone{}
	for id, t := range s.tombs {
		if now.Before(t.ExpiresAt) {
			tombs[id] = t
		}
	}
	ids := make([]string, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		e := s.entries[id]
		if e.State == StateAcked {
			if horizon := s.horizon(e); now.Before(horizon) {
				tombs[id] = tombstone{Digest: e.Intent.PayloadDigest, ExpiresAt: horizon}
			}
			continue
		}
		intent := e.Intent
		records = append(records, record{Kind: "intent", At: e.IntentAt, Intent: &intent})
		if !e.DispatchedAt.IsZero() {
			records = append(records, record{Kind: "dispatched", ID: id, At: e.DispatchedAt})
		}
		if e.Executor != nil {
			ref := *e.Executor
			records = append(records, record{Kind: "executor", ID: id, At: e.DispatchedAt, Executor: &ref})
		}
		for _, result := range e.Results {
			result := result
			if result.Revision <= e.AckedRevision {
				result.Payload = nil
			}
			records = append(records, record{Kind: "result", ID: id, At: result.At, Result: &result})
		}
		if e.AckedRevision > 0 {
			records = append(records, record{Kind: "ack", ID: id, At: e.ackedAt, Revision: e.AckedRevision, Rejected: e.Rejected})
		}
	}
	tombIDs := make([]string, 0, len(tombs))
	for id := range tombs {
		tombIDs = append(tombIDs, id)
	}
	sort.Strings(tombIDs)
	for _, id := range tombIDs {
		t := tombs[id]
		records = append(records, record{Kind: "tombstone", ID: id, At: now, Tombstone: &t})
	}

	tmp, tmpPath, err := privatefs.CreateTemp(s.root, logName+".tmp-", 0o600)
	if err != nil {
		return err
	}
	cleanup := func() { _ = tmp.Close(); _ = s.root.Remove(tmpPath) }
	header := make([]byte, headerSize)
	copy(header, magic)
	binary.LittleEndian.PutUint32(header[len(magic):], SchemaVersion)
	offset := int64(0)
	write := func(b []byte) error {
		_, err := tmp.WriteAt(b, offset)
		offset += int64(len(b))
		return err
	}
	if err := write(header); err != nil {
		cleanup()
		return err
	}
	for _, rec := range records {
		buf, err := encodeRecord(rec)
		if err != nil {
			cleanup()
			return err
		}
		if err := write(buf); err != nil {
			cleanup()
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := s.root.Rename(tmpPath, logName); err != nil {
		cleanup()
		return err
	}
	if err := syncDir(s.root); err != nil {
		// The rename happened; the new file is complete either way.
		_ = tmp.Close()
		return err
	}
	old := s.file
	s.file = tmp
	s.size = offset
	if old != nil {
		_ = old.Close()
	}
	// Rebuild derived state from what was written so memory equals disk.
	s.entries, s.tombs = map[string]*entryState{}, map[string]tombstone{}
	highGen := s.highGen
	s.highGen = 0
	for _, rec := range records {
		if err := s.apply(rec); err != nil {
			s.denied = &DeniedError{Reason: ReasonCorrupt, Detail: "compaction produced an inconsistent journal: " + err.Error()}
			return s.denied
		}
	}
	if highGen > s.highGen {
		s.highGen = highGen
	}
	return nil
}
