package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"golang.org/x/mod/semver"
	"google.golang.org/protobuf/proto"
)

// BootstrapLevelCutoverStackKitsRelease is the first StackKits release whose
// CLI reads the required install.bootstrapLevel (ADR-0055 §2-§3). Every
// StackSpec Homelab stores after the cutover carries it, so an older CLI
// cannot compile one. It must equal the release that ships the cutover.
const BootstrapLevelCutoverStackKitsRelease = "v0.62.11"

// ErrNodeStackKitPreBootstrapLevelCutover refuses to point a command at a
// node CLI older than the bootstrap-level cutover. There is no down-projection
// of install.bootstrapLevel (D-2026-11-02-01): the node fixes forward.
var ErrNodeStackKitPreBootstrapLevelCutover = errors.New("node runs a StackKits CLI older than the bootstrap-level cutover")

// PocketID3StackKitsRelease is the first published StackKits release line that
// carries Pocket ID 3. An older installation holds the 2.x membership migration
// 20261025060000, which the upgrade tool of these releases refuses: Pocket ID
// never starts again and nobody can sign in (platform-jsnuml.13).
const PocketID3StackKitsRelease = "v0.66.0"

// PocketID3UpgradeFixedStackKitsRelease is the first published release this step
// may go to. The upgrade tool accepts that migration since v0.69.10, proven on a
// server from v0.65.4 and from v0.62.16 (kombify-StackKits-qa4u); v0.69.10 stays
// held because its Apply fails on a managed server with off-site backup.
const PocketID3UpgradeFixedStackKitsRelease = "v0.69.11"

// ErrPocketID3UpgradeHeld refuses a StackKits upgrade that would lock the owner
// out of the homelab.
var ErrPocketID3UpgradeHeld = errors.New("this StackKits update is on hold: it would stop the homelab's sign-in service")

// PocketID3UpgradeHeld reports whether moving a node from installed to target
// crosses the held Pocket ID 2 to 3 step. An installed release that cannot be
// read counts as older.
func PocketID3UpgradeHeld(installed, target string) bool {
	from, to := stackKitReleaseTag(installed), stackKitReleaseTag(target)
	if semver.IsValid(from) && semver.Compare(from, PocketID3StackKitsRelease) >= 0 {
		return false
	}
	if semver.IsValid(to) && semver.Compare(to, PocketID3StackKitsRelease) < 0 {
		return false
	}
	return PocketID3UpgradeFixedStackKitsRelease == "" || !semver.IsValid(to) ||
		semver.Compare(to, PocketID3UpgradeFixedStackKitsRelease) < 0
}

// ErrStackKitsUpdatesOnHold refuses a StackKits update while all are on hold.
var ErrStackKitsUpdatesOnHold = errors.New("StackKits updates are on hold until the next StackKits release; nothing was changed")

// UpgradeNeedsTargetCLI reports whether a node's own CLI must not run its
// upgrade. An installed release that cannot be read counts as older.
func UpgradeNeedsTargetCLI(installed string) bool {
	return controlplane.StackKitsUpdatesOnHold || !stackKitReleaseAtLeast(installed, controlplane.UpgradeCapableStackKitsRelease)
}

// UpgradeSourceTooOld reports a home whose plan the upgrade does not read: a
// release before the bootstrap-level cutover, or one that cannot be named. Its
// CLI must stay, or the home would be left with one that refuses its plan.
func UpgradeSourceTooOld(home string) bool {
	return !stackKitReleaseAtLeast(home, BootstrapLevelCutoverStackKitsRelease)
}

func stackKitReleaseAtLeast(version, minimum string) bool {
	release := stackKitReleaseTag(version)
	return semver.IsValid(release) && semver.Compare(release, minimum) >= 0
}

