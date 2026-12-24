package stackkitcommand

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// AttachedBackupTargetUnsupported is how StackKits v0.69.11 and older refuse a
// store that is delivered with a copyPolicy. The server says itself whether it
// can take one, so no release number has to be known here.
const AttachedBackupTargetUnsupported = "backup target input is invalid JSON"

const (
	RemoteCopyRunning   = "running"
	RemoteCopySucceeded = "succeeded"
	RemoteCopyFailed    = "failed"

	// RecoveryKeyMissing says that a copy only its own server can open has no
	// key next to it: nobody could open it once that server is gone.
	RecoveryKeyMissing    = "missing"
	RecoveryKeyConfigured = "configured"

	// RemoteCopyOtherKey is StackKits' reason code of a store this server cannot
	// open: the key it makes for that store is not the one the store was set up
	// with. Nothing in the store was changed.
	RemoteCopyOtherKey = "backup_offsite_store_other_key"
)

// RemoteCopy is what a server reports about the newest copy in the store
// attached to it. Time is when the copied backup was taken.
type RemoteCopy struct {
	State       string            `json:"state"`
	Time        time.Time         `json:"time"`
	Bytes       int64             `json:"bytes"`
	Reason      string            `json:"reason"`
	Warning     string            `json:"warning"`
	RecoveryKey string            `json:"recoveryKey"`
	Photos      []RemotePhotoCopy `json:"photos"`
	// HomeRecordAt is the newest finished copy in the store that also holds the
	// settings and keys of the server. Only from such a copy can a lost server
	// be built again; it is zero on releases that do not write one.
	HomeRecordAt time.Time `json:"homeRecordAt"`
	// Bucket is the store all of this was read from, empty on older releases.
	Bucket string `json:"bucket"`
	// OperationID is the backup run the copy belongs to. Only a status names it.
	OperationID string `json:"operationId"`
}

// StillWriting reports that the server has not finished: the copy itself or the
// photo libraries that follow it.
func (c RemoteCopy) StillWriting() bool {
	if c.State == RemoteCopyRunning {
		return true
	}
	for _, photos := range c.Photos {
		if photos.State == RemoteCopyRunning {
			return true
		}
	}
	return false
}

// RemotePhotoCopy is the newest copy of one photo library.
type RemotePhotoCopy struct {
	App       string    `json:"app"`
	Component string    `json:"component"`
	State     string    `json:"state"`
	Time      time.Time `json:"time,omitzero"`
	Bytes     int64     `json:"bytes,omitempty"`
}

// ParseRemoteCopy reads the remote copy from a successful `stackkit backup
// run` or `stackkit backup status`. attached is false on a server without an
// attached store; a store without a copy yet has an empty State.
func ParseRemoteCopy(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (outcome RemoteCopy, attached bool, err error) {
	reported, err := reportedRemoteCopy(command, result)
	if err != nil || reported == nil {
		return RemoteCopy{}, false, err
	}
	outcome = *reported
	switch outcome.State {
	case "", RemoteCopyRunning, RemoteCopyFailed:
	case RemoteCopySucceeded:
		if outcome.Time.IsZero() || outcome.Bytes < 0 {
			return RemoteCopy{}, true, errors.New("StackKit remote copy names no copied backup")
		}
	default:
		return RemoteCopy{}, true, fmt.Errorf("StackKit remote copy state %q is unknown", outcome.State)
	}
	return outcome, true, nil
}

// reportedRemoteCopy is the copy a bound backup result names, or nil when the
// server has no attached store.
func reportedRemoteCopy(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (*RemoteCopy, error) {
	if command == nil || result == nil || !result.Success || result.CommandId != command.CommandId ||
		(command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS) {
		return nil, errors.New("bound successful StackKit backup result is required")
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			Offsite *RemoteCopy `json:"offsite"`
		} `json:"data"`
	}
	if len(result.CommandResultJson) == 0 || len(result.CommandResultJson) > maxResultBytes || json.Unmarshal(result.CommandResultJson, &envelope) != nil ||
		envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != commandResultStatusSuccess {
		return nil, errors.New("StackKit remote copy evidence is invalid")
	}
	return envelope.Data.Offsite, nil
}
