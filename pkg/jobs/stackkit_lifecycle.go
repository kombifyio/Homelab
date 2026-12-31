package jobs

import (
	"context"
	"crypto/ed25519"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	StackKitLifecyclePaperworkMove = "paperwork_move"
	StackKitLifecyclePlan          = "plan"
	// Internal to admitted managed Generate. It is not an operator lifecycle
	// input: it may only acquire the retained generation's attested cache.
	stackKitStepPrepareSourceGeneration   = "prepare_source_generation"
	StackKitLifecycleGenerate             = "generate"
	StackKitLifecycleApply                = "apply"
	StackKitLifecycleVerify               = "verify"
	StackKitLifecycleUpgrade              = "upgrade"
	StackKitLifecycleDriftDetect          = "drift_detect"
	StackKitLifecycleDriftReconcile       = "drift_reconcile"
	StackKitLifecycleInit                 = "init"
	StackKitLifecycleServiceStart         = "service_start"
	StackKitLifecycleServiceStop          = "service_stop"
	StackKitLifecycleServiceRestart       = "service_restart"
	StackKitLifecycleServiceLogs          = "service_logs"
	StackKitLifecycleServicePilotLogSeed  = "service_pilot_log_seed"
	StackKitLifecycleServicePilotLogClear = "service_pilot_log_clear"
	StackKitLifecycleRemove               = "remove"
	StackKitLifecycleAddressBind          = "address_bind"
	// Home network move: network_rebind re-detects the node's LAN address,
	// re-issues the signed LAN DNS custody record and re-applies the workspace
	// (`stackkit network rebind`); network_status reads the node's network facts.
	StackKitLifecycleNetworkRebind = "network_rebind"
	StackKitLifecycleNetworkStatus = "network_status"
	// StackKitLifecycleAdvancedTrustImport installs this installation's
	// Advanced issuer trust bundle on the managed host. Every managed rollout
	// runs it after init; operators may re-run it to refresh the trust.
	StackKitLifecycleAdvancedTrustImport = "advanced_trust_import"
	// StackKitLifecycleFederationHandoff is one step of the Modern Cloud-node
	// bring-up: Core relays a public document between the Home node and the
	// Cloud node. Only the managed Modern rollout dispatches it.
	StackKitLifecycleFederationHandoff = "federation_handoff"
	// The native backup operations reuse the typed BACKUP_* commands the
	// managed rollout's restore drill runs. Each binds the node-local plan it
	// acts on; restore only stages a snapshot into StackKits' isolated area.
	StackKitLifecycleBackupRun             = "backup_run"
	StackKitLifecycleBackupStatus          = "backup_status"
	StackKitLifecycleBackupConfigure       = "backup_configure"
	StackKitLifecycleBackupRestore         = "backup_restore"
	StackKitLifecycleBackupRestoreActivate = "backup_restore_activate"
	StackKitLifecycleBackupRestoreRecover  = "backup_restore_recover"
	// Sealed host delivery of the managed off-site backup target. The node
	// proves its recipient key, opens a delivery sealed to it into its own
	// custody and issues its own backup-target binding; Core never builds
	// that binding. Internal to the managed rollout and the restore renewal.
	StackKitLifecycleBackupTargetRecipient = "backup_target_recipient"
	StackKitLifecycleBackupTargetImport    = "backup_target_import"
	StackKitLifecycleBackupTargetRebind    = "backup_target_rebind"
	// Advanced Mode operator operations (ADR-0045). Each dispatches
	// capability-gated StackKits Advanced operations from the pinned
	// release's catalog: advanced_change_set creates and applies a change set
	// for the candidate StackSpec in the request body, drift_reconcile
	// reconciles through a change set, rollback runs the coordinated rollback
	// to rollback_target_ref, and restore_drill runs the native restore drill.
	StackKitLifecycleAdvancedChangeSet = "advanced_change_set"
	StackKitLifecycleRollback          = "rollback"
	StackKitLifecycleRestoreDrill      = "restore_drill"
	// StackKitLifecyclePublicTLSRepair installs the managed kombify.me origin
	// certificate (ADR-0047) on the node of a rollout that completed with
	// public TLS degraded. Its hostnames come from that rollout, never from a
	// caller.
	StackKitLifecyclePublicTLSRepair = "public_tls_repair"
	// StackKitLifecycleAIProvider lets the Private AI use case offer an
	// external OpenAI-compatible provider whose API key is a kombify Wallet
	// item: the Wallet seals the item to the node, the node binds it, and a
	// drift reconcile applies the setting in Advanced Mode. With
	// ai_provider_disable it removes the provider again.
	StackKitLifecycleAIProvider = "ai_provider"
	// StackKitLifecycleHomeTakeover brings a home the owner installed with the
	// public StackKits installer under Homelab management, in the folder it
	// lives in: it reads the home's own StackSpec, sets the Advanced target and
	// runs the managed rollout sequence on it. Only the owner's confirmation at
	// the server enqueues it.
	StackKitLifecycleHomeTakeover = "home_takeover"
	// StackKitLifecycleHomeReach switches a home that runs between "only at
	// home" and its own kombify.me address. Only the home's own route enqueues
	// it (Orchestrator.StartHomeReachChange).
	StackKitLifecycleHomeReach = "home_reach_change"
	// The steps of ai_provider. Internal to it, never an operator input.
	stackKitStepHostDeliveryRecipient = "host_delivery_recipient"
	stackKitStepWalletItemImport      = "wallet_item_import"
	stackKitStepAIProviderSetup       = "ai_provider_setup"
	// The steps of a workload relocation (JobTypeWorkloadRelocation). Each
	// runs on one of the move's two nodes; never an operator input.
	stackKitStepRelocatePlan    = "relocate_plan"
	stackKitStepRelocateCheck   = "relocate_check"
	stackKitStepRelocateDrain   = "relocate_drain"
	stackKitStepRelocateUndrain = "relocate_undrain"
	stackKitStepRelocateSend    = "relocate_send"
	stackKitStepRelocateReceive = "relocate_receive"
	stackKitStepRelocateStatus  = "relocate_status"
	stackKitStepRelocateAbort   = "relocate_abort"
	// stackKitStepApplicationTransfer runs one closed step of a native
	// application move (STACKKIT_OPERATION_APPLICATION_TRANSFER).
	stackKitStepApplicationTransfer = "application_transfer"

	// defaultStackKitNodeWorkspace is where Homelab installs a home. A home
	// installed elsewhere is addressed by its stack's recorded folder.
	defaultStackKitNodeWorkspace = nodehome.DefaultWorkspace
	stackKitReadCommandTimeout   = 5 * time.Minute
	stackKitWriteCommandTimeout  = 12 * time.Minute
	stackKitBackupCommandTimeout = 15 * time.Minute
	// StackKits gives a trial 10 minutes with its image download and 2 more to
	// remove it.
	stackKitTrialCommandTimeout = 13 * time.Minute
	// StackKits gives a restore activation 30 minutes (a full snapshot, the copies
	// and the restart of the applications) and then up to 10 to take a failed one
	// back. Ending it earlier leaves the applications stopped.
	stackKitRestoreActivationCommandTimeout = 45 * time.Minute
	// An Advanced change stages the data of the home, so its length depends on
	// their size, and StackKits bounds each of its phases itself. It first takes
	// back an interrupted earlier one, and a failed one runs its rollback inside
	// the same command. Ending it earlier would only interrupt it. The change
	// itself gets advancedChangeTimeoutSeconds where its Guard admits that.
	stackKitAdvancedMutationCommandTimeout = stackkitcommand.MaxCommandTimeout
	// An upgrade downloads two release archives of about 220 MB inside its
	// command, and the CLI bounds the completion of an interrupted one at 90
	// minutes. Ending it earlier would interrupt it again. On a slow line it can
	// take longer; the owner is then told to continue it
	// (StackKitReasonUpgradeUnfinished).
	stackKitUpgradeCommandTimeout = stackkitcommand.MaxCommandTimeout
	// managedOriginCertificateBudget covers one CSR request, the Cloudflare
	// issuance and one install, each bounded by the result grace.
	managedOriginCertificateBudget = 2*managedStackKitResultGrace + 60*time.Second

	// Managed rollout commands share one product budget which must terminate,
	// collect target diagnostics, and leave persistence headroom before the
	// visible managed-provision acceptance deadline. The same execution budget
	// is sent to the agent, so a timed-out command cannot keep mutating after the
	// control-plane job has failed.
	managedStackKitInitTimeout     = 30 * time.Second
	managedStackKitGenerateTimeout = 60 * time.Second
	managedStackKitPlanTimeout     = 45 * time.Second
	managedStackKitResultGrace     = 10 * time.Second
	managedStackKitDispatchMargin  = 5 * time.Second
	stackKitCommandResultGrace     = 30 * time.Second

	// managedStackKitApplyBudget is what `stackkit apply` alone may run on the
	// node. A first apply on a cold node pulls every image of the Cloud core and
	// then waits for two readiness gates that StackKits bounds at five minutes
	// each, so the 4-minute share this replaced killed a healthy apply at seven
	// minutes, mid-change. It is the write-command timeout, so a retried apply
	// and the managed rollout grant the node the same time.
	managedStackKitApplyBudget = stackKitWriteCommandTimeout
	// ownServerStackKitApplyBudget is the same apply on a server the person
	// owns. Its line and its disk are theirs: two gigabytes of images take a
	// quarter of an hour at 16 Mbit/s, so the managed budget ended healthy first
	// set-ups halfway. An apply that got stuck still ends after three silent
	// minutes on the node (stackKitApplySilenceLimit), and the authority window
	// is checked before the effect starts, as for an upgrade.
	ownServerStackKitApplyBudget = 60 * time.Minute
	// managedStackKitApplyAllowance is one apply's own deadline: its budget and
	// result grace. Nothing before apply can shrink it; only a closer job
	// deadline does.
	managedStackKitApplyAllowance = managedStackKitApplyBudget + managedStackKitResultGrace
	// managedStackKitConvergenceWait is the longest the pre-apply phase waits
	// for the Guard's runtime to converge: every retry after the first attempt
	// waits one interval (typedStackKitRuntimePendingMaxAttempts).
	managedStackKitConvergenceWait = (typedStackKitRuntimePendingMaxAttempts - 1) * typedStackKitRuntimePendingRetryInterval
	// managedStackKitPreApplyTimeout is the ONE deadline the whole pre-apply
	// phase shares: init, trust import, address bind, generate and plan, their
	// convergence waits and retries. It covers the legitimate worst case, one
	// full convergence wait plus the init, generate and plan budgets with their
	// result graces, and no command may borrow from the apply allowance. It is
	// also the cap of any single pre-apply command, which is then bounded by
	// what is left of the shared deadline.
	managedStackKitPreApplyTimeout = managedStackKitConvergenceWait + managedStackKitInitTimeout + managedStackKitGenerateTimeout + managedStackKitPlanTimeout + 3*managedStackKitResultGrace + managedStackKitDispatchMargin
	// typedStackKitSequenceTimeout is the managed sequence: the shared pre-apply
	// deadline and one apply allowance.
	typedStackKitSequenceTimeout = managedStackKitPreApplyTimeout + managedStackKitApplyAllowance
	// managedStackKitAuthorityMargin is the least slack the apply command, with
	// its result grace, keeps inside its own command authority window.
	managedStackKitAuthorityMargin = 2 * time.Minute
)

