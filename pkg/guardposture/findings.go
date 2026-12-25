package guardposture

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Finding scopes: each report reconciles the findings of the scope it observed
// and leaves the others alone.
const (
	ScopeSecurity = "security"
	ScopeRecovery = "recovery"
	ScopeGuard    = "guard"
)

// Finding keys outside the per-control ones.
const (
	keyBackupStale       = "recovery:backup"
	keyBackupBlocked     = "recovery:backup_blocked"
	keyBackupMissing     = "recovery:backup_missing"
	keyBackupDrive       = "recovery:backup_drive"
	keyDrillStale        = "recovery:restore_drill"
	keyUpdateRolledBack  = "guard:update_rolled_back"
	keyRecoveryNeeded    = "guard:recovery_needed"
	keyOutcomeNeedsOpRaw = "guard:outcome_needs_operator"
)

// Reason codes of `stackkit backup status`. Only backup_not_configured says that
// an applied home has no backup. The others say that this server is not one that
// makes a backup of its own: no home is installed (any more), its kit core owns
// no backup source, or it is the Cloud server of a Modern Homelab. Every other reason
// (an unreadable workspace or runtime, a failed read) tells nothing either way.
const (
	reasonBackupNotConfigured = "backup_not_configured"
	reasonStackNotApplied     = "stack_not_applied"
	reasonBackupSourceAbsent  = "backup_source_unavailable"
	reasonModernCloudNoBackup = "modern_cloud_backup_not_available"
)

// Episode states of the drive copy; they select its text.
const (
	driveCopyStateDisconnected = "disconnected"
	driveCopyStateOutdated     = "outdated"
)

// backupBlockedAlertAfter gives a server one daily backup to fetch the StackKits
// command that reads its home, or to set its schedule up, before the owner is
// told.
const backupBlockedAlertAfter = 24 * time.Hour

func controlKey(id string) string { return "control:" + id }

// FindingRecord is one entry of the findings ledger. An episode is opened when
// a fact is first observed wrong and closed when it is observed right again:
// one finding, at most one alert, at most one resolution.
type FindingRecord struct {
	ID             string
	TenantID       string
	WorkerID       string
	ServerID       string
	OwnerSubjectID string
	DisplayName    string
	Key            string
	Scope          string
	Severity       string
	State          string
	Expected       string
	Observed       string
	ReasonCode     string
	Capability     string
	OpenedAt       time.Time
	LastSeenAt     time.Time
	// AlertDueAt is when the owner is told; later than OpenedAt for a control
	// that unattended upgrades or a reboot are given time to clear.
	AlertDueAt time.Time
	AlertedAt  *time.Time
	ResolvedAt *time.Time
}

// Desired is a wrong fact observed now.
type Desired struct {
	Key        string
	Severity   string
	State      string
	Expected   string
	Observed   string
	ReasonCode string
	Capability string
	AlertAfter time.Duration
}

// Reconciliation is one scope's observation: the facts that are wrong, and the
// keys that were positively observed right and so may be closed. A dropped key
// no longer applies: its episode closes without a resolution notice, because
// nothing became right. A key in none of the sets was not observed and stays.
type Reconciliation struct {
	Scope   string
	Desired map[string]Desired
	Clear   map[string]bool
	Drop    map[string]bool
}

func newReconciliation(scope string) Reconciliation {
	return Reconciliation{Scope: scope, Desired: map[string]Desired{}, Clear: map[string]bool{}, Drop: map[string]bool{}}
}

// Empty reports whether the observation says nothing either way.
func (r Reconciliation) Empty() bool {
	return len(r.Desired) == 0 && len(r.Clear) == 0 && len(r.Drop) == 0
}