var (
	// ErrUpgradeNeedsTargetCLI refuses an upgrade on a CLI that cannot finish it.
	ErrUpgradeNeedsTargetCLI = errors.New("the server's StackKits command is too old to run this update; start the update from the server page in Homelab")
	// ErrUpgradeSourceTooOld refuses an upgrade before the node's CLI changes.
	ErrUpgradeSourceTooOld = errors.New("this homelab's StackKits release is too old for an update in place; nothing was changed")
	// errNodeStackKitsReleaseUnread refuses every operation that needs to know
	// the node's release while its record cannot be read.
	errNodeStackKitsReleaseUnread = errors.New("read the node's StackKits release")
	// ErrStackKitsUpgradeUnfinished refuses every operation that would run the
	// new CLI over the old plan outside the upgrade.
	ErrStackKitsUpgradeUnfinished = errors.New("the server's StackKits update is not finished; run the update again before changing this homelab")
)

// NodeStackKitRelease is what a node's Guard reports about its StackKits
// runtime: the release it runs and the published one Homelab has not served
// it yet, which waits for the owner's approved governed upgrade.
type NodeStackKitRelease struct {
	Installed       *agentpb.StackKitReleasePin
	UpdateAvailable string
	// Unfinished is the release the home is still on while its node already
	// runs the CLI of an upgrade that did not succeed.
	Unfinished string
	// RestartQualified says that the node's Guard measured everything a
	// governed restart relies on in the installed release's signed executable
	// (stackkitcommand.InstalledReleaseRestartCapability).
	RestartQualified bool
	// LongAdvancedChange says that the node's Guard admits
	// stackkitcommand.AdvancedChangeCommandTimeout.
	LongAdvancedChange bool
	// HomeGraphAreaRemoval says that the node's Guard and CLI report and
	// remove unused home graph areas.
	HomeGraphAreaRemoval bool
	// HomeGraphInstallation proves that Guard and CLI understand the
	// installation in a projection or a confirmed adoption.
	HomeGraphInstallation bool
	// AutomaticApplicationUpdates says that the node's Guard and CLI carry out
	// the application updates Homelab starts by itself.
	AutomaticApplicationUpdates bool
	// Observed is the release a deployed node last reported as installed, also
	// while it names no update or the one before the published release.
	Observed *agentpb.StackKitReleasePin
	// Serves is the release the worker's recorded target lets Homelab serve the
	// node, or empty. Homelab withholds every other one from a deployed node.
	Serves string
	// Recorded is the release of the node's last succeeded StackKits update or
	// first rollout, or empty. It names the home's release while the Guard
	// reports none, because it could not check its installation.
	Recorded string
}

// InstalledVersion is the release the node's home runs, whether or not Homelab
// withholds a newer one. It is empty when the node reports none and while an
// upgrade is unfinished, because the node's CLI is then not the home's release.
func (n NodeStackKitRelease) InstalledVersion() string {
	if n.Observed == nil || n.Unfinished != "" {
		return ""
	}
	return stackKitReleaseTagOrEmpty(n.Observed.Version)
}

// NodeStackKitReleaseReader reads the node state of the agent's worker.
type NodeStackKitReleaseReader func(ctx context.Context, tenantID, agentID string) (NodeStackKitRelease, error)

var nodeStackKitReleaseReader atomic.Pointer[NodeStackKitReleaseReader]

// SetNodeStackKitReleaseReader installs the node state source; nil removes it.
func SetNodeStackKitReleaseReader(reader NodeStackKitReleaseReader) {
	if reader == nil {
		nodeStackKitReleaseReader.Store(nil)
		return
	}
	nodeStackKitReleaseReader.Store(&reader)
}

// ReadNodeStackKitRelease returns what the agent's node reports about its
// StackKits runtime through the installed node state source. ok is false when
// no source is installed, the read fails or the node withholds no update; in
// the last case the node still carries its InstalledVersion.
func ReadNodeStackKitRelease(ctx context.Context, tenantID, agentID string) (NodeStackKitRelease, bool) {
	node, err := readNodeStackKitRelease(ctx, tenantID, agentID)
	if err != nil {
		return NodeStackKitRelease{}, false
	}
	return node, node.Installed != nil && strings.TrimSpace(node.UpdateAvailable) != ""
}