// The apply command and its result grace must end inside its own authority
// window (agentcontrol.CommandAuthorityLifetime, counted from that command's
// enqueue) with the margin to spare. A budget that breaks this does not
// compile.
const _ = uint64(agentcontrol.CommandAuthorityLifetime - managedStackKitApplyBudget - managedStackKitResultGrace - managedStackKitAuthorityMargin)

// managedStackKitApplyAllowances is what every apply of a managed sequence
// keeps for itself: one for the node, and Modern adds the Cloud node's own.
func managedStackKitApplyAllowances(modern bool) time.Duration {
	if modern {
		return 2 * managedStackKitApplyAllowance
	}
	return managedStackKitApplyAllowance
}

// managedStackKitSequenceBudget is the whole managed sequence: Modern adds the
// Cloud node's bring-up and its own apply, and an origin certificate adds its
// own request, issuance and install. Subtracting managedStackKitApplyAllowances
// leaves the shared pre-apply deadline.
func managedStackKitSequenceBudget(modern, originCertificate bool) time.Duration {
	budget := typedStackKitSequenceTimeout
	if modern {
		budget = modernStackKitSequenceTimeout
	}
	if originCertificate {
		budget += managedOriginCertificateBudget
	}
	return budget
}

func managedStackKitOperationTimeout(operation string) time.Duration {
	switch operation {
	case StackKitLifecycleApply:
		return managedStackKitApplyBudget
	case stackKitStepHomeRestore:
		return stackkitcommand.MaxCommandTimeout
	case StackKitLifecycleInit, StackKitLifecycleAdvancedTrustImport, StackKitLifecycleAddressBind,
		StackKitLifecycleGenerate, StackKitLifecyclePlan,
		StackKitLifecycleFederationHandoff, StackKitLifecycleBackupTargetRecipient, StackKitLifecycleBackupTargetImport,
		stackKitStepHostDeliveryRecipient, stackKitStepWalletItemImport, stackKitStepAIProviderSetup, stackKitStepHostSSHApply,
		stackKitStepHomeRestoreRecipient:
		// Pre-apply commands share one cap instead of per-command caps: those
		// made a healthy first-run init fail while it populated its release
		// cache. Each is bounded by what is left of the shared pre-apply
		// deadline, so a slow one cannot eat the apply allowance.
		return managedStackKitPreApplyTimeout
	case stackKitStepRelocatePlan, stackKitStepRelocateCheck, stackKitStepRelocateStatus, stackKitStepRelocateAbort:
		return stackKitReadCommandTimeout
	case stackKitStepRelocateDrain, stackKitStepRelocateUndrain:
		return stackKitRelocationDrainTimeout
	case stackKitStepRelocateSend, stackKitStepRelocateReceive, stackKitStepApplicationTransfer:
		return stackKitRelocationTransferTimeout
	default:
		return 0
	}
}