// SecurityReconciliation derives the control findings of fresh evidence. Stale
// evidence decides nothing: an old drift stays open until a fresh observation
// says it is gone, and an old pass cannot close anything.
func (p Policy) SecurityReconciliation(evidence *Evidence, now time.Time) Reconciliation {
	r := newReconciliation(ScopeSecurity)
	if evidence == nil || !now.Before(evidence.ExpiresAt) {
		return r
	}
	for _, control := range evidence.Controls {
		key := controlKey(control.ID)
		switch control.State {
		case StateDrifted:
			after := time.Duration(0)
			switch control.ID {
			case ControlPendingSecurity:
				after = p.PendingSecurityAlertAfter
			case ControlRebootRequired:
				after = p.RebootAlertAfter
			}
			r.Desired[key] = Desired{
				Key: key, Severity: Severity(control.ID, StateDrifted), State: string(StateDrifted),
				Expected: control.Expected, Observed: control.Observed, ReasonCode: control.ReasonCode,
				Capability: control.Remediation.Capability, AlertAfter: after,
			}
		case StateCompliant, StateException:
			r.Clear[key] = true
		}
	}
	return r
}

// RecoveryReconciliation derives the backup findings. A backup is part of every
// homelab (D-2026-12-21-17), so an applied home without any backup receipt is a
// finding of its own (reconcileMissingBackup); a server that only is connected,
// or whose state cannot be told apart from that, raises nothing. An unverified
// receipt is never read as stale. A failed observation
// carries the last receipts (MergeBackup), so a repository that stays unreadable
// turns stale when its last receipt passes the bound, measured from that
// receipt; it never clears a finding. A server that refuses its own description
// makes no backup at all, with or without an earlier receipt, so that is a
// finding of its own until the backup answers again. The same finding says that
// a server makes no new backup because its schedule could not be set up again.
func (p Policy) RecoveryReconciliation(record BackupRecord, now time.Time) Reconciliation {
	r := newReconciliation(ScopeRecovery)
	observed := record.Status == ObservationObserved
	if !observed && record.Status != ObservationFailed && record.Status != ObservationUnavailable {
		return r
	}
	if !observed && record.ReasonCode == reasonStackNotApplied {
		// No home, so nothing to back up: every backup finding ends silently.
		for _, key := range []string{keyBackupMissing, keyBackupStale, keyBackupBlocked, keyBackupDrive, keyDrillStale} {
			r.Drop[key] = true
		}
		return r
	}
	if observed {
		r.Clear[keyBackupBlocked] = true
	} else if record.ReasonCode == stackkitcommand.BackupConfigurationStale {
		// The server takes no backup by itself, and the Guard could not set that up
		// again. An old snapshot is the stale finding, so this one speaks only for a
		// server without any.
		if state, _, _ := receiptState(record.SnapshotState, record.LastSnapshotAt, now, p.BackupMaxAge, BackupFresh, BackupStale); state == RecoveryUnknown {
			r.Desired[keyBackupBlocked] = Desired{
				Key: keyBackupBlocked, Severity: "high", State: "blocked", Expected: "the server backs itself up",
				Observed: "no backup runs by itself and setting it up again failed", ReasonCode: record.ReasonCode,
				Capability: RemediationManual, AlertAfter: backupBlockedAlertAfter,
			}
		}
	} else if stackkitcommand.BackupBlockedByDescription(record.ReasonCode) {
		r.Desired[keyBackupBlocked] = Desired{
			Key: keyBackupBlocked, Severity: "high", State: "blocked", Expected: "the server can be backed up",
			Observed: "no backup runs because StackKits cannot read the description of this home", ReasonCode: record.ReasonCode,
			Capability: RemediationManual, AlertAfter: backupBlockedAlertAfter,
		}
	}
	reconcileMissingBackup(&r, record, observed, p.NoBackupAlertAfter)
	if observed {
		p.reconcileDriveCopy(&r, record.DriveCopy, now)
	}
	for _, fact := range []struct {
		key, state, expectedPrefix string
		at                         *time.Time
		max                        time.Duration
		ok, stale, severity        string
		alertAfter                 time.Duration
	}{
		{keyBackupStale, record.SnapshotState, "snapshot receipt newer than ", record.LastSnapshotAt, p.BackupMaxAge, BackupFresh, BackupStale, "medium", 0},
		{keyDrillStale, record.RestoreState, "verified restore receipt newer than ", record.LastRestoreAt, p.RestoreDrillMaxAge, DrillVerified, DrillStale, "low", p.RestoreDrillAlertAfter},
	} {
		state, _, at := receiptState(fact.state, fact.at, now, fact.max, fact.ok, fact.stale)
		switch state {
		case fact.ok:
			// Only a repository that was just read proves the receipt current; a
			// failed observation carries an old one that can only age out.
			if observed {
				r.Clear[fact.key] = true
			}
		case fact.stale:
			r.Desired[fact.key] = Desired{
				Key: fact.key, Severity: fact.severity, State: fact.stale, Expected: fact.expectedPrefix + isoDuration(fact.max),
				Observed: "last receipt " + at.UTC().Format(time.RFC3339), Capability: RemediationManual, AlertAfter: fact.alertAfter,
			}
		}
	}
	return r
}

