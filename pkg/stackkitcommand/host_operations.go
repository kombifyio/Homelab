package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerpackages"
	"github.com/kombifyio/homelab/pkg/containerruntime"
)

// Guard host operations: typed, read-only inspection of a node's processes and
// containers, and bounded start/stop/restart of one unmanaged container or one
// service unit. The Guard runs them itself with fixed argv (no StackKits CLI,
// no shell), so a closed vocabulary here is the whole input surface. An action
// is one governed RIL primitive (start|stop|restart-host-container|unit) and
// carries the Gateway proof of its exact verb and object; no flag the caller
// sets stands in for it.
const (
	// HostInspectCapability marks an agent that can run the two read-only list
	// operations.
	HostInspectCapability = "stackkit.host-inspect.v1"
	// HostOperateCapability marks an agent that can also run the bounded
	// container and service actions: it runs as root with a reachable Docker
	// engine or systemd.
	HostOperateCapability = "stackkit.host-operate.v1"
	// HostContainerPackagesCapability marks an agent that can read the package
	// inventory of a stacked own application's container: it runs as root with
	// a reachable Docker engine and a StackKits workspace.
	HostContainerPackagesCapability = "stackkit.host-container-packages.v1"
	// HostUnitJournalCapability marks an agent that can read the journal of one
	// service unit: it runs as root with systemctl and journalctl. It is its own
	// capability because a Guard that only advertises HostInspectCapability may
	// predate the operation.
	HostUnitJournalCapability = "stackkit.host-unit-journal.v1"
	// HostUnitNamesCapability marks an agent that can act on a unit whose name
	// holds "@", ":" or a systemd escape such as "\x2d", and start a stopped
	// template instance that ran on the node before. An earlier Guard cannot
	// read the reference of such a unit and would refuse it without a reason.
	HostUnitNamesCapability = "stackkit.host-unit-names.v1"
	// HostRuntimePrepareCapability marks a split Guard that can prepare the
	// container runtime after the owner's approval of its measured state.
	HostRuntimePrepareCapability = "stackkit.host-runtime-prepare.v1"
	// HostOperationsSchema identifies the data document of every Guard host
	// operation result.
	HostOperationsSchema = "kombify.guard-host-operations/v1"
	// HostListDefaultLimit and HostListMaxLimit bound a list result.
	HostListDefaultLimit = 200
	HostListMaxLimit     = 1000
	// The journal read of one unit: entries (the bound of a service log page),
	// the look-back window in minutes, and the bytes of one message and of all
	// messages together.
	HostJournalDefaultLimit        = 100
	HostJournalMaxLimit            = 200
	HostJournalDefaultSinceMinutes = 24 * 60
	HostJournalMaxSinceMinutes     = 7 * 24 * 60
	HostJournalMessageMaxBytes     = 4 << 10
	HostJournalTextMaxBytes        = 256 << 10

	hostUnitMaxBytes = 127

	HostActionStart   = "start"
	HostActionStop    = "stop"
	HostActionRestart = "restart"
)