// StackKitLifecycleRequest is the closed operator-facing lifecycle input.
// It deliberately has no argv, environment, binary path, or shell command.
type StackKitLifecycleRequest struct {
	Connector   *ApplicationConnectorBinding
	Application *ApplicationLifecycleBinding
	// OwnApplication is one own-application lifecycle step (own_application).
	OwnApplication     *OwnApplicationRequest
	StackID            string
	StackKitInstanceID string
	TenantID           string
	OwnerID            string
	AgentID            string
	NodeID             string
	// NodeRef is the StackKits node the addressed agent owns. Only a
	// multi-node kit reads it; it picks that node's Site and channel.
	NodeRef string
	// ManagedRuntimeLeaseID is derived from the approved canonical server at
	// enqueue, never from an operator input. Generate revalidates this lease
	// before the managed Inventory producer may replace its process pin.
	ManagedRuntimeLeaseID  string
	ManagedRuntimeServerID string
	// PaperworkMoveServerID is derived from the approved worker at enqueue;
	// it binds the current backend operate permit and is never an HTTP input.
	PaperworkMoveServerID string
	// MonitoringServerID is the server a monitoring_reconcile converges; the
	// worker route sets it from the reporting Guard's own server.
	MonitoringServerID string
	// MonitoringNodeRef is the node own applications of that server run on.
	MonitoringNodeRef string
	Operation         string
	TargetRelease     string
	DryRun            bool
	Offline           bool
	OwnerApproved     bool
	// AfterUpdateRead marks the verify Homelab starts itself after an update. It
	// asks at its start whether the home still wants it (AfterUpdateReadWanted).
	AfterUpdateRead  bool
	WorkingDirectory string
	// SpecPath is a relative canonical StackSpec path inside WorkingDirectory.
	// Deploy binds this to the v2 document already materialized by the pinned
	// generator; operator lifecycle calls default to the StackSpec the stack's
	// last managed rollout applied (ApplyStackKitRolloutDefaults).
	SpecPath          string
	StackName         string
	Domain            string
	ExpectedSpecHash  string
	CandidateSpecJSON []byte

	// Retained in server-owned Wizard checkpoints for recovery after the desired
	// spec CAS. Public lifecycle HTTP inputs have a separate closed type.
	WikiInstallAdmission string `json:"wiki_install_admission,omitempty"`
	// OriginHosts are the certificate hostnames a public_tls_repair installs,
	// taken from the degraded rollout at enqueue.
	OriginHosts []string

	// managedBackupDelivery is set only by a managed rollout whose plan selects
	// the off-site backup capability. The node then issues its own binding: the
	// rollout runs generate with a channel-only Inventory, delivers the sealed
	// credentials, and generates again without an Inventory so the node's
	// binding survives. It is neither an operator input nor a wire field.
	managedBackupDelivery ManagedBackupTargetDelivery
	// remoteCopy is set only by a backup job: the store it delivers comes with
	// the owner's plan and holds copies under this policy.
	remoteCopy *RemoteCopyPolicy
	// originCertificate is set only by a managed kombify.me rollout: the
	// certificate is requested, issued and installed before apply (ADR-0047).
	// It is neither an operator input nor a wire field.
	originCertificate *managedOriginCertificate
	// ownServer is set only by a rollout onto a server the person owns; its
	// Apply gets ownServerStackKitApplyBudget. Not an operator input.
	ownServer bool
	// joinedAppSignIn is set only by a managed rollout of a server in a
	// homelab with an Authority on another server: the Authority registers
	// the sign-in of its applications before Apply. Not an operator input.
	joinedAppSignIn *joinedAppSignIn

	// inspectCurrentIntent is set only by an admitted exact deploy recovery.
	// It is not an operator input or a wire field: PLAN obtains the existing
	// document's CUE-normalized hash before INIT attempts a replacement.
	inspectCurrentIntent bool
	// routingAdditionalDomains is set only by an exact-routing rollout adding
	// custom domains beside an already set-up home's primary address
	// (platform-do1401). The current-intent PLAN hash authorizes INIT only when
	// any observed node baseline differs solely in routes.*.addresses.
	routingAdditionalDomains bool
	// privilegedRouteSettlement is set only by an admitted exact rollout retry
	// whose candidate is the owner's settlement of a stack saved before the
	// owner opt-in rule. Its current-intent PLAN must stop for exactly that
	// decision; a node intent that plans is never replaced by it.
	privilegedRouteSettlement bool
	// earlierSettlements are the choices sent before this one, whose rollouts
	// did not finish: one of them may already be the node's StackSpec.
	earlierSettlements [][]byte
	// legacySourceSpecJSON holds the stack's pre-generation canonical StackSpec
	// (before controller target upgrades, telemetry injection, or prefix binding)
	// and legacyPreBindSpecJSON holds the post-migration, pre-address-bind
	// canonical document so a refused legacy node intent can settle its exact
	// pre-transformation target before CAS upgrading to terramate.
	legacySourceSpecJSON            []byte
	legacyPreBindSpecJSON           []byte
	legacyInitSettlementCandidates  [][]byte
	legacyBoundSettlementCandidates [][]byte
	// sourceGenerationInspection is set only by managed Generate preparation;
	// operator inputs and persisted lifecycle payloads cannot set it.
	sourceGenerationInspection bool
	// modern is set only by the managed Modern rollout: the Cloud node's agent
	// and the fabric authority. It is not an operator input.
	modern *modernRolloutSeam
	// OwnerEmail is the stack Owner's signed-in account email, sent with init
	// only. StackKits requires it for a fresh local Owner (the PocketID owner).
	OwnerEmail string
	// StackKit selects the local execution binding. Apply refuses to guess it:
	// "Apply never infers that a planned target is this machine: the owner
	// names the exact Site, node, and channel this process owns, and anything
	// else stays unadmitted" (StackKits cmd/stackkit/commands/apply.go:71).
	StackKit      string
	InventoryJSON []byte
	ServiceKey    string
	LogTail       int32
	LogCursor     string
	PilotSeedID   string
	ServiceID     string
	// DurableJobID and ServiceActionDigest contain only derived, non-secret
	// idempotency material. The raw HTTP key is never persisted.
	DurableJobID        string
	ServiceActionDigest string
	// ServiceActionAttempt orders owner-confirmed continuations of a
	// single action independently of the worker clock.
	ServiceActionAttempt int32
	RILOperation         *RILOperationBinding
	WizardExtend         *WizardExtendBinding
	WorkloadRef          string
	AddressPrefix        string
	BoundSpecPath        string
	// SnapshotAnchorID names the snapshot a staged backup restore reads.
	SnapshotAnchorID string
	// ScheduledRestoreCheck marks the restore_drill Homelab repeats by itself
	// (Orchestrator.StartRestoreCheck). It is not an operator input.
	ScheduledRestoreCheck bool
	// RestoreCheckRequestedBy is who asked for such a test between two of the
	// schedule: person:<owner>, agent_instance:<id> or delegated:<owner>. It is a
	// record in the job, decides nothing and is not an operator input.
	RestoreCheckRequestedBy string
	// UndoneChangeID is the job of the change set a rollback undoes when it was
	// asked for as undoing the server's last change (Orchestrator.UndoLastChange),
	// and ChangeUndoRequestedBy who asked, as in RestoreCheckRequestedBy. Neither
	// is an operator input.
	UndoneChangeID, ChangeUndoRequestedBy string
	// RestoreBackupTakenAt is the time of the backup a restore activation takes
	// live when it was asked for as restoring the server, and UndoneRestoreID the
	// job of the restore it undoes (Orchestrator.StartServerRestore). Such a job
	// carries one of them and ServerRestoreRequestedBy, who asked, and stages the
	// copy itself. None is an operator input.
	RestoreBackupTakenAt, UndoneRestoreID, ServerRestoreRequestedBy string
	// RestoreOperationID names the restore operation backup_restore_abandon closes.
	RestoreOperationID string
	// HomeReach is where the applications of the home open after a
	// home_reach_change: away or home. HomeReachGiveUp first takes back a change
	// that did not finish.
	HomeReach       string
	HomeReachGiveUp bool
	// HomeReachID names the change on record; HomeReachBefore is the state an
	// earlier try left it in, "" for a new one.
	HomeReachID, HomeReachBefore string
	// homeReachStep is the step one command of that job runs, set at dispatch.
	homeReachStep string
	// SelfStartedJobID is the id Homelab chose for a job it starts by itself: such
	// a test, closing what one left open, or undoing a change. It is not part of
	// the payload.
	SelfStartedJobID string
	// BackupSurvivalReceipt optionally carries a Guard G backup survival
	// receipt or bound survival envelope to join with Guard A recovery proof.
	BackupSurvivalReceipt       []byte
	RestoreResultID             string
	ActivationOperationID       string
	RestorePlanHash             string
	RestoreIdempotencyKeySHA256 string
	// SealedDelivery is one sealed host delivery envelope (ciphertext only) for
	// backup_target_import or backup_target_rebind. It is set at dispatch and
	// never persisted in a job payload.
	SealedDelivery []byte
	// DeliveryTenantRef is the tenant the sealed delivery is addressed to.
	DeliveryTenantRef string
	// RecipientChallenge is the fresh value backup_target_recipient and
	// host_delivery_recipient echo.
	RecipientChallenge string
	// DeliveryAuthorityKey and DeliveryAuthorityKeyID are the kombify
	// Wallet's public delivering key the node pins at host_delivery_recipient.
	// Set at dispatch, never persisted.
	DeliveryAuthorityKey   string
	DeliveryAuthorityKeyID string
	// ModernHomeAgentID is the Home server's agent of a Modern Homelab backup
	// job: the Cloud member's recipient statement is countersigned there
	// before anything is sealed to it, and the restore test of the Cloud server
	// is approved there. Set by the backup node resolver at dispatch, or by the
	// admission of such a test, and never an operator input.
	ModernHomeAgentID string `json:"-"`
	// AIProviderBaseURL and WalletItemID name the external AI provider and
	// the Wallet item holding its API key for ai_provider. WalletItemRotate
	// delivers a rotated item, which replaces the version the node holds;
	// AIProviderDisable removes the provider.
	AIProviderBaseURL string
	WalletItemID      string
	WalletItemRotate  bool
	AIProviderDisable bool
	registryItem      string
	registryProduct   string
	// AdvancedTrustBundle is the installation's canonical public
	// stackkit.advanced-trust-bundle/v1, set at dispatch for
	// advanced_trust_import only and never persisted in a job payload.
	AdvancedTrustBundle []byte
	// RollbackTargetRef is the sha256 executor-state snapshot id or change-set
	// id a rollback returns to.
	RollbackTargetRef string
	// RollbackFromSpecSHA256 is the digest of the saved setup at the Owner's
	// approval of a rollback, set at enqueue, never by a caller. Only that setup
	// is replaced once the server is back.
	RollbackFromSpecSHA256 string
	// Handoff* carry one federation_handoff step: the closed step name, its
	// references, and the public document the previous step produced.
	HandoffStep     string
	HandoffRef      string
	HandoffRef2     string
	HandoffDocument []byte
	// Relocation* carry one step of a workload relocation: the Coolify
	// projects, the secret-free plan, the source's share address and the
	// destination's domain switches. Set by the relocation job only.
	RelocationProjects      []string
	RelocationResourceUUIDs []string
	RelocationTransferID    string
	RelocationPlanJSON      []byte
	RelocationSourceAddress string
	RelocationSetDomains    []string
	// ApplicationTransferJSON is one closed native transfer step request and
	// ApplicationTransferCapability the receive or retire capability it
	// carries. Set by the native relocation job at dispatch, never persisted.
	ApplicationTransferJSON       []byte
	ApplicationTransferCapability []byte
	// UseCase, ApplicationVersion, ApplicationDigest and AcceptUntested carry
	// one application_update: the catalog use case whose one application
	// moves, the exact release tag and manifest digest, and the owner's
	// acknowledgement that the release is untested.
	UseCase            string
	ApplicationVersion string
	ApplicationDigest  string
	AcceptUntested     bool
	// ApplicationComponentRef names the database or cache of that application
	// whose data moves to ApplicationVersion instead (guided database move);
	// always approved by the owner. Empty for the application itself.
	ApplicationComponentRef string
	// ApplicationTestFault (verify | rollback) is set only for a named test
	// identity in its test tenant: the issued capability names it and the
	// node fails the update (verify) or also its rollback (rollback) on
	// purpose. Empty for every real update.
	ApplicationTestFault string
	// ApplicationReleaseStep (rollback | finalize) and ApplicationOperationID
	// close the release operation an earlier application_update returned: the
	// node rolls it back to a finalized end or removes its retained data.
	// Empty for the update itself.
	ApplicationReleaseStep string
	ApplicationOperationID string
	// AutomaticPolicyAuthorized marks an application_update the tenant's
	// automatic update policy authorized instead of an Owner. It is never
	// derived from, and never sets, OwnerApproved: exactly one of the two is
	// true. AutomaticPolicyClaimID names the policy claim row that fences the
	// update; ExpectedOldPlatformManifestDigest and AutomaticExecuteBefore
	// (RFC 3339) are the claim's old-manifest and expiry fence, rechecked
	// against the claim at dispatch and signed into the capability. Persisted.
	AutomaticPolicyAuthorized         bool
	AutomaticPolicyClaimID            string
	ExpectedOldPlatformManifestDigest string
	AutomaticExecuteBefore            string
	// automaticClaim is the claim VerifyAndDispatchClaim returned for this
	// dispatch; never persisted.
	automaticClaim *appupdateauthority.PolicyClaim
	// applicationReleaseCapability is the application-release.update
	// capability issued for this one update at dispatch; never persisted.
	applicationReleaseCapability []byte
	// renewCapability issues that capability again after a wait for a busy
	// server; never persisted.
	renewCapability func(ctx context.Context) ([]byte, error)
	// DecisionPrincipal is set only by the operator route, with the feature
	// flag stackkit_decision_receipt on and only for a first-slice operation
	// (restore activation, Advanced change set): the acting principal
	// (<person|agent_instance>:<id>) the platform's decision is filed for.
	// It puts the request on the decision receipt path; persisted.
	DecisionPrincipal string
	// decisionReceipt is the checked compact receipt for the one command
	// that carries it. Set at dispatch, never persisted.
	decisionReceipt string
}