// The home graph must distinguish a failed read from a reachable node that
// has not yet been updated. The latter must not receive the new command.
func readNodeStackKitRelease(ctx context.Context, tenantID, agentID string) (NodeStackKitRelease, error) {
	reader := nodeStackKitReleaseReader.Load()
	if reader == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(agentID) == "" {
		return NodeStackKitRelease{}, errors.New("node release source unavailable")
	}
	return (*reader)(ctx, tenantID, agentID)
}

// NodeQualifiesRestartRelease reports whether a governed restart may run with
// this release: it is the one the node reports as installed and its Guard
// measured the restart's guarantees in that release's own executable. The Guard
// measures them again before it starts the command.
func NodeQualifiesRestartRelease(ctx context.Context, tenantID, agentID string, release *agentpb.StackKitReleasePin) bool {
	node, _ := ReadNodeStackKitRelease(ctx, tenantID, agentID)
	return node.RestartQualified && release != nil && (proto.Equal(node.Installed, release) || proto.Equal(node.Observed, release))
}

// advancedChangeTimeoutSeconds is how long an Advanced change may run on the node. A
// Guard that does not report the longer limit refuses it.
func advancedChangeTimeoutSeconds(ctx context.Context, tenantID, agentID string) int32 {
	if node, _ := ReadNodeStackKitRelease(ctx, tenantID, agentID); node.LongAdvancedChange {
		return int32(stackkitcommand.AdvancedChangeCommandTimeout / time.Second)
	}
	return int32(stackKitAdvancedMutationCommandTimeout / time.Second)
}

// AddressNodeStackKitRelease points a command at the release its node runs
// while that node reports exactly the command's release as available.
// Homelab serves a deployed node a newer runtime only after the approved
// governed upgrade, so the node keeps the CLI that compiled its stored plan,
// and the upgrade itself runs on that CLI. A release the worker's recorded
// target serves is not reported as withheld and keeps the command's pin. Any
// other mismatch keeps the target pin, which the node refuses.
//
// A node names a newly published release only up to five minutes after Homelab
// has it. Until then a command goes to the release the node last reported,
// older or newer than the pin, when Homelab withholds its own from that node:
// the same address the command has once the node has named the update. The node
// still refuses any release it does not run.
//
// It fails closed ahead of that addressing when the node's own CLI predates
// the bootstrap-level cutover while the command targets a cutover release:
// that CLI cannot read the bootstrapLevel-bearing spec, and Homelab never
// down-projects it to the retired setupPolicy.applicationDefault.
//
// The command's candidate StackSpec is then fitted to the release it is
// addressed to: Homelab derives brandProjection for its own pinned release,
// so a node kept on an older installed CLI gets the projection without the
// fields that CLI's closed schema refuses (the wordmark before
// specv2.BrandProjectionWordmarkStackKitsRelease; its monogram then has no
// logo file).
func AddressNodeStackKitRelease(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) error {
	if err := addressNodeStackKitRelease(ctx, tenantID, agentID, command); err != nil {
		return err
	}
	return fitCandidateToAddressedRelease(command)
}

// fitCandidateToAddressedRelease fits the derived brandProjection of the
// command's candidate StackSpec to the release that compiles it.
func fitCandidateToAddressedRelease(command *agentpb.StackKitCommand) error {
	if command == nil || command.Release == nil || len(command.CandidateSpecJson) == 0 {
		return nil
	}
	fitted, err := specv2.FitBrandProjectionToRelease(command.CandidateSpecJson, stackKitReleaseTag(command.Release.Version))
	if err != nil {
		return err
	}
	command.CandidateSpecJson = fitted
	return nil
}