var (
	hostContainerRefPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	// A backslash only as systemd writes it, "\x" and two hex digits.
	hostUnitPattern        = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9:_.@-]|\\x[0-9a-f]{2}){0,118}\.service$`)
	hostContainerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// protectedHostUnits name the units of the management path and of the node
// itself: stopping one would cut the Guard off, take the network or the
// firewall down, break the clock the binding authority depends on, or stop the
// node. A name matches when it equals an entry or continues it at a "-", "@",
// ":", "\", "." or "_" boundary, so every instance of a protected template is
// protected; protectedHostUnitPrefixes match as plain prefixes. No
// caller may act on them; the Guard and the control plane refuse alike.
var protectedHostUnits = []string{
	"ssh", "sshd", "docker", "containerd", "snap.docker", "snap.lxd", "podman", "k3s", "incus", "lxd", "dbus", "polkit", "openvswitch",
	"networkd", "network", "networking", "networkmanager", "wpa_supplicant", "dhcpcd", "ifup", "ifdown", "iwd", "connman",
	"nftables", "firewalld", "iptables", "netfilter-persistent", "ufw",
	"tailscale", "tailscaled", "netbird", "wg-quick", "cloudflared", "zerotier-one", "openvpn",
	"chrony", "chronyd", "ntp", "ntpd", "getty", "serial-getty", "autovt", "user", "udev", "rsyslog", "cloud-init",
	"multipathd", "rescue", "emergency", "modprobe", "kmod",
}

var protectedHostUnitPrefixes = []string{"homelab", "kombify", "stackkit", "systemd", "pve"}

// protectedHostContainerPrefixes name containers of the platform's own agents.
var protectedHostContainerPrefixes = []string{"homelab", "kombify", "stackkit"}

// IsManagedContainer reports a container that StackKits owns, from its labels
// as docker reports them. The kits label their containers in several ways
// (io.stackkit.* on every service the StackKits renderer emits, including
// stacked own applications and the helpers StackKits runs; the older
// stackkit.layer, stackkit.service, stackkit.managed-by and the native host's
// stackkit.owner.* labels; com.kombify.stackkits.*; managed-by=kombistack), so
// any one of them marks the container as managed: a managed container changes
// only through the managed service actions and their owner lock. io.stackkit.*
// is the same definition own-application adoption uses to refuse adopting
// what StackKits already runs.
func IsManagedContainer(labels map[string]string) bool {
	for key, value := range labels {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "io.stackkit.") || strings.HasPrefix(lower, "stackkit.") || strings.HasPrefix(lower, "com.kombify.stackkits.") ||
			(lower == "managed-by" && strings.EqualFold(strings.TrimSpace(value), "kombistack")) {
			return true
		}
	}
	return false
}

// IsGuardHostOperation reports the Guard host operations.
func IsGuardHostOperation(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:
		return true
	default:
		return false
	}
}

// IsGuardHostMutation reports the two governed actions that change the node. The
// preparation of the container runtime changes it too, under the owner's
// approval instead of a Gateway proof (IsMutatingOperation covers all three).
func IsGuardHostMutation(operation agentpb.StackKitOperation) bool {
	return operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION ||
		operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION
}

// ValidHostAction reports the closed action set.
func ValidHostAction(action string) bool {
	return action == HostActionStart || action == HostActionStop || action == HostActionRestart
}

// ValidHostContainerRef reports a container name or id Docker accepts. It never
// starts with a dash, so it cannot be read as a flag.
func ValidHostContainerRef(ref string) bool { return hostContainerRefPattern.MatchString(ref) }

// ValidHostContainerID reports a full container ID (64 lowercase hex).
func ValidHostContainerID(id string) bool { return hostContainerIDPattern.MatchString(id) }

// ValidHostUnit reports one .service unit name.
func ValidHostUnit(unit string) bool {
	return len(unit) <= hostUnitMaxBytes && hostUnitPattern.MatchString(unit)
}

// HostActionCapabilities are the capabilities a Guard needs to act on this unit
// or container.
func HostActionCapabilities(object string, unit bool) []string {
	if unit && strings.ContainsAny(object, `@:\`) {
		return []string{HostOperateCapability, HostUnitNamesCapability}
	}
	return []string{HostOperateCapability}
}

// ProtectedHostUnit reports a unit of the management path or the node itself.
func ProtectedHostUnit(unit string) bool {
	name := strings.ToLower(strings.TrimSuffix(unit, ".service"))
	for _, prefix := range protectedHostUnitPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	for _, entry := range protectedHostUnits {
		if name == entry || (strings.HasPrefix(name, entry) && strings.ContainsRune(`-@:\._`, rune(name[len(entry)]))) {
			return true
		}
	}
	return false
}

// ProtectedHostContainer reports a container of the platform's own agents.
func ProtectedHostContainer(name string) bool {
	name = strings.ToLower(strings.TrimPrefix(name, "/"))
	for _, prefix := range protectedHostContainerPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// HostProcess is one row of the process list. The command line is never
// reported, only the executable name: arguments routinely carry secrets.
type HostProcess struct {
	PID            int     `json:"pid"`
	ParentPID      int     `json:"ppid"`
	User           string  `json:"user"`
	CPUPercent     float64 `json:"cpu_percent"`
	MemoryPercent  float64 `json:"memory_percent"`
	ElapsedSeconds int64   `json:"elapsed_seconds"`
	Unit           string  `json:"unit,omitempty"`
	Command        string  `json:"command"`
}

// HostContainer is one row of the container list. Managed is true for a
// StackKits-managed container, which no host action may touch.
type HostContainer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Image   string `json:"image"`
	State   string `json:"state"`
	Status  string `json:"status"`
	Ports   string `json:"ports,omitempty"`
	Project string `json:"compose_project,omitempty"`
	Managed bool   `json:"managed"`
}

// HostActionReceipt is the Guard's record of one container or unit action:
// the state observed before and after it.
type HostActionReceipt struct {
	Target      string `json:"target"`
	Action      string `json:"action"`
	StateBefore string `json:"state_before"`
	StateAfter  string `json:"state_after"`
}

// HostStateUnknown stands for a state outside the closed set, so a node cannot
// put free text into a code.
const HostStateUnknown = "unknown"

const (
	hostStateBeforePrefix = "state-before-"
	hostStateAfterPrefix  = "state-after-"
)

type hostStateKind int

const (
	hostStateOther hostStateKind = iota
	hostStateRunning
	hostStateStopped
)

// hostStates are the systemd and Docker container states a receipt can name,
// and whether the object runs in each.
var hostStates = map[string]hostStateKind{
	"active": hostStateRunning, "activating": hostStateRunning, "reloading": hostStateRunning, "refreshing": hostStateRunning,
	"inactive": hostStateStopped, "failed": hostStateStopped, "deactivating": hostStateStopped, "maintenance": hostStateOther,
	"running": hostStateRunning, "restarting": hostStateRunning, "exited": hostStateStopped, "created": hostStateStopped,
	"paused": hostStateOther, "removing": hostStateOther, "dead": hostStateOther,
}

// ClosedHostState is the state itself when systemd or Docker knows it,
// otherwise HostStateUnknown.
func ClosedHostState(state string) string {
	if _, ok := hostStates[state]; ok {
		return state
	}
	return HostStateUnknown
}

// HostStateRuns says whether a unit or container runs in this state. known is
// false for a state that is neither running nor stopped, such as paused.
func HostStateRuns(state string) (running, known bool) {
	kind := hostStates[state]
	return kind == hostStateRunning, kind != hostStateOther
}

// StateCodes are the closed evidence codes of the states before and after the
// action, for example state-before-active and state-after-inactive.
func (r HostActionReceipt) StateCodes() []string {
	return []string{hostStateBeforePrefix + ClosedHostState(r.StateBefore), hostStateAfterPrefix + ClosedHostState(r.StateAfter)}
}

// HostStatesFromCodes reads the states StateCodes wrote; ok is false when the
// codes do not carry both.
func HostStatesFromCodes(codes []string) (before, after string, ok bool) {
	for _, code := range codes {
		if state, found := strings.CutPrefix(code, hostStateBeforePrefix); found {
			before = state
		}
		if state, found := strings.CutPrefix(code, hostStateAfterPrefix); found {
			after = state
		}
	}
	return before, after, before != "" && after != ""
}

// HostJournalEntry is one journal record of a unit. Message and Identifier are
// written by the unit, so they are untrusted content; the Guard redacts them
// before they leave the node.
type HostJournalEntry struct {
	Timestamp time.Time `json:"timestamp"`
	// Priority is the syslog level, 0 (emergency) to 7 (debug).
	Priority   *int   `json:"priority,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	PID        int    `json:"pid,omitempty"`
	Message    string `json:"message"`
	// Shortened reports a message over its bound: cut, or left out when the
	// journal itself withheld it.
	Shortened bool `json:"shortened,omitempty"`
}