// AdvancedIssuer is the installation's Advanced capability issuer as seen by
// lifecycle dispatch: the public trust bundle every managed host imports, and
// the record of which local Owner each host bound it to.
type AdvancedIssuer interface {
	TrustBundle() []byte
	RecordTrustBinding(context.Context, advancedissuer.TrustBinding) error
	// TrustBindingFor returns the Owner and stack a deployment's host bound
	// the trust to; Issue mints one capability for one Advanced operation.
	TrustBindingFor(ctx context.Context, tenantID, deploymentID string) (advancedissuer.TrustBinding, error)
	Issue(context.Context, advancedissuer.Request) (advancedissuer.Capability, error)
}

// StackKitCommandSender is implemented by grpcserver.Server. Keeping the job
// handler on this narrow seam prevents the operator route from reaching the
// generic agent command queue.
type StackKitCommandSender interface {
	SendStackKitCommand(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error)
}

type tenantStackKitCommandSender interface {
	SendStackKitCommandForTenant(context.Context, string, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error)
}

// PrivilegedRouteSettlements is the record of the owner's choice for a refused
// StackSpec, kept beside the stored one until the server applied it.
type PrivilegedRouteSettlements interface {
	// EarlierPrivilegedRouteSettlements returns the choices sent before the one
	// this job carries, and refuses a job whose choice was replaced.
	EarlierPrivilegedRouteSettlements(ctx context.Context, tenantID, stackID, jobID string) ([]map[string]any, error)
	// CommitPrivilegedRouteSettlement makes the choice this job applied the
	// stored StackSpec.
	CommitPrivilegedRouteSettlement(ctx context.Context, tenantID, stackID, jobID string, binding StackKitRolloutBinding) error
}

