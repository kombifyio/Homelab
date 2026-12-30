package controlplane

import (
	"encoding/json"
	"fmt"
	"time"
)

// rolledBackSetupKey holds, beside the stored StackSpec, the rollback after
// which that StackSpec still names what the rollback undid.
const rolledBackSetupKey = "rolled_back_setup"

// ErrRolledBackSetupUndecided refuses whatever would bring the stored StackSpec
// to a server while a rollback took the server back and the StackSpec did not
// go back with it. It is a conflict: the owner confirms the stored setup, or a
// repeated rollback takes it back too.
var ErrRolledBackSetupUndecided = fmt.Errorf("%w: a rollback undid a change that the saved setup still contains, and the owner has not confirmed it", ErrConflict)

// RolledBackSetup is a verified rollback that kept the stored StackSpec. While
// it is recorded, nothing applies that StackSpec.
type RolledBackSetup struct {
	JobID string `json:"job_id,omitempty"`
	// AgentID is the agent of the server that went back.
	AgentID string `json:"agent_id,omitempty"`
	// RollbackTargetRef is the change set the rollback undid, or the recorded
	// state it went back to.
	RollbackTargetRef string `json:"rollback_target_ref,omitempty"`
	// Reason is why the StackSpec was kept (jobs.SavedSetup*).
	Reason string `json:"reason_code"`
	// KeptSpecSHA256 is the StackSpec that was kept. A new address may be saved
	// in it since; the owner confirms the one stored now.
	KeptSpecSHA256 string    `json:"kept_spec_sha256"`
	RolledBackAt   time.Time `json:"rolled_back_at"`
}

// RolledBackSetupWrite records a rollback that kept the StackSpec; without a
// Record it removes the one there.
type RolledBackSetupWrite struct {
	Record *RolledBackSetup
}

// RolledBackSetupOf returns the rollback the owner still has to decide about,
// nil when there is none.
func RolledBackSetupOf(config map[string]any) (*RolledBackSetup, error) {
	if config[rolledBackSetupKey] == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(config[rolledBackSetupKey])
	if err != nil {
		return nil, err
	}
	var record RolledBackSetup
	if err := json.Unmarshal(encoded, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

// RequireDecidedRollback refuses to apply the stored StackSpec while the owner
// has not confirmed it after a rollback. A record that cannot be read refuses
// too.
func RequireDecidedRollback(config map[string]any) error {
	if record, err := RolledBackSetupOf(config); err != nil || record != nil {
		return ErrRolledBackSetupUndecided
	}
	return nil
}

// StoredSpecDigest names the StackSpec a stack config holds, as the owner
// confirms it.
func StoredSpecDigest(config map[string]any) (string, error) {
	encoded, err := json.Marshal(config["stack_spec_v2"])
	if err != nil {
		return "", err
	}
	return CommittedStackSpecDigest(encoded)
}

// keepRolledBackSetup is the only writer of the record, inside the config
// compare-and-swap. Every other write keeps it, whatever config it carries, and
// may change the StackSpec: a new address is saved while nothing applies it.
func keepRolledBackSetup(stored, config map[string]any, write *RolledBackSetupWrite) (map[string]any, error) {
	delete(config, rolledBackSetupKey)
	if write == nil {
		if record := stored[rolledBackSetupKey]; record != nil {
			config[rolledBackSetupKey] = record
		}
		return config, nil
	}
	if write.Record == nil {
		return config, nil
	}
	encoded, err := json.Marshal(write.Record)
	if err != nil {
		return nil, err
	}
	var document map[string]any
	if err := json.Unmarshal(encoded, &document); err != nil {
		return nil, err
	}
	config[rolledBackSetupKey] = document
	return config, nil
}