// reconcileMissingBackup judges whether an applied home has any backup. A
// recorded receipt, carried over or just read, proves that it had one; its age
// is the stale finding's business.
func reconcileMissingBackup(r *Reconciliation, record BackupRecord, observed bool, alertAfter time.Duration) {
	recorded := record.SnapshotState == "recorded" && record.LastSnapshotAt != nil
	missing := func(reason string) {
		r.Desired[keyBackupMissing] = Desired{
			Key: keyBackupMissing, Severity: "high", State: "missing", Expected: "a backup of this home",
			Observed: "no authenticated snapshot receipt", ReasonCode: reason, Capability: RemediationManual, AlertAfter: alertAfter,
		}
	}
	switch {
	case observed && (recorded || record.SnapshotState == "clock-skew"):
		// A receipt from the future is one as well.
		r.Clear[keyBackupMissing] = true
	case observed:
		// StackKits answers a read only for an applied home. Receipts it cannot
		// read count as none: the next backup leaves a readable one.
		if record.SnapshotState == "unverified" {
			missing("")
		}
	case recorded:
	case record.ReasonCode == reasonBackupNotConfigured:
		missing(record.ReasonCode)
	case record.ReasonCode == reasonBackupSourceAbsent, record.ReasonCode == reasonModernCloudNoBackup:
		r.Drop[keyBackupMissing], r.Drop[keyBackupDrive] = true, true
	}
}

// reconcileDriveCopy judges the second copy on the backup drive by the age of
// the last completed copy, connected or not: a drive kept elsewhere between
// copies is normal. A report without the field (an older Guard or StackKits), a
// copy that is being written and a copy dated in the future decide nothing.
func (p Policy) reconcileDriveCopy(r *Reconciliation, status *DriveCopy, now time.Time) {
	if status == nil || status.Running {
		return
	}
	if status.State == DriveCopyNotSelected {
		r.Drop[keyBackupDrive] = true
		return
	}
	last := status.LastCopyAt
	if last != nil && last.After(now.Add(maxClockSkew)) {
		return
	}
	if last != nil && now.Sub(*last) <= p.DriveCopyMaxAge {
		r.Clear[keyBackupDrive] = true
		return
	}
	want := Desired{
		Key: keyBackupDrive, Severity: "medium", State: driveCopyStateDisconnected,
		Expected: "a drive copy newer than " + isoDuration(p.DriveCopyMaxAge), Capability: RemediationManual,
	}
	if status.Connected {
		want.State = driveCopyStateOutdated
	}
	if last == nil {
		// No copy yet: nobody knows since when, so the episode itself ages.
		want.Observed, want.AlertAfter = "no copy yet", p.DriveCopyMaxAge
	} else {
		want.Observed = "last copy " + last.UTC().Format(time.RFC3339)
	}
	r.Desired[keyBackupDrive] = want
}

