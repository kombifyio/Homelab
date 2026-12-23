package controlplane

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// remoteCopyExistsSQL is true for a schedule sch whose home has a finished
// copy in a store that still holds it. While the key of the copies changes
// hands, that is the store under the former key (backupstore.KeyChange).
const remoteCopyExistsSQL = `(sch.last_copy_at IS NOT NULL AND (EXISTS (
	SELECT 1 FROM stack_backup_stores b
	WHERE b.tenant_id = sch.tenant_id AND b.stack_id = sch.stack_id AND b.node_ref = sch.node_ref AND (b.token_revoked_at IS NULL OR b.wipe_after IS NULL) AND b.wiped_at IS NULL)
	OR EXISTS (SELECT 1 FROM stack_home_restores r
	WHERE r.tenant_id = sch.tenant_id AND r.stack_id = sch.stack_id AND r.node_ref = sch.node_ref AND r.old_server_id = '' AND r.restored_at IS NULL AND r.store_wiped_at IS NULL)))`

const remoteCopyColumns = `sch.copy_state, COALESCE(` + remoteCopyExistsSQL + `, false), sch.include_photos, sch.server_key,
	sch.first_copy_at, sch.last_copy_at, sch.last_copy_bytes, sch.copy_running_since, sch.copy_failed_at, sch.copy_error,
	sch.kept_until, sch.copy_photos, sch.recovery_key, sch.home_record_at`

// modernCloudHostname is the host name the Cloud member of a Modern Homelab
// enrolls under: the node its host name spells (the rule dispatch uses).
const modernCloudHostname = "cloud-edge"

// serverStoreNodeRef is the backup store node_ref of the server a worker
// host name belongs to: its own node for a Modern Homelab (home-main,
// cloud-edge), the empty one for every other kit's one server. A Modern server whose
// host name spells no node matches no store row.
func serverStoreNodeRef(kit, hostname string) string {
	if !strings.EqualFold(strings.TrimSpace(kit), "modern-homelab") {
		return ""
	}
	switch strings.TrimSpace(hostname) {
	case "home-main", modernCloudHostname:
		return strings.TrimSpace(hostname)
	}
	return ""
}

// remoteCopyRow scans remoteCopyColumns of a left-joined schedule.
type remoteCopyRow struct {
	state, copyError, recoveryKey         sql.NullString
	hasCopy                               bool
	photos, serverKey                     sql.NullBool
	first, last, running, failed, keptTil sql.NullTime
	homeRecord                            sql.NullTime
	bytes                                 sql.NullInt64
	photoCopies                           []byte
}

func (r *remoteCopyRow) columns() []any {
	return []any{&r.state, &r.hasCopy, &r.photos, &r.serverKey, &r.first, &r.last, &r.bytes, &r.running, &r.failed, &r.copyError,
		&r.keptTil, &r.photoCopies, &r.recoveryKey, &r.homeRecord}
}

func (r *remoteCopyRow) fact(cadence string, nextDue sql.NullTime) (*RemoteCopyFact, error) {
	fact := &RemoteCopyFact{OwnHardware: r.serverKey.Bool}
	switch r.state.String {
	case "none":
		fact.State = RemoteCopyNotIncluded
		return fact, nil
	case "included":
		switch {
		case r.hasCopy:
			fact.State = RemoteCopyPresent
		case r.running.Valid:
			fact.State = RemoteCopyRunning
		default:
			fact.State = RemoteCopyPending
		}
		fact.Cadence, fact.Photos, fact.NextCopyAt = cadence, r.photos.Bool, nullTimePointer(nextDue)
		fact.WaitingForUpdate = r.copyError.String == "waiting_for_release"
		if r.failed.Valid && !r.running.Valid {
			fact.FailedAt, fact.FailureReason = nullTimePointer(r.failed), RemoteCopyFailureOther
			if r.copyError.String == RemoteCopyFailureUnreachable {
				fact.FailureReason = RemoteCopyFailureUnreachable
			}
		}
	case "paused":
		fact.State = RemoteCopyPaused
	case "ended":
		if !r.hasCopy {
			fact.State = RemoteCopyNotIncluded
			return fact, nil
		}
		fact.State, fact.KeptUntil = RemoteCopyEnding, nullTimePointer(r.keptTil)
	default:
		return nil, nil
	}
	if !r.hasCopy {
		return fact, nil
	}
	fact.FirstCopyAt, fact.LastCopyAt, fact.HomeRecordAt = nullTimePointer(r.first), nullTimePointer(r.last), nullTimePointer(r.homeRecord)
	if r.bytes.Valid {
		fact.SizeBytes = &r.bytes.Int64
	}
	fact.RecoveryKeyMissing = r.serverKey.Bool && r.recoveryKey.String == "missing"
	var err error
	fact.PhotoCopies, err = r.photoFacts()
	return fact, err
}

func (r *remoteCopyRow) photoFacts() ([]RemotePhotoCopyFact, error) {
	var libraries []struct {
		App       string    `json:"app"`
		Component string    `json:"component"`
		State     string    `json:"state"`
		Time      time.Time `json:"time"`
		Bytes     int64     `json:"bytes"`
	}
	if err := json.Unmarshal(r.photoCopies, &libraries); err != nil {
		return nil, fmt.Errorf("decode remote photo copies: %w", err)
	}
	facts := make([]RemotePhotoCopyFact, 0, len(libraries))
	for _, library := range libraries {
		facts = append(facts, RemotePhotoCopyFact{App: library.App, Component: library.Component, State: library.State,
			LastCopyAt: nullTimePointer(sql.NullTime{Time: library.Time, Valid: !library.Time.IsZero()}), SizeBytes: library.Bytes})
	}
	return facts, nil
}