func addressNodeStackKitRelease(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) error {
	// Last stop before a node, for every sender and without reading its state.
	if controlplane.StackKitsUpdatesOnHold && command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE && !command.GetDryRun() {
		return ErrStackKitsUpdatesOnHold
	}
	reader := nodeStackKitReleaseReader.Load()
	if reader == nil || command == nil || command.Release == nil {
		return nil
	}
	node, err := (*reader)(ctx, tenantID, agentID)
	if err != nil {
		if allowedOverUnknownPlan(command.Operation) {
			return nil
		}
		return fmt.Errorf("%w before %s: %w", errNodeStackKitsReleaseUnread, command.Operation, err)
	}
	if node.Unfinished != "" && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE && !allowedOverUnknownPlan(command.Operation) {
		return fmt.Errorf("%w (%s)", ErrStackKitsUpgradeUnfinished, node.Unfinished)
	}
	target := command.Release
	installed, _ := node.reported(target)
	if installed == nil {
		return nil
	}
	// Fail closed on any reported pre-cutover node CLI BEFORE release-addressing
	// shortcuts so an outdated CLI cannot receive a bootstrapLevel spec even
	// when UpdateAvailable is empty or the command carries a pre-cutover pin.
	if err := requireBootstrapLevelCutoverCLI(installed.Version, target.Version); err != nil && !backsUpLastApply(command.Operation) {
		return err
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE && PocketID3UpgradeHeld(installed.Version, command.TargetRelease) {
		return fmt.Errorf("%w (%s to %s)", ErrPocketID3UpgradeHeld, stackKitReleaseTag(installed.Version), command.TargetRelease)
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE && !command.DryRun && UpgradeNeedsTargetCLI(installed.Version) {
		return fmt.Errorf("%w (%s)", ErrUpgradeNeedsTargetCLI, stackKitReleaseTag(installed.Version))
	}
	command.Release = proto.Clone(node.addressed(target)).(*agentpb.StackKitReleasePin)
	// The sender read the node before it built the command, so the node can have
	// changed in between. The other limits of a release are checked by
	// stackkitcommand.ValidateCommand behind every sender.
	if command.DecisionReceipt != "" && !DecisionReceiptSupported(command.Release.Version) {
		return fmt.Errorf("%w (runs %s, needs %s or later)", ErrDecisionReceiptNodeUnsupported, stackKitReleaseTag(command.Release.Version), DecisionReceiptMinimumStackKitsRelease)
	}
	return nil
}

// reported is the release the node reports as installed and the one Homelab
// withholds from it, as far as they decide where a command for target goes.
func (n NodeStackKitRelease) reported(target *agentpb.StackKitReleasePin) (installed *agentpb.StackKitReleasePin, withheld string) {
	if n.Observed != nil && (n.Serves == "" || stackKitReleaseTag(n.Serves) != stackKitReleaseTag(target.Version)) {
		return n.Observed, target.Version
	}
	return n.Installed, n.UpdateAvailable
}

// addressed is the one release a command for target goes to on this node: its
// own while Homelab withholds target from it, target otherwise. Everything that
// decides what the command may contain asks the same rule
// (AddressedStackKitVersion).
func (n NodeStackKitRelease) addressed(target *agentpb.StackKitReleasePin) *agentpb.StackKitReleasePin {
	installed, withheld := n.reported(target)
	if installed == nil || withheld == "" || stackKitReleaseTag(withheld) != stackKitReleaseTag(target.Version) ||
		stackKitReleaseTag(installed.Version) == stackKitReleaseTag(target.Version) ||
		installed.PlatformOs != target.PlatformOs || installed.PlatformArch != target.PlatformArch {
		return target
	}
	return installed
}

// AddressedStackKitVersion is the version a command to the agent's node runs
// on, which is the target release unless the node keeps its own CLI
// (AddressNodeStackKitRelease). What a command may contain follows this
// version, never the target's.
func AddressedStackKitVersion(ctx context.Context, tenantID, agentID string, target stackkitrelease.Release) string {
	pin := grpcserver.StackKitReleasePinFor(target)
	node, _ := ReadNodeStackKitRelease(ctx, tenantID, agentID)
	return stackKitReleaseTag(node.addressed(pin).Version)
}

// allowedOverUnknownPlan names the operations that may reach a node whose plan
// is, or may be, older than its CLI: reads that do not compile the plan, the
// backup, the Guard's own host operations, and the removal of the homelab. Every
// other operation, including one added later, waits for the upgrade.
func allowedOverUnknownPlan(operation agentpb.StackKitOperation) bool {
	return operation == agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE || readsHomeOnly(operation) ||
		backsUpLastApply(operation) || stackkitcommand.IsGuardHostOperation(operation)
}

// readsHomeOnly names the reads that neither compile the plan nor change the
// home. The drift check is not one of them: it compiles the plan.
func readsHomeOnly(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS:
		return true
	default:
		return false
	}
}

// backsUpLastApply names the backup operations. They bring no StackSpec to the
// node and read what its last Apply left there, so neither an unfinished upgrade
// nor the age of the home stops them (D-2026-12-21-17). Activating a restore
// replaces running data and is not one of them.
func backsUpLastApply(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		return true
	default:
		return false
	}
}

