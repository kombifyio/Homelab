package journal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"github.com/kombifyio/homelab/internal/privatefs"
)

func (s *Store) load() {
	path := logName
	data, err := privatefs.ReadFile(s.root, path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := s.createLog(path); err != nil {
			s.denied = &DeniedError{Reason: ReasonWriteFailed, Detail: err.Error()}
		}
		return
	case err != nil:
		s.denied = &DeniedError{Reason: ReasonUnavailable, Detail: err.Error()}
		return
	}

	if len(data) < headerSize || string(data[:len(magic)]) != magic {
		if len(data) < headerSize {
			// A crash while the header was being created leaves a file that
			// never held a record; nothing durable is lost by starting over.
			if err := s.createLog(path); err != nil {
				s.denied = &DeniedError{Reason: ReasonWriteFailed, Detail: err.Error()}
			}
			return
		}
		s.denied = &DeniedError{Reason: ReasonCorrupt, Detail: "unrecognized journal header"}
		return
	}
	schema := int(binary.LittleEndian.Uint32(data[len(magic) : len(magic)+4]))
	s.schema = schema
	if schema > SchemaVersion || schema < 1 {
		s.denied = &DeniedError{Reason: ReasonSchema, Detail: fmt.Sprintf("journal schema %d, this Guard supports %d", schema, SchemaVersion)}
		return
	}
	good, torn, err := s.replay(data)
	if err != nil {
		s.entries, s.tombs, s.highGen = map[string]*entryState{}, map[string]tombstone{}, 0
		// Keep what replayed cleanly readable for diagnosis.
		s.replayPrefixOnly(data)
		s.denied = &DeniedError{Reason: ReasonCorrupt, Detail: err.Error()}
		return
	}
	file, err := privatefs.OpenFile(s.root, path, os.O_RDWR, 0o600)
	if err != nil {
		s.denied = &DeniedError{Reason: ReasonUnavailable, Detail: err.Error()}
		return
	}
	if torn {
		// The tail was never acknowledged to a caller: an append is durable
		// only after its fsync returns, and this record failed that test.
		if err := file.Truncate(good); err != nil {
			_ = file.Close()
			s.denied = &DeniedError{Reason: ReasonWriteFailed, Detail: "truncate torn tail: " + err.Error()}
			return
		}
		if err := file.Sync(); err != nil {
			_ = file.Close()
			s.denied = &DeniedError{Reason: ReasonWriteFailed, Detail: "sync torn tail repair: " + err.Error()}
			return
		}
		s.tornRepaired = true
	}
	s.file = file
	s.size = good
}

// replayPrefixOnly rebuilds the readable part of a corrupt journal for
// read-only diagnosis. It never writes.
func (s *Store) replayPrefixOnly(data []byte) {
	offset := int64(headerSize)
	for offset+recHeaderLen <= int64(len(data)) {
		rec, next, err := decodeRecord(data, offset, s.opts.MaxResultBytes+maxRecordExtra)
		if err != nil {
			return
		}
		if s.apply(rec) != nil {
			return
		}
		offset = next
	}
}

// replay applies every record. It returns the size of the durable prefix and
// whether an incomplete final record follows it.
func (s *Store) replay(data []byte) (good int64, torn bool, err error) {
	offset := int64(headerSize)
	maxRecord := s.opts.MaxResultBytes + maxRecordExtra
	for offset < int64(len(data)) {
		rec, next, decodeErr := decodeRecord(data, offset, maxRecord)
		if errors.Is(decodeErr, errTornTail) {
			return offset, true, nil
		}
		if decodeErr != nil {
			return 0, false, decodeErr
		}
		if applyErr := s.apply(rec); applyErr != nil {
			return 0, false, fmt.Errorf("record at offset %d: %w", offset, applyErr)
		}
		offset = next
	}
	return offset, false, nil
}

func (s *Store) apply(rec record) error {
	switch rec.Kind {
	case "gen":
		if rec.Generation > s.highGen {
			s.highGen = rec.Generation
		}
	case "intent":
		if rec.Intent == nil || rec.Intent.CommandID == "" {
			return errors.New("intent without identity")
		}
		if _, exists := s.entries[rec.Intent.CommandID]; exists {
			return errors.New("duplicate intent")
		}
		e := &entryState{Entry: Entry{Intent: *rec.Intent, IntentAt: rec.At}}
		e.recompute()
		s.entries[rec.Intent.CommandID] = e
	case "dispatched":
		e, ok := s.entries[rec.ID]
		if !ok {
			return errors.New("dispatched marker without intent")
		}
		e.DispatchedAt = rec.At
		e.recompute()
	case "executor":
		e, ok := s.entries[rec.ID]
		if !ok || rec.Executor == nil {
			return errors.New("executor record without intent")
		}
		ref := *rec.Executor
		e.Executor = &ref
	case "result":
		e, ok := s.entries[rec.ID]
		if !ok || rec.Result == nil || rec.Result.Revision != int64(len(e.Results))+1 {
			return errors.New("result record out of order")
		}
		e.Results = append(e.Results, *rec.Result)
		e.recompute()
	case "ack":
		e, ok := s.entries[rec.ID]
		if !ok || rec.Revision < 1 || rec.Revision > int64(len(e.Results)) {
			return errors.New("ack for unknown revision")
		}
		if rec.Revision > e.AckedRevision {
			e.AckedRevision = rec.Revision
			e.ackedAt = rec.At
		}
		if rec.Rejected {
			e.Rejected = true
		}
		e.recompute()
	case "tombstone":
		if rec.Tombstone == nil || rec.ID == "" {
			return errors.New("tombstone without identity")
		}
		delete(s.entries, rec.ID)
		s.tombs[rec.ID] = *rec.Tombstone
	default:
		return fmt.Errorf("unknown record kind %q", rec.Kind)
	}
	if rec.Kind == "intent" && rec.Intent != nil && rec.Intent.Generation > s.highGen {
		s.highGen = rec.Intent.Generation
	}
	return nil
}
