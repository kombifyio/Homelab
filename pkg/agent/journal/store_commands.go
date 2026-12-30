package journal

import (
	"errors"
	"fmt"
	"strings"
)

func validIntent(in Intent) error {
	if strings.TrimSpace(in.CommandID) == "" || strings.TrimSpace(in.PayloadDigest) == "" ||
		strings.TrimSpace(in.TenantID) == "" || strings.TrimSpace(in.WorkerID) == "" ||
		strings.TrimSpace(in.Operation) == "" || strings.TrimSpace(in.ResourceKey) == "" {
		return errors.New("intent requires command, tenant, worker, operation, resource and payload digest")
	}
	return nil
}

// Admit persists the intent of a command before any effect. A command that is
// already known returns its existing entry and existing=true without writing:
// the caller must continue from that state, never execute again.
func (s *Store) Admit(in Intent) (entry Entry, existing bool, err error) {
	if err := validIntent(in); err != nil {
		return Entry{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if tomb, ok := s.tombs[in.CommandID]; ok {
		if tomb.Digest != in.PayloadDigest {
			return Entry{}, false, ErrDigestConflict
		}
		return Entry{}, false, ErrTombstoned
	}
	if known, ok := s.entries[in.CommandID]; ok {
		if known.Intent.PayloadDigest != in.PayloadDigest {
			return Entry{}, false, ErrDigestConflict
		}
		return known.snapshot(), true, nil
	}
	if s.denied != nil {
		return Entry{}, false, s.denied
	}
	if int64(len(in.Hint)) > s.opts.MaxIntentBytes {
		return Entry{}, false, ErrEntryTooLarge
	}
	if err := s.reserveLocked(); err != nil {
		return Entry{}, false, err
	}
	if err := s.appendLocked(record{Kind: "intent", Intent: &in}); err != nil {
		return Entry{}, false, err
	}
	return s.entries[in.CommandID].snapshot(), false, nil
}

// reserveLocked guarantees space for this command's result, and for the
// results of every admitted command that has none yet, before it is admitted.
// It never drops unacknowledged or uncertain work to make room.
func (s *Store) reserveLocked() error {
	reserve := func() int64 {
		pending := int64(0)
		for _, e := range s.entries {
			if len(e.Results) == 0 {
				pending++
			}
		}
		return (pending + 1) * s.opts.MaxResultBytes
	}
	if s.size+reserve() > s.opts.MaxBytes {
		if err := s.compactLocked(); err != nil {
			return err
		}
		if s.size+reserve() > s.opts.MaxBytes {
			return &DeniedError{Reason: ReasonFull, Detail: fmt.Sprintf("journal %d of %d bytes with unacknowledged work", s.size, s.opts.MaxBytes)}
		}
	}
	var available uint64
	var err error
	if s.opts.FreeBytes != nil {
		available, err = s.opts.FreeBytes(s.dir)
	} else {
		available, err = freeBytes(s.root)
	}
	if err == nil && available < uint64(reserve()+s.opts.MaxResultBytes/4) { // #nosec G115 -- a positive, bounded byte count.
		return &DeniedError{Reason: ReasonFull, Detail: fmt.Sprintf("%d bytes free on the journal volume", available)}
	}
	return nil
}

// MarkDispatched writes the marker that must be durable before the executor is
// invoked. From here until a result exists the outcome is uncertain.
func (s *Store) MarkDispatched(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return ErrNotFound
	}
	if e.State != StateIntent {
		return fmt.Errorf("%w: dispatch from %s", ErrInvalidTransition, e.State)
	}
	return s.appendLocked(record{Kind: "dispatched", ID: id})
}

// RecordExecutor stores the executor process group after it started. It is
// best effort for exclusion on restart; the dispatched marker already makes the
// command uncertain.
func (s *Store) RecordExecutor(id string, ref ExecutorRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return ErrNotFound
	}
	if e.State != StateDispatched {
		return fmt.Errorf("%w: executor record from %s", ErrInvalidTransition, e.State)
	}
	return s.appendLocked(record{Kind: "executor", ID: id, Executor: &ref})
}

// RecordResult makes one immutable outcome revision durable before it is
// delivered.
func (s *Store) RecordResult(id string, result ResultRecord) error {
	if result.State != ReportTerminal && result.State != ReportOutcomeUnknown && result.State != ReportRejected && result.State != ReportResolved {
		return fmt.Errorf("%w: unknown report state %q", ErrInvalidTransition, result.State)
	}
	if strings.TrimSpace(result.Digest) == "" {
		return errors.New("result requires a digest")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if int64(len(result.Payload)) > s.opts.MaxResultBytes {
		return ErrEntryTooLarge
	}
	e, ok := s.entries[id]
	if !ok {
		return ErrNotFound
	}
	if result.Revision != int64(len(e.Results))+1 {
		return fmt.Errorf("%w: revision %d after %d", ErrInvalidTransition, result.Revision, len(e.Results))
	}
	if result.Revision == 1 {
		switch result.State {
		case ReportRejected:
			if e.State != StateIntent {
				return fmt.Errorf("%w: rejection after dispatch", ErrInvalidTransition)
			}
		case ReportResolved:
			return fmt.Errorf("%w: a first revision cannot be a resolution", ErrInvalidTransition)
		default:
			if e.State != StateDispatched {
				return fmt.Errorf("%w: result before dispatch", ErrInvalidTransition)
			}
		}
	} else {
		prior := e.Results[len(e.Results)-1]
		if !prior.Open() || result.State == ReportRejected || result.PriorDigest != prior.Digest {
			return fmt.Errorf("%w: a resolution must supersede an outcome_unknown revision", ErrInvalidTransition)
		}
	}
	return s.appendLocked(record{Kind: "result", ID: id, Result: &result})
}

// Ack records that the control plane committed the revision. Acknowledging an
// older revision again is a no-op. rejected marks a permanent refusal of the
// delivery; the evidence is retained.
func (s *Store) Ack(id string, revision int64, rejected bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return ErrNotFound
	}
	if revision < 1 || revision > int64(len(e.Results)) {
		return fmt.Errorf("%w: ack of revision %d", ErrInvalidTransition, revision)
	}
	if revision <= e.AckedRevision && !rejected {
		return nil
	}
	if err := s.appendLocked(record{Kind: "ack", ID: id, Revision: revision, Rejected: rejected}); err != nil {
		return err
	}
	if s.size > s.opts.CompactAfterBytes {
		// Compaction failure must not turn a durable ack into an error.
		_ = s.compactLocked()
	}
	return nil
}