type StackKitLifecycleConfig struct {
	ConnectorAuthorize func(context.Context, StackKitLifecycleRequest) error
	// HomeGraph holds the latest home graph per owner; the home graph sync run
	// reads it and stores the node's answer.
	HomeGraph controlplane.HomeGraphStore
	// KeepOwnApplicationRecipe keeps what a created own application proved, for
	// the given StackKits version. Nil keeps nothing.
	KeepOwnApplicationRecipe func(context.Context, StackKitLifecycleRequest, string) error
	ApplicationAuthorize     func(context.Context, string, string, string) error
	ServiceRuntimeAuthorize  func(context.Context, StackKitLifecycleRequest, string) error
	Services                 interface {
		controlplane.ServiceRuntimeStore
		controlplane.ServiceEventWriter
		controlplane.ServiceEventReader
	}
	ManagedStackKitInventory ManagedStackKitInventoryBuilder
	ManagedAddressAuthority  ManagedAddressAuthority
	Sender                   StackKitCommandSender
	AdvancedIssuer           AdvancedIssuer
	// RestoreChecks admits a scheduled restore test right before it writes its
	// copy. Without it no scheduled test runs.
	RestoreChecks RestoreCheckGate
	// AfterUpdateReadWanted says whether the home still runs, nothing else works
	// on it and its applications are still unread. Nil wants none.
	AfterUpdateReadWanted func(ctx context.Context, req StackKitLifecycleRequest, jobID string) (bool, error)
	// AppUpdateAuthority rechecks and consumes the policy claim of an
	// automatic application_update at dispatch and records its outcome. Nil
	// refuses every automatic update.
	AppUpdateAuthority appupdateauthority.LifecycleStore
	// BackupSurvivalOwnerKey resolves the trusted Ed25519 Owner public key of
	// the stack's node when verifying Guard G backup survival receipts. When
	// nil, ManagedStackKitInventory's BackupDelivery is queried if it
	// implements ManagedBackupOwnerKeyProvider.
	BackupSurvivalOwnerKey func(ctx context.Context, tenantID, stackID string) (ed25519.PublicKey, error)
	// OriginCertificates re-issues the managed kombify.me origin certificate
	// when a change set changes the route set.
	OriginCertificates *originca.Service
	// WalletHostDelivery seals a kombify Wallet item to a node for
	// ai_provider. Nil fails that operation closed.
	WalletHostDelivery    WalletHostDelivery
	CustomerRegistryRenew CustomerRegistryRenewal
	CustomerRegistrySpec  func(context.Context, StackKitLifecycleRequest) ([]byte, error)
	// MeRegistration returns the writer of the home's own kombify.me
	// registration, nil for a home without one.
	MeRegistration      func(context.Context, StackKitLifecycleRequest) (MeRegistrationWriter, error)
	CommitSpecCanonical func(context.Context, StackKitLifecycleRequest, []byte) error
	// BindLocalJoinSpec rechecks the approved nodes and persists the child zone before INIT.
	BindLocalJoinSpec func(context.Context, HomelabIdentityJoinRequest) ([]byte, error)
	// SavedSpec returns the setup a node's spec hash names, when this homelab
	// saved it itself, and without a hash the newest saved one that names the
	// home's sign-in key. Nil recognizes none.
	SavedSpec func(context.Context, StackKitLifecycleRequest, string) ([]byte, error)
	// SavedSetupAtAddress reports whether the document a node holds is a setup
	// this homelab saved, at the home's address: a rollout binds the address and
	// the additional domains after the setup was saved, and an update on the
	// server can have opened its applications away from home. The sign-in key has
	// to be the one known here, if any is. Nil recognizes none.
	SavedSetupAtAddress func(context.Context, StackKitLifecycleRequest, []byte) (bool, error)
	// PrivilegedRouteSettlements holds the owner's choice while its rollout
	// runs. Nil refuses every settlement.
	PrivilegedRouteSettlements PrivilegedRouteSettlements
	CommitRollbackTarget       func(context.Context, StackKitLifecycleRequest, string, []byte) error
	// RestoreRolledBackSetup saves the setup a verified rollback took the server
	// back to as the desired one. It returns why it kept the saved setup
	// instead, or "" when the saved setup is the one the server runs.
	RestoreRolledBackSetup func(context.Context, StackKitLifecycleRequest) (string, error)
	// AdmitChangeUndo refuses to undo a change that is no longer the server's last
	// one or whose earlier state may not fit the applications' data, for the job
	// with the given id. Nil refuses every undo.
	AdmitChangeUndo func(context.Context, StackKitLifecycleRequest, string) error
	// AdmitServerRestore refuses to restore a server, or to undo its last restore,
	// when the records no longer allow it, for the job with the given id, and says
	// what the restore works from. Nil refuses every such restore.
	AdmitServerRestore func(context.Context, StackKitLifecycleRequest, string) (ServerRestoreSource, error)
	// AdmitHomeTakeover refuses a takeover whose home is no longer the one the
	// owner confirmed, or that the given StackKits version may not take over.
	// Nil refuses every takeover.
	AdmitHomeTakeover func(context.Context, StackKitLifecycleRequest, string) error
	// CommitTakenOverSpec saves the StackSpec of a home the owner confirmed as
	// the stack's desired setup before the first rollout into it, and returns
	// the Wiki admission of that commit. Nil refuses every takeover.
	CommitTakenOverSpec func(context.Context, StackKitLifecycleRequest, []byte) (string, error)
	// HomeReachSetup checks that the setup a home reports is the saved one at
	// its own or another address, and with commit saves it in its place. It
	// returns the address the setup names. Nil refuses every home_reach_change.
	HomeReachSetup func(ctx context.Context, req StackKitLifecycleRequest, setup []byte, commit bool) (string, error)
	// HomeReachEnded records how that change ended. Until it did, nothing else
	// changes the home.
	HomeReachEnded func(ctx context.Context, req StackKitLifecycleRequest, state, reason string) error
	// IdentityJoinWallet stores a joined server's sign-in client secret in the
	// homelab's Wallet for host delivery. Nil fails the join closed.
	IdentityJoinWallet HomelabIdentityJoinWallet
	// JoinedAppSignIn resolves the homelab's Authority for a deploy on another
	// server, so the Authority registers the sign-in of its applications
	// before Apply. Nil skips that step.
	JoinedAppSignIn JoinedAppSignInResolver
	// HomeRestore carries out a restore its Owner started before the rollout of
	// the home's new server. Nil runs every deploy as a new home.
	HomeRestore HomeRestoreAuthority
	// ModernMember reads, when the member join job runs, the configuration
	// the link renewal runs with: the link rows, both nodes' agents and the
	// Cloud's address (brief S6a2). Nil refuses the member variant.
	ModernMember func() *ProvisionConfig
	// TransferRelay mints single-use HTTPS ciphertext relay slots for native
	// application relocations when either node lacks a directly routable IP.
	TransferRelay TransferRelay
	// RelocatedPlacements saves the new place of an application that moved
	// between the two servers of one Modern Homelab. Nil refuses such a move.
	RelocatedPlacements RelocatedPlacementStore
	// StackKitsTargets records the node's StackKits target after an
	// owner-approved governed upgrade.
	StackKitsTargets controlplane.WorkerStackKitsTargetRecorder
	// InstallUpgradeTargetCLI runs before an approved governed upgrade.
	InstallUpgradeTargetCLI UpgradeTargetCLIInstaller
	// DecisionLedger and DecisionServers serve the decision receipt path
	// (stackkit_decision_receipt). Nil refuses that path; nothing else reads
	// them.
	DecisionLedger  StackKitDecisionLedger
	DecisionServers StackKitDecisionServers
	// decisionTrack shows a decision's state on the running job; set by the
	// job runner, never configured.
	decisionTrack decisionTracker
	// serverBusy shows on the running job that a change waits for the server
	// (whenServerIdle); set by the job runner. Without it a busy server refuses
	// at once.
	serverBusy      func(step string)
	releaseResolver func() (*stackkitrelease.Release, error)
}

