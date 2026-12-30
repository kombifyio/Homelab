package httpguard

import (
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

func (d *durableOps) openLocked() {
	d.lastOpen = time.Now()
	if d.store != nil {
		_ = d.store.Close()
		d.store = nil
	}
	var store *journal.Store
	var err error
	if d.opts.CustodyRoot != nil {
		store, err = journal.OpenRoot(d.opts.CustodyRoot, d.opts.Journal)
	} else {
		store, err = journal.Open(d.opts.Dir, d.opts.Journal)
	}
	d.store, d.openErr = store, err
	if err != nil {
		d.c.log.Warn("guard_journal_open_failed", "error", err.Error())
		return
	}
	if denied := store.Denied(); denied != nil {
		d.c.log.Warn("guard_journal_denied", "reason", denied.Reason, "detail", denied.Detail)
	}
}

// writable returns the journal when it can record new work. Recoverable
// denials (full disk, transient write failure) are retried at a bounded rate.
func (d *durableOps) writable() (*journal.Store, *guardbinding.Denial) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.store == nil || recoverable(d.store.Denied()) {
		if time.Since(d.lastOpen) >= journalReopenEvery {
			d.openLocked()
		}
	}
	if d.store == nil {
		return nil, guardbinding.Denyf(guardbinding.CodeJournalUnavailable, "journal cannot be opened: %v", d.openErr)
	}
	if denied := d.store.Denied(); denied != nil {
		return nil, guardbinding.Denyf(guardbinding.CodeJournalUnavailable, "journal refuses writes: %s", denied.Reason)
	}
	return d.store, nil
}

// close releases the journal lock so a restarted Guard in the same process, or
// the next process, can own it.
func (d *durableOps) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.store != nil {
		_ = d.store.Close()
	}
}

func (d *durableOps) readable() *journal.Store {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store
}

func recoverable(denied *journal.DeniedError) bool {
	if denied == nil {
		return false
	}
	switch denied.Reason {
	case journal.ReasonFull, journal.ReasonWriteFailed, journal.ReasonUnavailable, journal.ReasonPermissions:
		return true
	}
	return false
}

func (d *durableOps) kick() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// health is the heartbeat projection of the journal.
func (d *durableOps) health() *guardbinding.JournalHealth {
	d.mu.Lock()
	store, openErr := d.store, d.openErr
	d.mu.Unlock()
	if store == nil {
		reason := journal.ReasonUnavailable
		if openErr != nil && !errors.Is(openErr, journal.ErrLocked) {
			reason = openErr.Error()
		}
		return &guardbinding.JournalHealth{Contract: guardbinding.ContractVersion, State: guardbinding.JournalDenied, Reason: reason}
	}
	h := store.Health()
	out := guardbinding.JournalHealth{
		Contract: guardbinding.ContractVersion, State: guardbinding.JournalOK, Reason: h.Reason,
		UnresolvedOutcomeUnknown: h.UnresolvedUnknown, UnackedResults: h.UnackedResults, InFlight: h.InFlight,
		SchemaVersion: h.SchemaVersion, Bytes: h.Bytes, BudgetBytes: h.BudgetBytes,
	}
	if h.State != "ok" {
		out.State = guardbinding.JournalDenied
	}
	return &out
}