// GuardObservation is what the heartbeat reports about the Guard itself.
type GuardObservation struct {
	Mode          string
	UpdateState   string
	UpdateVersion string
	UpdateReason  string
	DenyMutations bool
	// NeedsOperator is true when an unresolved outcome has waited past the
	// reconciliation policy and only an operator can release it.
	NeedsOperator bool
}

// GuardReconciliation derives the findings about the Guard's own update and
// operation state.
func GuardReconciliation(obs GuardObservation) Reconciliation {
	r := newReconciliation(ScopeGuard)
	flag := func(key string, wrong bool, d Desired) {
		if wrong {
			d.Key = key
			r.Desired[key] = d
		} else {
			r.Clear[key] = true
		}
	}
	flag(keyUpdateRolledBack, obs.UpdateState == "update_rolled_back", Desired{
		Severity: "high", State: "rolled_back", Expected: "the admitted Guard release runs",
		Observed: "update to " + firstNonEmpty(obs.UpdateVersion, "a new release") + " was rolled back", ReasonCode: boundedToken(obs.UpdateReason), Capability: RemediationManual,
	})
	flag(keyRecoveryNeeded, obs.UpdateState == "recovery-needed" || obs.DenyMutations, Desired{
		Severity: "critical", State: "recovery_needed", Expected: "an admissible Guard release runs",
		Observed: "no admissible Guard remains; host changes are refused", ReasonCode: boundedToken(obs.UpdateReason), Capability: RemediationManual,
	})
	flag(keyOutcomeNeedsOpRaw, obs.NeedsOperator, Desired{
		Severity: "high", State: "needs_operator", Expected: "every host operation has a known outcome",
		Observed: "an operation's outcome is unknown and needs an operator", Capability: RemediationManual,
	})
	return r
}

func boundedToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if reasonToken.MatchString(value) {
		return value
	}
	return ""
}

// plan is the ledger change a reconciliation implies.
type plan struct {
	open   []FindingRecord
	update []FindingRecord
	close  []FindingRecord
	alerts []AlertEvent
}

// planReconciliation applies one observation to the open findings of a scope.
// idFor supplies the identity of a new episode. It is pure: stores persist what
// it returns and emit its alerts in the same transaction.
func planReconciliation(rec Reconciliation, open []FindingRecord, ident Identity, name string, now time.Time, idFor func() string) plan {
	var out plan
	openByKey := map[string]FindingRecord{}
	for _, record := range open {
		if record.ResolvedAt == nil {
			openByKey[record.Key] = record
		}
	}
	for key, want := range rec.Desired {
		current, exists := openByKey[key]
		if !exists {
			current = FindingRecord{
				ID: idFor(), TenantID: ident.TenantID, WorkerID: ident.WorkerID, Key: key, Scope: rec.Scope, OpenedAt: now,
			}
			current.AlertDueAt = now.Add(want.AlertAfter)
		}
		current.ServerID, current.OwnerSubjectID, current.DisplayName = ident.ServerID, ident.OwnerSubjectID, name
		current.Severity, current.State, current.Expected, current.Observed = want.Severity, want.State, want.Expected, want.Observed
		current.ReasonCode, current.Capability, current.LastSeenAt = want.ReasonCode, want.Capability, now
		if current.AlertedAt == nil && !now.Before(current.AlertDueAt) {
			at := now
			current.AlertedAt = &at
			out.alerts = append(out.alerts, alertFor(current, false, now))
		}
		if exists {
			out.update = append(out.update, current)
		} else {
			out.open = append(out.open, current)
		}
		delete(openByKey, key)
	}
	for key, current := range openByKey {
		if !rec.Clear[key] && !rec.Drop[key] {
			continue
		}
		at := now
		current.ResolvedAt = &at
		out.close = append(out.close, current)
		if current.AlertedAt != nil && rec.Clear[key] {
			out.alerts = append(out.alerts, alertFor(current, true, now))
		}
	}
	return out
}