// requireBootstrapLevelCutoverCLI refuses any reported installed node CLI older
// than the bootstrap-level cutover (or unreadable), regardless of target pin.
func requireBootstrapLevelCutoverCLI(installedVersion, targetVersion string) error {
	installed, target := stackKitReleaseTag(installedVersion), stackKitReleaseTag(targetVersion)
	if semver.IsValid(installed) && semver.Compare(installed, BootstrapLevelCutoverStackKitsRelease) >= 0 {
		return nil
	}
	return fmt.Errorf("%w: the node runs %s and Homelab stores bootstrap-level specs for %s; fix forward by re-provisioning the node on %s or later (or admitting the cutover runtime release for it), then run `stackkit migrate --bootstrap-level` and generate, plan and apply",
		ErrNodeStackKitPreBootstrapLevelCutover, installed, target, BootstrapLevelCutoverStackKitsRelease)
}

// StackKitsRefusesHome reports a node whose installed StackKits release refuses
// the stored description of its own home, as its last backup observation says.
// Withholding the published release protects a plan the installed one still
// executes; here there is none left, and only the newer command backs the home
// up, from its last signed Apply. The swap applies nothing to the home.
func StackKitsRefusesHome(installed, published, backupReason string) bool {
	return semver.IsValid(stackKitReleaseTag(installed)) && semver.Compare(stackKitReleaseTag(published), stackKitReleaseTag(installed)) > 0 && !PocketID3UpgradeHeld(installed, published) &&
		stackkitcommand.BackupBlockedByDescription(backupReason)
}

// ReportedStackKitsReleases reads the StackKits release a node's Guard reports
// as installed and the published one it does not run yet.
func ReportedStackKitsReleases(worker *controlplane.Worker) (installed, available string) {
	if worker == nil {
		return "", ""
	}
	raw, err := json.Marshal(worker.Resources["runtime_convergence"])
	if err != nil {
		return "", ""
	}
	var snapshot runtimeconvergence.Snapshot
	if json.Unmarshal(raw, &snapshot) != nil {
		return "", ""
	}
	if snapshot, err = runtimeconvergence.Normalize(snapshot); err != nil {
		return "", ""
	}
	for _, component := range snapshot.Components {
		if component.Name != runtimeconvergence.StackKitsRuntimeComponent {
			continue
		}
		installed = component.Version
		if component.Release != nil {
			installed = component.Release.Version
		}
		if component.UpdateAvailable != nil {
			available = component.UpdateAvailable.Version
		}
	}
	return installed, available
}

func stackKitReleaseTag(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
}

// FirstRolloutStackKitsRequest names the first rollout of a stack and the
// release that authored its INIT candidate.
type FirstRolloutStackKitsRequest struct {
	TenantID string
	OwnerID  string
	StackID  string
	AgentID  string
	JobID    string
	Release  string
}

// FirstRolloutStackKitsAdmission records, for a node whose stack never applied
// anything, the rollout's release as the target the runtime endpoint serves.
// It changes nothing for a node it cannot prove that for.
type FirstRolloutStackKitsAdmission func(ctx context.Context, request FirstRolloutStackKitsRequest) error

var firstRolloutStackKitsAdmission atomic.Pointer[FirstRolloutStackKitsAdmission]