// HostUnitJournal is the recent journal of one unit, oldest entry first.
type HostUnitJournal struct {
	Unit         string             `json:"unit"`
	LoadState    string             `json:"load_state"`
	ActiveState  string             `json:"active_state"`
	SinceMinutes int                `json:"since_minutes"`
	Entries      []HostJournalEntry `json:"entries"`
}

// HostJournalBounds are the entry count and look-back minutes a journal command
// asks for, with the defaults filled in.
func HostJournalBounds(command *agentpb.StackKitCommand) (limit, sinceMinutes int) {
	limit, sinceMinutes = int(command.GetHostListLimit()), int(command.GetHostJournalSinceMinutes())
	if limit == 0 {
		limit = HostJournalDefaultLimit
	}
	if sinceMinutes == 0 {
		sinceMinutes = HostJournalDefaultSinceMinutes
	}
	return limit, sinceMinutes
}

// answers reports a journal that stays inside what the command asked for.
func (j *HostUnitJournal) answers(command *agentpb.StackKitCommand) bool {
	limit, sinceMinutes := HostJournalBounds(command)
	if j == nil || j.Unit != strings.TrimSpace(command.HostTarget) || j.SinceMinutes != sinceMinutes || len(j.Entries) > limit {
		return false
	}
	total := 0
	for _, entry := range j.Entries {
		if len(entry.Message) > HostJournalMessageMaxBytes || len(entry.Identifier) > HostJournalMessageMaxBytes {
			return false
		}
		total += len(entry.Message)
	}
	return total <= HostJournalTextMaxBytes
}