func stackKitLifecycleTimeout(operation agentpb.StackKitOperation) int32 {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION,
		agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_REBIND,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_ADOPT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_SYNC,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR,
		agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE:
		return int32(stackKitWriteCommandTimeout / time.Second)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL:
		// The managed restore drill's per-step budget.
		return int32(stackKitBackupCommandTimeout / time.Second)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		return int32(stackKitRestoreActivationCommandTimeout / time.Second)
	// A public upgrade bounds each of its phases itself. The 12-minute write
	// budget killed an upgrade mid-Apply and left the node's lifecycle journal
	// claimed (window m04-20261101-b3u).
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return int32(stackKitUpgradeCommandTimeout / time.Second)
	// The create step takes back an interrupted earlier change first.
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK:
		return int32(stackKitAdvancedMutationCommandTimeout / time.Second)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE:
		return int32(applicationUpdateCommandTimeout / time.Second)
	// It applies the whole home on the person's own server, twice when it first
	// takes an open change back.
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE:
		return int32(ownServerStackKitApplyBudget / time.Second)
	default:
		return int32(stackKitReadCommandTimeout / time.Second)
	}
}

// IsStackKitObservationOperation reports the lifecycle operations that only
// read the deployment. Their failure never changes the stack status.
func IsStackKitObservationOperation(operation string) bool {
	switch strings.ToLower(strings.TrimSpace(operation)) {
	case StackKitLifecyclePlan, StackKitLifecycleVerify, StackKitLifecycleDriftDetect,
		StackKitLifecycleServiceLogs, StackKitLifecycleNetworkStatus, StackKitLifecycleBackupStatus,
		StackKitLifecycleMonitoringReconcile, StackKitLifecycleApplicationSetupPreview:
		return true
	default:
		return false
	}
}

