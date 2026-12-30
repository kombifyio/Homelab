// Package containerruntime is the shared vocabulary for the container runtime
// of an enrolled server: what the Guard measures without waking a stopped
// engine, what a household owner approves, and what a preparation left behind.
package containerruntime

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"time"
)

// PrepareScript is the canonical apt preparation of Docker Engine and Compose.
//
//go:generate python3 ../../scripts/sync-runtime-compose.py
//go:embed runtime-compose.sh
var PrepareScript string

const (
	// Schema identifies an Observation.
	Schema = "homelab.container-runtime/v1"
	// ReceiptSchema identifies a Receipt.
	ReceiptSchema = "homelab.container-runtime-receipt/v1"
	// MetadataKey is the member of a server's host facts that holds it.
	MetadataKey = "container_runtime"
)

// States of the container runtime. Unknown never means that nothing runs.
const (
	StateAbsent         = "absent"
	StateStopped        = "stopped"
	StateComposeMissing = "compose_missing"
	StateReady          = "ready"
	StateUnknown        = "unknown"
)

// Reasons of StateUnknown.
const (
	ReasonEngineMasked      = "engine_masked"
	ReasonEngineUnsupported = "engine_unsupported"
	ReasonProbeFailed       = "probe_failed"
	ReasonNotReported       = "not_reported"
	// ReasonPreparationUnfinished: a preparation runs right now. One that was cut
	// off is measured again instead, and its receipt says interrupted.
	ReasonPreparationUnfinished = "preparation_unfinished"
	// ReasonPackagesUnfinished: a package installation runs or was cut off. What
	// is there of Docker may be half of it, even an engine that already runs.
	ReasonPackagesUnfinished = "packages_unfinished"
)

// Changes a preparation can make, in the order it makes them.
const (
	ChangeInstallEngine  = "install_engine"
	ChangeInstallCompose = "install_compose"
	ChangeEnableEngine   = "enable_engine"
	ChangeStartEngine    = "start_engine"
)

// Answers about one sign of another workload.
const (
	SignPresent = "present"
	SignAbsent  = "absent"
	SignUnknown = "unknown"
)

// OtherWorkloads are signs of guests or networks the engine's own firewall and
// bridge changes can affect.
type OtherWorkloads struct {
	VirtualMachines string `json:"virtual_machines"`
	Podman          string `json:"podman"`
	LXC             string `json:"lxc"`
	NetworkBridge   string `json:"network_bridge"`
}

// Observation is what the Guard measured from the service manager, dpkg and files.
type Observation struct {
	Schema         string         `json:"schema"`
	State          string         `json:"state"`
	Reason         string         `json:"reason,omitempty"`
	EngineActive   bool           `json:"engine_active"`
	EngineEnabled  bool           `json:"engine_enabled"`
	SocketActive   bool           `json:"socket_active"`
	Compose        bool           `json:"compose"`
	OtherWorkloads OtherWorkloads `json:"other_workloads"`
	// Digest names the measured state; LastPreparation is no part of it.
	Digest          string   `json:"digest"`
	LastPreparation *Receipt `json:"last_preparation,omitempty"`
}

// Approved is the owner's agreement to exactly these changes of one server in
// exactly this measured state.
type Approved struct {
	ServerID       string   `json:"server_id"`
	ObservedDigest string   `json:"observed_digest"`
	Changes        []string `json:"changes"`
}

// Outcomes of a Receipt. A started one whose process is gone reads interrupted:
// parts of it may have happened.
const (
	OutcomeStarted     = "started"
	OutcomeInterrupted = "interrupted"
	OutcomeReady       = "ready"
	OutcomeFailed      = "failed"
)

// Receipt says what one preparation did. It is written before the first change,
// so an interrupted preparation stays visible.
type Receipt struct {
	Schema         string     `json:"schema"`
	CommandID      string     `json:"command_id"`
	ApprovalDigest string     `json:"approval_digest"`
	Changes        []string   `json:"changes"`
	Outcome        string     `json:"outcome"`
	Reason         string     `json:"reason,omitempty"`
	StateBefore    string     `json:"state_before"`
	StateAfter     string     `json:"state_after,omitempty"`
	PackagesAdded  []string   `json:"packages_added,omitempty"`
	FilesAdded     []string   `json:"files_added,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

var (
	digestPattern  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	tokenPattern   = regexp.MustCompile(`^[a-z][a-z_]{0,63}$`)
	commandPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	packagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9+.:-]{0,127}=[A-Za-z0-9.+:~-]{1,127}$`)
	filePattern    = regexp.MustCompile(`^/etc/apt/[A-Za-z0-9./_-]{1,200}$`)

	states  = []string{StateAbsent, StateStopped, StateComposeMissing, StateReady, StateUnknown}
	reasons = []string{ReasonEngineMasked, ReasonEngineUnsupported, ReasonProbeFailed, ReasonNotReported, ReasonPreparationUnfinished, ReasonPackagesUnfinished}
	changes = []string{ChangeInstallEngine, ChangeInstallCompose, ChangeEnableEngine, ChangeStartEngine}
	signs   = []string{SignPresent, SignAbsent, SignUnknown}
)