// SetFirstRolloutStackKitsAdmission installs the admission; nil removes it.
func SetFirstRolloutStackKitsAdmission(admit FirstRolloutStackKitsAdmission) {
	if admit == nil {
		firstRolloutStackKitsAdmission.Store(nil)
		return
	}
	firstRolloutStackKitsAdmission.Store(&admit)
}

// admitFirstRolloutStackKitsRelease runs before the INIT of a rollout that has
// no current node intent. The control plane authors the INIT candidate with its
// pinned release, and an older CLI refuses a candidate of a newer schema (B3
// window m04-20261105-b3c: v0.55.19 `deviceEnrollment.mode: "person"` on the
// node's withheld v0.54.18). Withholding protects a plan an older CLI compiled;
// a stack that never applied anything has none, so its node is served the
// rollout's release and installs it before the INIT runs.
func admitFirstRolloutStackKitsRelease(ctx context.Context, jobID string, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	admit := firstRolloutStackKitsAdmission.Load()
	if admit == nil {
		return nil
	}
	return (*admit)(ctx, FirstRolloutStackKitsRequest{
		TenantID: req.TenantID, OwnerID: req.OwnerID, StackID: req.StackID, AgentID: req.AgentID,
		JobID: jobID, Release: stackKitReleaseTag(release.Receipt().Version),
	})
}

// RefusedHomeStackKitsRequest names a node whose older withheld StackKits CLI
// refused the stored StackSpec description of its own home while the published
// release is newer.
type RefusedHomeStackKitsRequest struct {
	TenantID        string
	OwnerID         string
	StackID         string
	AgentID         string
	JobID           string
	ExecutedVersion string
	Published       string
	Reason          string
}

// RefusedHomeStackKitsAdmission records StackKitsTargetSourceRefusedHome when a
// node's older withheld CLI refuses its own stored StackSpec description, so
// Guard can fetch the published CLI even when backups still pass via retained
// Apply fallback. It returns true only when it recorded the new target.
type RefusedHomeStackKitsAdmission func(ctx context.Context, request RefusedHomeStackKitsRequest) (bool, error)

var refusedHomeStackKitsAdmission atomic.Pointer[RefusedHomeStackKitsAdmission]

// SetRefusedHomeStackKitsAdmission installs the admission; nil removes it.
func SetRefusedHomeStackKitsAdmission(admit RefusedHomeStackKitsAdmission) {
	if admit == nil {
		refusedHomeStackKitsAdmission.Store(nil)
		return
	}
	refusedHomeStackKitsAdmission.Store(&admit)
}

// AdmitRefusedHomeStackKitsRelease lifts StackKits runtime withholding for a
// node whose older installed CLI directly refused its own stored StackSpec.
// It fails closed unless the executed release is older than published, the
// transition is not held by Pocket ID 3, and the reason proves the stored
// description itself was refused.
func AdmitRefusedHomeStackKitsRelease(ctx context.Context, request RefusedHomeStackKitsRequest) (bool, error) {
	if !StackKitsRefusesHome(request.ExecutedVersion, request.Published, request.Reason) {
		return false, nil
	}
	admit := refusedHomeStackKitsAdmission.Load()
	if admit == nil {
		return false, nil
	}
	request.ExecutedVersion = stackKitReleaseTag(request.ExecutedVersion)
	request.Published = stackKitReleaseTag(request.Published)
	return (*admit)(ctx, request)
}