// HostOperationData is the data document of a successful Guard host operation.
// Exactly the member of its operation is set.
type HostOperationData struct {
	SchemaVersion string             `json:"schema_version"`
	Processes     []HostProcess      `json:"processes,omitempty"`
	Containers    []HostContainer    `json:"containers,omitempty"`
	Receipt       *HostActionReceipt `json:"receipt,omitempty"`
	// Packages is the package inventory of HOST_CONTAINER_PACKAGES.
	Packages *containerpackages.Inventory `json:"packages,omitempty"`
	// Journal is the answer of HOST_UNIT_JOURNAL; Truncated then reports that
	// older entries of the window were left out.
	Journal *HostUnitJournal `json:"journal,omitempty"`
	// ContainerRuntime is the receipt of HOST_RUNTIME_PREPARE.
	ContainerRuntime *containerruntime.Receipt `json:"container_runtime,omitempty"`
	// Total is the row count before the limit; Truncated reports a cut list.
	Total     int  `json:"total,omitempty"`
	Truncated bool `json:"truncated,omitempty"`
}

// validateGuardHostCommand admits the Guard host operations. A list takes only a
// bounded row count and no proof; a journal read one unit, a bounded entry
// count and a bounded window; an action takes one validated object, one
// action and the Gateway proof of its governed primitive (the node binds the
// proof to exactly this verb and object). OwnerApproved never admits one.
func validateGuardHostCommand(command *agentpb.StackKitCommand) error {
	if len(command.CandidateSpecJson) != 0 || len(command.InventoryJson) != 0 || len(command.AdvancedCapability) != 0 ||
		strings.TrimSpace(command.SpecPath) != "" || strings.TrimSpace(command.StackkitInstanceId) != "" ||
		strings.TrimSpace(command.ServiceKey) != "" || strings.TrimSpace(command.ExpectedPlanHash) != "" ||
		strings.TrimSpace(command.WorkingDirectory) != "" || strings.TrimSpace(command.HostPlanDigest) != "" {
		return fmt.Errorf("StackKit Guard host operations take no stack inputs")
	}
	if command.HostListLimit < 0 || command.HostListLimit > HostListMaxLimit {
		return fmt.Errorf("StackKit host_list_limit must be between 0 and %d", HostListMaxLimit)
	}
	if command.HostJournalSinceMinutes != 0 && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL {
		return fmt.Errorf("StackKit host_journal_since_minutes is only valid for a unit journal read")
	}
	target, action := strings.TrimSpace(command.HostTarget), strings.TrimSpace(command.HostAction)
	if (command.HostRuntimePrepare != nil) != (command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE) {
		return fmt.Errorf("StackKit host_runtime_prepare belongs to the container runtime preparation alone")
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE:
		if !command.OwnerApproved || command.RilExecutionProof != nil || target != "" || action != "" || command.HostListLimit != 0 {
			return fmt.Errorf("StackKit container runtime preparation needs Owner approval and takes no target, action or proof")
		}
		prepare := command.HostRuntimePrepare
		if !containerruntime.ValidDigest(prepare.ObservedDigest) || !containerruntime.ValidDigest(prepare.ApprovalDigest) || !containerruntime.ValidChanges(prepare.Changes) {
			return fmt.Errorf("StackKit container runtime preparation needs the measured state, its approved changes and the approval")
		}
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES:
		// A read of one named container: no approval, proof, action or bound.
		// The Guard admits the container only after checking it on the node.
		if command.OwnerApproved || command.RilExecutionProof != nil || action != "" || command.HostListLimit != 0 {
			return fmt.Errorf("StackKit container package read takes only the container ID")
		}
		if !ValidHostContainerID(target) {
			return fmt.Errorf("StackKit container package read needs a full 64-hex container ID")
		}
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:
		// A read of one named unit. A protected unit is readable: the
		// protection is against changing it, and its journal is what explains
		// a failed Docker or SSH service.
		if command.OwnerApproved || command.RilExecutionProof != nil || action != "" {
			return fmt.Errorf("StackKit unit journal read takes no approval, proof or action")
		}
		if !ValidHostUnit(command.HostTarget) {
			return fmt.Errorf("StackKit unit journal read needs one .service unit name")
		}
		if command.HostListLimit > HostJournalMaxLimit {
			return fmt.Errorf("StackKit unit journal host_list_limit must be between 0 and %d", HostJournalMaxLimit)
		}
		if command.HostJournalSinceMinutes < 0 || command.HostJournalSinceMinutes > HostJournalMaxSinceMinutes {
			return fmt.Errorf("StackKit host_journal_since_minutes must be between 0 and %d", HostJournalMaxSinceMinutes)
		}
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS:
		if command.OwnerApproved || command.RilExecutionProof != nil {
			return fmt.Errorf("StackKit host list must not carry Owner approval or a RIL proof")
		}
		if target != "" || action != "" {
			return fmt.Errorf("StackKit host list takes no target or action")
		}
		return nil
	}
	if command.OwnerApproved || command.RilExecutionProof == nil {
		return fmt.Errorf("StackKit host action requires the Gateway proof of its governed primitive and no OwnerApproved assertion")
	}
	if command.HostListLimit != 0 {
		return fmt.Errorf("StackKit host_list_limit is only valid for a host list")
	}
	if !ValidHostAction(action) {
		return fmt.Errorf("StackKit host action must be start, stop or restart")
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION {
		if !ValidHostContainerRef(target) {
			return fmt.Errorf("StackKit host container target is invalid")
		}
		return nil
	}
	if !ValidHostUnit(target) {
		return fmt.Errorf("StackKit host unit target must be one .service unit name")
	}
	if ProtectedHostUnit(target) {
		return fmt.Errorf("StackKit host unit %s belongs to the management path and cannot be changed", target)
	}
	return nil
}

// guardHostCommandName is the command identity carried by the result envelope.
func guardHostCommandName(operation agentpb.StackKitOperation) string {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES:
		return "kombify guard host processes"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS:
		return "kombify guard host containers"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION:
		return "kombify guard host container-action"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION:
		return "kombify guard host systemd-action"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES:
		return "kombify guard host container-packages"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:
		return "kombify guard host unit-journal"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE:
		return "kombify guard host runtime-prepare"
	default:
		return ""
	}
}