const maxReceiptEntries = 400

// ValidDigest reports a sha256 digest in the form the documents use.
func ValidDigest(value string) bool { return digestPattern.MatchString(value) }

// ValidChanges reports a non-empty list in canonical order without repeats.
func ValidChanges(values []string) bool {
	last := -1
	for _, value := range values {
		index := slices.Index(changes, value)
		if index <= last {
			return false
		}
		last = index
	}
	return last >= 0
}

// Unknown is the observation of a server nothing certain is known about.
func Unknown(reason string) Observation {
	return Observation{Schema: Schema, State: StateUnknown, Reason: reason,
		OtherWorkloads: OtherWorkloads{SignUnknown, SignUnknown, SignUnknown, SignUnknown}}.Seal()
}

// Seal sets the digest over the measured state.
func (o Observation) Seal() Observation {
	measured := o
	measured.Digest, measured.LastPreparation = "", nil
	raw, _ := json.Marshal(measured)
	sum := sha256.Sum256(raw)
	o.Digest = "sha256:" + hex.EncodeToString(sum[:])
	return o
}

// Changes are the steps that make this server ready. An unknown state has none:
// nothing may be offered for it.
func (o Observation) Changes() []string {
	var out []string
	switch o.State {
	case StateAbsent:
		return slices.Clone(changes)
	case StateStopped:
		if !o.Compose {
			out = append(out, ChangeInstallCompose)
		}
		if !o.EngineEnabled {
			out = append(out, ChangeEnableEngine)
		}
		return append(out, ChangeStartEngine)
	case StateComposeMissing:
		return []string{ChangeInstallCompose}
	}
	return nil
}

func (o Observation) valid() bool {
	coherent := false
	switch o.State {
	case StateUnknown:
		coherent = slices.Contains(reasons, o.Reason)
	case StateAbsent:
		coherent = !o.EngineActive && !o.EngineEnabled && !o.SocketActive
	case StateStopped:
		coherent = !o.EngineActive
	case StateComposeMissing:
		coherent = o.EngineActive && !o.Compose
	case StateReady:
		coherent = o.EngineActive && o.Compose
	}
	return coherent && o.Schema == Schema && slices.Contains(states, o.State) && (o.State == StateUnknown || o.Reason == "") &&
		slices.Contains(signs, o.OtherWorkloads.VirtualMachines) && slices.Contains(signs, o.OtherWorkloads.Podman) &&
		slices.Contains(signs, o.OtherWorkloads.LXC) && slices.Contains(signs, o.OtherWorkloads.NetworkBridge) &&
		o.Digest == o.Seal().Digest
}

// Valid reports a receipt of the closed vocabulary; it never carries free text.
func (r *Receipt) Valid() bool {
	if r == nil || r.Schema != ReceiptSchema || !commandPattern.MatchString(r.CommandID) || !ValidDigest(r.ApprovalDigest) ||
		!ValidChanges(r.Changes) || !slices.Contains([]string{OutcomeStarted, OutcomeInterrupted, OutcomeReady, OutcomeFailed}, r.Outcome) ||
		(r.Reason != "" && !tokenPattern.MatchString(r.Reason)) || !slices.Contains(states, r.StateBefore) ||
		(r.StateAfter != "" && !slices.Contains(states, r.StateAfter)) || r.StartedAt.IsZero() ||
		len(r.PackagesAdded) > maxReceiptEntries || len(r.FilesAdded) > maxReceiptEntries {
		return false
	}
	return !slices.ContainsFunc(r.PackagesAdded, func(v string) bool { return !packagePattern.MatchString(v) }) &&
		!slices.ContainsFunc(r.FilesAdded, func(v string) bool { return !filePattern.MatchString(v) })
}

// Sanitized is what a control plane may keep of a reported observation. An
// absent or incoherent one is unknown, never empty.
func (o *Observation) Sanitized() Observation {
	if o == nil {
		return Unknown(ReasonNotReported)
	}
	out := *o
	if !out.valid() {
		out = Unknown(ReasonProbeFailed)
	}
	out.LastPreparation = nil
	if o.LastPreparation.Valid() {
		receipt := *o.LastPreparation
		out.LastPreparation = &receipt
	}
	return out
}

// Map is the stored form of the observation.
func (o Observation) Map() map[string]any {
	raw, _ := json.Marshal(o)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// FromServerMetadata reads the observation of a stored server record. It always
// returns one: without a report the state is unknown.
func FromServerMetadata(metadata map[string]any) Observation {
	host, _ := metadata["host"].(map[string]any)
	stored, ok := host[MetadataKey]
	if !ok || stored == nil {
		return Unknown(ReasonNotReported)
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return Unknown(ReasonProbeFailed)
	}
	var observed Observation
	if json.Unmarshal(raw, &observed) != nil {
		return Unknown(ReasonProbeFailed)
	}
	return observed.Sanitized()
}