// ChangesNothingOnHome reports a job that only reads the home or copies it. It
// may run at any later time: it neither changes nor stops anything the owner
// uses. A job type or operation it does not know counts as a change.
func ChangesNothingOnHome(jobType JobType, payload, result map[string]any) bool {
	switch jobType {
	case JobTypeDriftCheck, JobTypeBackup, JobTypeModernLinkRenew:
		return true
	case JobTypeStackKitLifecycle:
	default:
		return false
	}
	operation := strings.ToLower(strings.TrimSpace(stringFromInterface(payload["operation"])))
	switch operation {
	case StackKitLifecycleBackupRun, StackKitLifecycleApplicationInspect, StackKitLifecycleApplicationVerify,
		StackKitLifecycleApplicationConnectorVerify:
		return true
	case StackKitLifecycleApplicationConnector:
		// Once its command left, the job only looks for the outcome.
		dispatched, _ := result["connector_dispatch_intent"].(bool)
		return dispatched
	}
	return IsStackKitObservationOperation(operation) || applicationStackRead(operation) || OwnApplicationKeepsNothing(operation, payload) ||
		boolFromInterface(payload["dry_run"])
}

// IsStackKitBackupOperation reports the native backup operations.
func IsStackKitBackupOperation(operation string) bool {
	switch strings.ToLower(strings.TrimSpace(operation)) {
	case StackKitLifecycleBackupRun, StackKitLifecycleBackupStatus,
		StackKitLifecycleBackupConfigure, StackKitLifecycleBackupRestore,
		StackKitLifecycleBackupRestoreActivate, StackKitLifecycleBackupRestoreRecover:
		return true
	default:
		return false
	}
}

func IsStackKitServiceLifecycleOperation(operation string) bool {
	switch strings.ToLower(strings.TrimSpace(operation)) {
	case StackKitLifecycleServiceStart, StackKitLifecycleServiceStop,
		StackKitLifecycleServiceRestart, StackKitLifecycleServiceLogs,
		StackKitLifecycleServicePilotLogSeed, StackKitLifecycleServicePilotLogClear:
		return true
	default:
		return false
	}
}
