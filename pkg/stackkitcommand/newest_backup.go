package stackkitcommand

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// MinRestoreTestRelease is the first StackKits release a repeated restore test
// can run on: it says how much a test writes, ends its own unfinished test and
// tests both servers of a Modern Homelab.
const MinRestoreTestRelease = "v0.70.8"

// NewestBackup is the newest authenticated backup of a server, as its own
// `stackkit backup status` names it.
type NewestBackup struct {
	// AnchorID names the backup a restore test reads.
	AnchorID   string
	RecordedAt time.Time
	// RestoredBytes is how much a restore of this backup writes, nil when the
	// server does not say. It is never estimated.
	RestoredBytes *int64
}

// ErrNoCurrentBackup: the server has no authenticated backup of the setup it
// runs now, so there is nothing a restore test could prove. The next nightly
// backup changes that.
var ErrNoCurrentBackup = errors.New("the server has no backup of its present setup yet")

// ParseNewestBackup reads the newest backup from the node's successful backup
// status. A backup of an earlier setup does not count: a test would miss what
// was added since and report a good backup as broken.
func ParseNewestBackup(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (NewestBackup, error) {
	status, err := ParseBackupStatusEvidence(command, result)
	if err != nil {
		return NewestBackup{}, err
	}
	var envelope struct {
		Data struct {
			History struct {
				Snapshot struct {
					EvidenceID  string     `json:"evidenceId"`
					CurrentPlan bool       `json:"currentPlan"`
					RecordedAt  *time.Time `json:"recordedAt"`
				} `json:"snapshot"`
				RestoreSize *struct {
					Bytes      int64  `json:"bytes"`
					EvidenceID string `json:"evidenceId"`
				} `json:"restoreSize"`
			} `json:"history"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return NewestBackup{}, err
	}
	newest := envelope.Data.History.Snapshot
	if !status.RepositoryReady || status.Snapshot != "recorded" || !newest.CurrentPlan || newest.RecordedAt == nil || !specHashPattern.MatchString(newest.EvidenceID) {
		return NewestBackup{}, ErrNoCurrentBackup
	}
	backup := NewestBackup{AnchorID: newest.EvidenceID, RecordedAt: newest.RecordedAt.UTC()}
	if size := envelope.Data.History.RestoreSize; size != nil && size.EvidenceID == newest.EvidenceID && size.Bytes >= 0 {
		backup.RestoredBytes = &size.Bytes
	}
	return backup, nil
}
