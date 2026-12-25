package controlplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// pendingSettlementKey holds the owner's choice for a refused StackSpec from
// its submission until the server applied it.
const pendingSettlementKey = "privileged_route_settlement_pending"

// ErrSettlementPending refuses every other change of a stack while the owner's
// choice waits for the server. It is a conflict: the stored settings are not
// settled yet.
var ErrSettlementPending = fmt.Errorf("%w: the owner's choice for this stack's refused settings is not applied yet", ErrConflict)

// PendingSettlement is the choice the owner sent for a refused StackSpec. It
// lives beside the stored StackSpec, which stays the refused one until the
// rollout of the choice was applied.
type PendingSettlement struct {
	// JobID is the only rollout that may apply this choice.
	JobID     string         `json:"job_id"`
	Candidate map[string]any `json:"candidate_spec"`
	// LeaseID and ServerID name the server the choice was sent to.
	LeaseID  string `json:"lease_id,omitempty"`
	ServerID string `json:"server_id,omitempty"`
	// ReplacesSHA256 is the stored StackSpec the choice replaces, and Earlier
	// are the other choices already sent to the server: a rollout that ended
	// early may have left one of them there. The write that records the choice
	// sets both.
	ReplacesSHA256 string           `json:"replaces_spec_sha256"`
	Earlier        []map[string]any `json:"earlier_specs,omitempty"`
	// LegacyRunningHome marks a settlement submitted for an older running home
	// that had no stackkit_rollout_binding on record yet, so replays while
	// provisioning and retries after a failed attempt stay eligible without
	// admitting a never-applied stack that only recorded a source-job retry.
	LegacyRunningHome bool `json:"legacy_running_home,omitempty"`
}

// PendingSettlementOf returns the owner's choice a stack config still waits
// for, nil when there is none. A choice belongs to the refused StackSpec it was
// made for: a release that does not know the record writes another StackSpec and
// leaves the record behind. Such a record is void. It holds nothing back, and
// the next write removes it.
func PendingSettlementOf(config map[string]any) (*PendingSettlement, error) {
	pending, err := recordedSettlement(config)
	if err != nil || pending == nil || strings.TrimSpace(pending.JobID) == "" || len(pending.Candidate) == 0 {
		return nil, err
	}
	stored, err := json.Marshal(config["stack_spec_v2"])
	if err != nil {
		return nil, err
	}
	var spec map[string]any
	if json.Unmarshal(stored, &spec) != nil || pending.ReplacesSHA256 != settledSpecDigest(stored) || len(RefusedPrivilegedPolicies(spec)) == 0 {
		return nil, nil
	}
	return pending, nil
}

// recordedSettlement reads the record as it stands, void or not.
func recordedSettlement(config map[string]any) (*PendingSettlement, error) {
	raw := config[pendingSettlementKey]
	if raw == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var record PendingSettlement
	if err := json.Unmarshal(encoded, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

func settledSpecDigest(spec []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(spec))
}

// RefusedPrivilegedPolicies returns the access policies of a StackSpec that the
// current contract refuses: privileged, not local-only and without
// ownerRemoteOptIn true. Privileged is every privilege except an ordinary user
// route and the sign-in surface (StackKits foundation
// #AccessLANBoundPrivilegesV2). Sorted.
func RefusedPrivilegedPolicies(spec map[string]any) []string {
	access, _ := spec["access"].(map[string]any)
	var refs []string
	for ref, raw := range access {
		policy, _ := raw.(map[string]any)
		privilege, _ := policy["privilege"].(string)
		exposure, _ := policy["exposure"].(string)
		if privilege == "" || privilege == "user" || privilege == "sign-in" ||
			exposure == "" || exposure == "local-only" || policy["ownerRemoteOptIn"] == true {
			continue
		}
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	return refs
}

// RequireNoPendingSettlement refuses a change while the owner's choice waits.
func RequireNoPendingSettlement(config map[string]any) error {
	pending, err := PendingSettlementOf(config)
	if err == nil && pending != nil {
		err = ErrSettlementPending
	}
	return err
}

// settlePendingStackSpec is the only writer of the pending record, inside the
// config compare-and-swap: Submit records a choice and leaves the stored
// StackSpec as it is; Apply, for exactly the recorded rollout, makes the choice
// the stored StackSpec and removes the record in the same write. Any other write
// keeps the record and may not change the StackSpec. A void record falls away.
func settlePendingStackSpec(stored map[string]any, command StackConfigCAS) (map[string]any, error) {
	pending, err := PendingSettlementOf(stored)
	if err != nil {
		return nil, err
	}
	config := cloneMap(command.Config)
	if config == nil {
		config = map[string]any{}
	}
	delete(config, pendingSettlementKey)
	if command.ApplySettlementJobID != "" {
		if pending == nil || pending.JobID != command.ApplySettlementJobID {
			return nil, ErrConflict
		}
		config["stack_spec_v2"] = pending.Candidate
		return config, nil
	}
	if pending == nil && command.SubmitSettlement == nil {
		return config, nil
	}
	before, err := json.Marshal(stored["stack_spec_v2"])
	if err != nil {
		return nil, err
	}
	after, err := json.Marshal(config["stack_spec_v2"])
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(before, after) {
		return nil, ErrSettlementPending
	}
	record := pending
	if command.SubmitSettlement != nil {
		choice := *command.SubmitSettlement
		choice.ReplacesSHA256 = settledSpecDigest(before)
		if choice.Earlier, err = choicesAlreadySent(stored); err != nil {
			return nil, err
		}
		record = &choice
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	var document map[string]any
	if err := json.Unmarshal(encoded, &document); err != nil {
		return nil, err
	}
	config[pendingSettlementKey] = document
	return config, nil
}

// choicesAlreadySent lists what the server may already hold, each choice once.
// A void record still counts here: its rollout ran on the same server.
func choicesAlreadySent(stored map[string]any) ([]map[string]any, error) {
	record, err := recordedSettlement(stored)
	if err != nil || record == nil {
		return nil, err
	}
	var sent []map[string]any
	seen := map[string]bool{}
	for _, choice := range append(record.Earlier, record.Candidate) {
		encoded, err := json.Marshal(choice)
		if err != nil {
			return nil, err
		}
		if len(choice) > 0 && !seen[string(encoded)] {
			seen[string(encoded)] = true
			sent = append(sent, choice)
		}
	}
	return sent, nil
}