// AlertEvent is one notification the ledger asks for: the opening of a finding
// or, once, its resolution.
type AlertEvent struct {
	Resolved       bool
	FindingID      string
	TenantID       string
	WorkerID       string
	ServerID       string
	OwnerSubjectID string
	DisplayName    string
	Key            string
	EventKey       string
	Severity       string
	ReasonCode     string
	Subject        string
	Body           string
	// MessageID and Params name the catalog text of a plain-language notice.
	// MessageID is empty for an English-only notice and when the server name a
	// catalog title needs is unknown.
	MessageID string
	Params    map[string]string
	// State, Expected and Observed are the technical detail; they never stand
	// in a plain-language title or text.
	State      string
	Expected   string
	Observed   string
	OccurredAt time.Time
}

// AlertSink records an alert inside the transaction that changed the ledger, so
// the finding and its notification commit or fail together. A nil transaction
// is the in-memory store.
type AlertSink interface {
	EnqueueAlert(ctx context.Context, tx *sql.Tx, event AlertEvent) error
}

func alertFor(record FindingRecord, resolved bool, now time.Time) AlertEvent {
	eventKey, subject, body := alertCopy(record)
	if resolved {
		subject = "Resolved: " + subject
		body = "This finding is no longer observed. " + body
	}
	event := AlertEvent{
		Resolved: resolved, FindingID: record.ID, TenantID: record.TenantID, WorkerID: record.WorkerID,
		ServerID: record.ServerID, OwnerSubjectID: record.OwnerSubjectID, DisplayName: record.DisplayName,
		Key: record.Key, EventKey: eventKey, Severity: record.Severity, ReasonCode: record.ReasonCode,
		Subject: subject, Body: body, OccurredAt: now.UTC(),
		State: record.State, Expected: record.Expected, Observed: record.Observed,
	}
	return event.Named(record.DisplayName)
}

// alertCopy names the event and describes it in English; the stable event key,
// control and reason code let a client localize it. The backup notices get
// their title and text from Named instead.
func alertCopy(record FindingRecord) (eventKey, subject, body string) {
	where := firstNonEmpty(record.DisplayName, "your server")
	detail := fmt.Sprintf("Expected %s; observed %s.", record.Expected, record.Observed)
	if event, ok := backupEventKeys[record.Key]; ok {
		return event, "", ""
	}
	switch record.Key {
	case controlKey(ControlSSHPassword):
		return "guard.ssh_password_auth_enabled", "SSH password login is enabled on " + where, detail
	case controlKey(ControlFirewall):
		return "guard.firewall_not_enforced", "The firewall on " + where + " is disabled or permissive", detail
	case controlKey(ControlPendingSecurity):
		return "guard.security_updates_pending", "Security updates are overdue on " + where, detail
	case controlKey(ControlRebootRequired):
		return "guard.reboot_pending", where + " has needed a reboot for too long", detail
	case controlKey(ControlCertificateExpiry):
		return "guard.certificate_expiring", "A certificate on " + where + " is expiring", detail
	case keyUpdateRolledBack:
		return "guard.update_rolled_back", "A kombify Guard update was rolled back on " + where, detail
	case keyRecoveryNeeded:
		return "guard.recovery_needed", "kombify Guard on " + where + " needs recovery", detail
	case keyOutcomeNeedsOpRaw:
		return "guard.outcome_needs_operator", "An operation on " + where + " needs an operator", detail
	case FindingKeyCryptoMining:
		return "guard.abuse_crypto_mining", "Suspected crypto-mining activity detected on " + where, detail
	case FindingKeyPortScan:
		return "guard.abuse_port_scan", "Outbound port scanning or attack traffic detected on " + where, detail
	}
	control := strings.TrimPrefix(record.Key, "control:")
	return "guard.security_drift", "The security baseline drifted on " + where + ": " + control, detail
}
