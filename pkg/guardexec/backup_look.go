package guardexec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// applySettles is how long after an Apply the backup is looked at each time:
	// the control plane admits only a look from after it verified that Apply.
	applySettles = time.Hour
	// maxHealthySnapshotAge is the age of the newest snapshot from which the
	// backup is looked at again each time.
	maxHealthySnapshotAge = 36 * time.Hour
	maxBackupLookBytes    = 8 << 20
)

// backupLook is the last healthy answer about the backup and the mark of the
// home it was read from.
type backupLook struct {
	At     time.Time   `json:"at"`
	Home   string      `json:"home"`
	Answer Observation `json:"answer"`
}

// BackupStatus observes the local backup repository, see lookAtBackup. A
// question that may be answered with what is known gets the last healthy answer
// again while the home looks as it did then and the program of its backup is
// there. Every backup, copy, restore and Apply changes the records of the home,
// so the next question after it looks.
// An answer that is not healthy is never kept.
func (o *Observer) BackupStatus(ctx context.Context, params BackupStatusParams) (answer Observation, err error) {
	// Looked at each time and never kept with an answer.
	watch := o.repairNetworkWatch(ctx, agentpkg.HostSecurityWorkspace())
	defer func() { answer.NetworkWatch = watch }()
	mark, applied := o.homeMark()
	if params.Known && mark != "" && !backupProgramGone(agentpkg.HostSecurityWorkspace()) && agentpkg.ObserveStackKitHome(ctx).State != nodehome.StateNone {
		if look, ok := o.keptBackupLook(); ok && look.Home == mark && look.holds(time.Now()) {
			return look.Answer, nil
		}
	}
	observation, scheduled, err := o.lookAtBackup(ctx)
	look := backupLook{At: time.Now(), Home: mark, Answer: observation}
	// A backup that ran meanwhile may not be in the answer.
	after, _ := o.homeMark()
	if err != nil || !scheduled || mark == "" || after != mark || look.At.Sub(applied) < applySettles || !look.holds(look.At) {
		look = backupLook{}
	}
	o.keepBackupLook(look)
	return observation, err
}

// holds reports whether the answer still says that all is well: a ready
// repository with a recent snapshot, no warning, and a second copy that is
// there or that the owner did not choose.
func (l backupLook) holds(now time.Time) bool {
	if since := now.Sub(l.At); since < 0 || since >= guardposture.BackupLookMaxAge || !l.Answer.Supported || l.Answer.ExitCode != 0 || l.Answer.BackupSetupFailed || l.Answer.BackupRunFailed {
		return false
	}
	var status struct {
		Status string `json:"status"`
		Data   struct {
			Ready           bool      `json:"ready"`
			Warning         *struct{} `json:"warning"`
			AppliedPlanHash string    `json:"appliedPlanHash"`
			History         struct {
				Snapshot struct {
					State      string    `json:"state"`
					RecordedAt time.Time `json:"recordedAt"`
				} `json:"snapshot"`
			} `json:"history"`
		} `json:"data"`
	}
	var drive struct {
		Status string                      `json:"status"`
		Data   stackkitcommand.DriveStatus `json:"data"`
	}
	if json.Unmarshal(l.Answer.Stdout, &status) != nil || json.Unmarshal(l.Answer.DriveStatus, &drive) != nil ||
		status.Status != "success" || drive.Status != "success" {
		return false
	}
	backup, copied := status.Data, drive.Data
	age := now.Sub(backup.History.Snapshot.RecordedAt)
	if !backup.Ready || backup.Warning != nil || backup.AppliedPlanHash != "" || backup.History.Snapshot.State != "recorded" ||
		age < 0 || age > maxHealthySnapshotAge {
		return false
	}
	switch copied.State {
	case "not-selected":
		return true
	case "current", "not-connected":
		// Many keep the drive elsewhere between two copies.
		return copied.Drive != nil && copied.Drive.LastCopy != nil && copied.Drive.LastError == "" && !copied.Running
	}
	return false
}

// homeMark identifies the state of the home by the names, sizes and times of
// the records StackKits keeps in it and of the Guard's operations executable,
// which the home names (refreshOperationsDigest), and by the StackKits that would
// answer. It reads none of them and is empty without a home. The second result is when the
// last Apply was recorded.
func (o *Observer) homeMark() (string, time.Time) {
	workspace := agentpkg.HostSecurityWorkspace()
	if workspace == "" {
		return "", time.Time{}
	}
	access := filepath.Join(workspace, nodehome.AccessManifest)
	records := []string{
		nodehome.AccessManifest, nodehome.ResolvedPlan,
		nodehome.AddressBoundSpecPath, nodehome.CanonicalSpecPath, nodehome.SpecPath,
	}
	for i, name := range records {
		records[i] = filepath.Join(workspace, name)
	}
	if operations := o.stackKit.OperationsPath(); operations != "" {
		records = append(records, operations)
	}
	// backups, backup-drive, backup-photos and backup-offsite. Lock files next
	// to the records change with each read.
	for _, pattern := range []string{".stackkit/backup*/*.json", ".stackkit/backup*/*/*.json"} {
		found, err := filepath.Glob(filepath.Join(workspace, pattern))
		if err != nil {
			return "", time.Time{}
		}
		records = append(records, found...)
	}
	slices.Sort(records)
	var applied time.Time
	mark := sha256.New()
	_, _ = fmt.Fprintf(mark, "%q\n", o.stackKit.PinnedBinarySHA256())
	for _, name := range records {
		info, err := os.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", time.Time{}
		}
		if name == access {
			applied = info.ModTime()
		}
		_, _ = fmt.Fprintf(mark, "%q %d %d\n", name, info.Size(), info.ModTime().UnixNano())
	}
	return fmt.Sprintf("%x", mark.Sum(nil)), applied
}

func (o *Observer) keptBackupLook() (backupLook, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.lookFile == "" {
		return o.look, o.look.Home != ""
	}
	var kept backupLook
	raw, err := readBounded(o.lookFile, maxBackupLookBytes)
	return kept, err == nil && json.Unmarshal(raw, &kept) == nil && kept.Home != ""
}

// keepBackupLook stores the answer for the next question; an empty one removes
// what was kept.
func (o *Observer) keepBackupLook(look backupLook) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.look = look
	if o.lookFile == "" {
		return
	}
	var err error
	if look.Home != "" {
		err = writeJSONAtomic(o.lookFile, look, 0o600)
	}
	if look.Home == "" || err != nil {
		if removeErr := os.Remove(o.lookFile); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	if err != nil {
		slog.Warn("backup_look_not_kept", "error", err.Error())
	}
}