// RefusedStoredIntentReason extracts the closed StackKits refusal reason when a
// node command failed solely because the node's installed CLI refused its own
// stored StackSpec description. Candidate validation errors, CAS conflicts, and
// unrelated failures return "".
func RefusedStoredIntentReason(operation agentpb.StackKitOperation, result *agentpb.StackKitResult) string {
	if result == nil || result.Success {
		return ""
	}
	switch operation {
	// A log read may diagnose a refused description. It cannot authorize
	// changing the installed command, even when a newer one is published.
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS:
		return ""
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		if reason := typedStackKitFailureFromResult(result).ReasonCode; stackkitcommand.BackupBlockedByDescription(reason) {
			return reason
		}
		return ""
	case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:
		stderr := strings.ToLower(result.Stderr)
		if strings.Contains(stderr, "validate init candidate") ||
			strings.Contains(stderr, "validate candidate stackspec v2") ||
			!strings.Contains(stderr, "existing intent is not cue-valid stackspec v2") {
			return ""
		}
		reason := typedStackKitFailureFromResult(result).ReasonCode
		if reason == stackkitcommand.PrivilegedRouteOwnerDecision || strings.Contains(stderr, stackkitcommand.PrivilegedRouteOwnerDecision) {
			return stackkitcommand.PrivilegedRouteOwnerDecision
		}
		if reason == "invalid_stackspec" || strings.Contains(stderr, "invalid_stackspec") {
			return "invalid_stackspec"
		}
		return ""
	default:
		return ""
	}
}

type workerReader interface {
	GetWorker(ctx context.Context, tenantID, workerID string) (*controlplane.Worker, error)
}

// UpgradeTargetCLIInstaller has a node whose own CLI cannot run its upgrade
// install the approved target CLI, and returns once the node reports it. It
// returns at once for every other node. current means that an earlier upgrade
// already brought the home to the target, so there is nothing to run. An error
// means that nothing changed on the home and that no upgrade started.
type UpgradeTargetCLIInstaller func(ctx context.Context, jobID string, req StackKitLifecycleRequest) (current bool, err error)

// withdrawUnansweredUpgrade ends the approval of an upgrade whose answer never
// arrived. The node may run it to its end; until it reports, the home counts
// as unfinished. A node that upgraded on its own CLI has no approval to end.
func withdrawUnansweredUpgrade(ctx context.Context, recorder controlplane.WorkerStackKitsTargetRecorder, jobID string, req StackKitLifecycleRequest) error {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	prior, ok, err := cliFirstTarget(recordCtx, recorder, req)
	if err != nil || !ok {
		return err
	}
	prior.Outcome, prior.JobID, prior.RecordedAt, prior.Home = controlplane.StackKitsTargetFailed, jobID, time.Time{}, ""
	return recorder.RecordWorkerStackKitsTarget(recordCtx, req.TenantID, req.AgentID, prior)
}

// cliFirstTarget reads the node's recorded target when it installed, or was to
// install, its CLI before the upgrade.
func cliFirstTarget(ctx context.Context, recorder controlplane.WorkerStackKitsTargetRecorder, req StackKitLifecycleRequest) (controlplane.WorkerStackKitsTarget, bool, error) {
	workers, ok := recorder.(workerReader)
	if !ok {
		return controlplane.WorkerStackKitsTarget{}, false, nil
	}
	worker, err := workers.GetWorker(ctx, req.TenantID, req.AgentID)
	if err != nil {
		return controlplane.WorkerStackKitsTarget{}, false, fmt.Errorf("read the node's approved StackKits target: %w", err)
	}
	prior, found := controlplane.WorkerStackKitsTargetOf(worker)
	return prior, found && prior.Source == controlplane.StackKitsTargetSourceCLIFirst && prior.Outcome != controlplane.StackKitsTargetSucceeded, nil
}

// StackKitsTargetResultField reports the requested release on the job. The
// recorded flag says whether this attempt wrote the worker's target.
const StackKitsTargetResultField = "stackkits_target"

