package journal

import (
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/privatefs"
)

type entryState struct {
	Entry
	ackedAt time.Time
}

func (e *entryState) recompute() {
	if last, ok := e.Latest(); ok {
		switch {
		case last.Open():
			e.State = StateOutcomeUnknown
		case e.AckedRevision >= last.Revision:
			e.State = StateAcked
		default:
			e.State = StateResultPending
		}
		return
	}
	if !e.DispatchedAt.IsZero() {
		e.State = StateDispatched
		return
	}
	e.State = StateIntent
}

func (e *entryState) snapshot() Entry {
	out := e.Entry
	out.Intent.Hint = append(json.RawMessage(nil), e.Intent.Hint...)
	if e.Executor != nil {
		ref := *e.Executor
		out.Executor = &ref
	}
	out.Results = append([]ResultRecord(nil), e.Results...)
	return out
}

// Store is one open journal. All methods are safe for concurrent use.
type Store struct {
	mu           sync.Mutex
	dir          string
	root         *os.Root
	opts         Options
	lock         *os.File
	file         *os.File
	size         int64
	entries      map[string]*entryState
	tombs        map[string]tombstone
	highGen      int64
	denied       *DeniedError
	tornRepaired bool
	schema       int
}

// Open acquires the single-writer lock and replays the journal in dir. It
// returns an error only when the journal cannot be owned at all (another
// process holds it, or the directory is unusable). A corrupt, incompatible or
// unwritable journal opens in a denied state: Health and Entries still work,
// every mutation fails closed, and the file is left untouched.
func Open(dir string, opts Options) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("journal directory is required")
	}
	root, err := privatefs.Open(dir)
	if err != nil {
		return nil, err
	}
	return openRoot(root, opts)
}

// OpenRoot uses the existing journal with a clone of admitted node custody.
// It never reopens the configured pathname after a directory replacement.
func OpenRoot(custody *os.Root, opts Options) (*Store, error) {
	root, err := custody.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	if err := privatefs.CheckRoot(root); err != nil {
		root.Close()
		return nil, err
	}
	return openRoot(root, opts)
}

func openRoot(root *os.Root, opts Options) (*Store, error) {
	opts = opts.withDefaults()
	s := &Store{dir: root.Name(), root: root, opts: opts, entries: map[string]*entryState{}, tombs: map[string]tombstone{}, schema: SchemaVersion}
	lock, err := acquireLock(root, lockName)
	if err != nil {
		root.Close()
		return nil, err
	}
	s.lock = lock
	s.load()
	return s, nil
}

// Close releases the writer lock. There is no buffered state: a process that
// dies has the same durable state as one that calls Close.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if s.file != nil {
		err = s.file.Close()
		s.file = nil
	}
	if s.lock != nil {
		err = errors.Join(err, releaseLock(s.lock))
		s.lock = nil
	}
	if s.denied == nil {
		s.denied = &DeniedError{Reason: ReasonUnavailable, Detail: "journal closed"}
	}
	if s.root != nil {
		err = errors.Join(err, s.root.Close())
		s.root = nil
	}
	return err
}

// Denied returns the reason new writes are refused, or nil.
func (s *Store) Denied() *DeniedError {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.denied
}

// HighestGeneration is the highest credential generation this journal has seen.
func (s *Store) HighestGeneration() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.highGen
}

// NoteGeneration persists a newly observed credential generation. Generations
// only move forward, which is what lets a later stale dispatch be recognized.
func (s *Store) NoteGeneration(generation int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation <= s.highGen {
		return nil
	}
	return s.appendLocked(record{Kind: "gen", Generation: generation})
}

// MaxResultBytes is the bound of one persisted result payload.
func (s *Store) MaxResultBytes() int64 { return s.opts.MaxResultBytes }

// Entry returns one command's snapshot.
func (s *Store) Entry(id string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return Entry{}, false
	}
	return e.snapshot(), true
}

// Entries returns snapshots, oldest first, of the commands for which keep
// returns true (all when keep is nil).
func (s *Store) Entries(keep func(Entry) bool) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, 0, len(s.entries))
	for _, e := range s.entries {
		snap := e.snapshot()
		if keep == nil || keep(snap) {
			out = append(out, snap)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IntentAt.Equal(out[j].IntentAt) {
			return out[i].Intent.CommandID < out[j].Intent.CommandID
		}
		return out[i].IntentAt.Before(out[j].IntentAt)
	})
	return out
}

// Fenced returns the mutating commands on resourceKey whose effect is not
// settled: dispatched or of unknown outcome. A command that only has an intent
// has started nothing. A new mutating command on the same resource must wait.
func (s *Store) Fenced(resourceKey, exceptID string) []Entry {
	return s.Entries(func(e Entry) bool {
		if e.Intent.CommandID == exceptID || !e.Intent.Mutating || e.Intent.ResourceKey != resourceKey {
			return false
		}
		return e.State == StateDispatched || e.State == StateOutcomeUnknown
	})
}

// Health summarizes the journal for heartbeat and diagnostics.
func (s *Store) Health() Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := Health{State: "ok", SchemaVersion: s.schema, Bytes: s.size, BudgetBytes: s.opts.MaxBytes, Entries: len(s.entries), TornTailRepaired: s.tornRepaired}
	if s.denied != nil {
		h.State, h.Reason, h.Detail = "denied", s.denied.Reason, s.denied.Detail
	}
	for _, e := range s.entries {
		switch e.State {
		case StateIntent, StateDispatched:
			h.InFlight++
		case StateResultPending:
			h.UnackedResults++
		case StateOutcomeUnknown:
			h.UnresolvedUnknown++
			if e.AckedRevision < int64(len(e.Results)) {
				h.UnackedResults++
			}
		}
	}
	return h
}