// ParseHostOperationResult reads the typed data document of a Guard host
// operation. A failed or denied result carries a reason in its error document
// instead; the document of a success must match its operation exactly.
func ParseHostOperationResult(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (HostOperationData, error) {
	var data HostOperationData
	if err := ValidateCommand(command); err != nil {
		return data, err
	}
	if !IsGuardHostOperation(command.Operation) {
		return data, fmt.Errorf("guard host operation is required")
	}
	if err := ValidateResult(result, command); err != nil {
		return data, err
	}
	if !result.Success {
		return data, fmt.Errorf("guard host operation did not succeed")
	}
	return decodeHostOperationData(command, result)
}

// decodeHostOperationData reads and checks the data document of a successful
// result against the command that produced it.
func decodeHostOperationData(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (HostOperationData, error) {
	var data HostOperationData
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return data, fmt.Errorf("decode Guard host operation result: %w", err)
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil || data.SchemaVersion != HostOperationsSchema {
		return data, fmt.Errorf("guard host operation returned no %s document", HostOperationsSchema)
	}
	if len(data.Processes) > HostListMaxLimit || len(data.Containers) > HostListMaxLimit {
		return data, fmt.Errorf("guard host list exceeds its row bound")
	}
	if (data.Journal != nil) != (command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL) {
		return data, fmt.Errorf("guard host operation returned a journal it was not asked for, or none")
	}
	if (data.ContainerRuntime != nil) != (command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE) {
		return data, fmt.Errorf("guard host operation returned a preparation receipt it was not asked for, or none")
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE:
		if data.Processes != nil || data.Containers != nil || data.Receipt != nil || data.Packages != nil ||
			!AnswersRuntimePreparation(command, data.ContainerRuntime) || data.ContainerRuntime.Outcome != containerruntime.OutcomeReady {
			return data, fmt.Errorf("guard preparation receipt does not match the approved preparation")
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES:
		if data.Containers != nil || data.Receipt != nil || data.Packages != nil {
			return data, fmt.Errorf("guard host process list carries foreign members")
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS:
		if data.Processes != nil || data.Receipt != nil || data.Packages != nil {
			return data, fmt.Errorf("guard host container list carries foreign members")
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES:
		if data.Processes != nil || data.Containers != nil || data.Receipt != nil || data.Packages == nil || !data.Packages.Validate() {
			return data, fmt.Errorf("guard container package read returned no valid %s inventory", containerpackages.Schema)
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:
		if data.Processes != nil || data.Containers != nil || data.Receipt != nil || data.Packages != nil || !data.Journal.answers(command) {
			return data, fmt.Errorf("guard unit journal does not match the dispatched read")
		}
	default:
		if data.Processes != nil || data.Containers != nil || data.Packages != nil || data.Receipt == nil ||
			data.Receipt.Target != strings.TrimSpace(command.HostTarget) || data.Receipt.Action != strings.TrimSpace(command.HostAction) {
			return data, fmt.Errorf("guard host action receipt does not match the dispatched action")
		}
	}
	return data, nil
}

// AnswersRuntimePreparation reports a valid receipt of exactly this command.
func AnswersRuntimePreparation(command *agentpb.StackKitCommand, receipt *containerruntime.Receipt) bool {
	prepare := command.GetHostRuntimePrepare()
	return prepare != nil && receipt.Valid() && receipt.CommandID == command.CommandId &&
		receipt.ApprovalDigest == prepare.ApprovalDigest && slices.Equal(receipt.Changes, prepare.Changes)
}