// recordStackKitsTarget records the owner-approved governed upgrade's outcome
// as the node's StackKits target. Only a succeeded upgrade moves the runtime
// the endpoint serves the node; a failed one leaves it on the prior release,
// which the upgrade transaction restored.
func recordStackKitsTarget(ctx context.Context, recorder controlplane.WorkerStackKitsTargetRecorder, jobID string, req StackKitLifecycleRequest, result *agentpb.StackKitResult) (map[string]interface{}, error) {
	// A refused upgrade never entered a transaction. Replacing the last
	// successful target with a failed target would stop serving its bundle.
	if failure := typedStackKitFailureFromResult(result); failure.ReasonCode == StackKitReasonServiceStopped {
		if err := withdrawUnansweredUpgrade(ctx, recorder, jobID, req); err != nil {
			return nil, err
		}
		return map[string]interface{}{
			"version": strings.TrimSpace(req.TargetRelease), "outcome": "refused",
			"reason_code": failure.ReasonCode, "recorded": false,
		}, nil
	}
	version := upgradeResultVersion(result)
	if version == "" {
		version = strings.TrimSpace(req.TargetRelease)
	}
	outcome := controlplane.StackKitsTargetFailed
	if result != nil && result.Success {
		outcome = controlplane.StackKitsTargetSucceeded
	}
	record := map[string]interface{}{"version": version, "outcome": outcome, "recorded": false}
	if recorder == nil {
		return record, fmt.Errorf("the StackKits target store is not configured")
	}
	if !stackKitTargetVersionPattern.MatchString(version) {
		return record, fmt.Errorf("the StackKits upgrade names no exact release")
	}
	target := controlplane.WorkerStackKitsTarget{Version: version, Outcome: outcome, ApprovedBy: req.OwnerID, JobID: jobID}
	if outcome == controlplane.StackKitsTargetFailed {
		target.Home = failedUpgradeHomeState(result)
		// The node may already run the target CLI: keep which release the home
		// is on until an upgrade succeeded.
		prior, ok, err := cliFirstTarget(ctx, recorder, req)
		if err != nil {
			return record, err
		}
		if ok {
			target.Source, target.Previous = prior.Source, prior.Previous
		}
	}
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if err = recorder.RecordWorkerStackKitsTarget(ctx, req.TenantID, req.AgentID, target); err == nil {
			record["recorded"] = true
			return record, nil
		}
		select {
		case <-ctx.Done():
			return record, ctx.Err()
		case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
		}
	}
	return record, err
}

// approvedStackKitsUpgradeTarget is the release an owner-approved upgrade
// moves the node to: only the published one, which the runtime endpoint then
// serves. "latest" and the stable channel name it; any other release would
// compile the plan with a CLI the node never receives.
func approvedStackKitsUpgradeTarget(requested string, release stackkitrelease.Release) (string, error) {
	published := stackKitReleaseTag(release.Receipt().Version)
	switch target := strings.TrimSpace(requested); {
	case target == "" || target == "latest" || target == "channel:stable":
		return published, nil
	case stackKitReleaseTag(target) == published:
		return published, nil
	default:
		return "", fmt.Errorf("a StackKits update moves a node only to the published release %s, not %s", published, target)
	}
}

var stackKitTargetVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// failedUpgradeHomeState is what the node proved about the home in the answer
// of a failed upgrade; empty when it proved nothing.
func failedUpgradeHomeState(result *agentpb.StackKitResult) string {
	if result == nil {
		return ""
	}
	var document map[string]interface{}
	if json.Unmarshal(result.CommandResultJson, &document) == nil {
		if transaction := findUpgradeTransaction(document, 0); transaction != nil {
			return upgradeHomeState(transaction, false)
		}
	}
	if stackKitResultTimedOut(result) {
		return controlplane.StackKitsHomeUnfinished
	}
	return upgradeRefusalHomeState(typedStackKitFailureFromResult(result).ReasonCode)
}

// upgradeResultVersion is the release `stackkit upgrade --json` resolved.
func upgradeResultVersion(result *agentpb.StackKitResult) string {
	if result == nil {
		return ""
	}
	var envelope struct {
		Data struct {
			Version string `json:"version"`
			// Target names the release of an upgrade completed forward.
			Target struct {
				ReleaseVersion string `json:"releaseVersion"`
			} `json:"target"`
		} `json:"data"`
	}
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil {
		return ""
	}
	if version := stackKitReleaseTagOrEmpty(envelope.Data.Version); version != "" {
		return version
	}
	return stackKitReleaseTagOrEmpty(envelope.Data.Target.ReleaseVersion)
}

func stackKitReleaseTagOrEmpty(version string) string {
	if strings.TrimSpace(version) == "" {
		return ""
	}
	return stackKitReleaseTag(version)
}
