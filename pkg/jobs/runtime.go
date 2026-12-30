package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
)

const (
	DefaultBasementKitRef = "basement-kit"
	DefaultCloudKitRef    = "cloud-kit"

	providerLocal = "local"
	providerCloud = "cloud"

	stackRoleMain = "main"

	metadataKeyStackID              = "stack_id"
	metadataKeyServerMode           = "server_mode"
	metadataKeyRuntimeLane          = "runtime_lane"
	metadataKeyRuntimeOfferingID    = "runtime_offering_id"
	metadataKeyProviderID           = providercatalog.ProviderIDField
	metadataKeyLeaseProvider        = providercatalog.LegacyLeaseProviderField
	metadataKeyProviderRegion       = "provider_region"
	metadataKeyIONOSDatacenter      = "ionos_datacenter"
	metadataKeySimulateProviderID   = providercatalog.LegacySimulateProviderIDField
	metadataKeySimulateLifecycle    = "simulate_node_lifecycle"
	metadataKeyDesiredState         = "desired_state"
	metadataKeyBillingMode          = "billing_mode"
	metadataKeyBillingCadence       = "billing_cadence"
	metadataKeyStackKitCatalogRef   = "stackkit_catalog_ref"
	metadataKeyStackKitOutputs      = "stackkit_outputs"
	metadataKeyVerificationStatus   = "verification_status"
	metadataKeyServerProvisionMode  = "server_provisioning_mode"
	metadataKeyServerConnectionMode = "server_connection_mode"
	metadataKeyRuntimePublicIP      = "runtime_public_ip"
	metadataKeyRuntimePrivateIP     = "runtime_private_ip"
	metadataKeyRuntimeSSHHost       = "runtime_ssh_host"
	metadataKeyRuntimeSSHUser       = "runtime_ssh_user"
	metadataKeyRuntimeSSHPort       = "runtime_ssh_port"
	metadataKeyRuntimeSSHPrivateKey = "runtime_ssh_private_key_enc"
	metadataKeyRuntimeClientKey     = "runtime_client_private_key_enc"
	metadataKeyRuntimeSSHPassword   = "runtime_ssh_password_enc" // #nosec G101 -- metadata key name, not a credential value.
	metadataKeyRuntimeEnrollState   = "runtime_enrollment_status"
	metadataKeyRuntimeEnrollError   = "runtime_enrollment_error"
	metadataKeyScenarioID           = "scenario_id"
	serverModeMonthlyRuntime        = serverruntime.RuntimeLaneMonthly
	serverModeManagedCloud          = "managed-cloud"
	serverModeUserOwned             = "user-owned"
	billingCadenceMonthly           = string(serverruntime.BillingCadenceMonthly)
	defaultRuntimeOfferingID        = string(serverruntime.RuntimeOfferingStandard)
	simulateLifecyclePVM            = string(serverruntime.NodeLifecyclePVM)
	desiredStateRunning             = "running"
	billingModeSubscription         = "subscription"
	verificationStatusPending       = "pending"
	runtimeEnrollmentStatusPending  = "pending"
	runtimeEnrollmentStatusFailed   = "failed"
	runtimeEnrollmentStatusRetrying = "retrying"
	serverProvisionModeKombifyCloud = "kombify-cloud"
	serverProvisionModeInstall      = "install-command"
	serverConnectionManagedSub      = "managed-subscription"
	defaultLeaseRegion              = "de-fra"
	defaultLeaseImage               = "ubuntu-26.04"
)

var (
	ErrManagedRuntimeEnrollmentFailed        = errors.New("managed runtime lease enrollment failed")
	ErrManagedRuntimeTargetCredentialFailed  = errors.New("managed runtime target credentials unavailable")
	ErrManagedLeaseDecommissionUnavailable   = errors.New("native managed-lease decommissioner unavailable")
	ErrManagedLeaseDecommissionProofRequired = errors.New("terminal managed-lease decommission proof required")
)

type RuntimePhase string

const (
	// PrimaryManagedLeaseOperationKey is the transport/workflow identity used by
	// the initial managed runtime admitted as part of stack creation. Durable
	// resource identity comes from RuntimeSlotKey, never from a retry key.
	PrimaryManagedLeaseOperationKey = "primary"
	// PrimaryManagedRuntimeSlotKey is the stable product identity of the first
	// server in a stack. It is deliberately independent of the server's role.
	PrimaryManagedRuntimeSlotKey = "primary"
	// PreparedManagedLeaseRequestPayloadKey carries the byte-equivalent native
	// admission request from the synchronous create boundary into the durable
	// provision job. The job must replay that request instead of reconstructing
	// a second provider intent from later StackKit projections.
	PreparedManagedLeaseRequestPayloadKey = "_prepared_managed_lease_request"
	// PreparedManagedLeaseRequestResultKey is the same immutable request carried
	// in the durable job result. Control-plane job persistence stores Result but
	// not the process-local Payload, so provider-wait rehydration uses this
	// checkpoint to restore the exact admission request after a restart.
	PreparedManagedLeaseRequestResultKey = PreparedManagedLeaseRequestPayloadKey

	RuntimePhasePrepared           RuntimePhase = "prepared"
	RuntimePhaseLeasePending       RuntimePhase = "lease_pending"
	RuntimePhaseLeaseReady         RuntimePhase = "lease_ready"
	RuntimePhaseRuntimeConnected   RuntimePhase = "runtime_connected"
	RuntimePhaseSimulationPassed   RuntimePhase = "simulation_passed"
	RuntimePhaseDeploying          RuntimePhase = "deploying"
	RuntimePhaseDeployed           RuntimePhase = "deployed"
	RuntimePhaseVerificationFailed RuntimePhase = "verification_failed"
	RuntimePhaseVerified           RuntimePhase = "verified"
)

type StackKitArtifactGenerateRequest struct {
	StackID string
	// TenantID and OwnerID bind the stack's managed kombify.me addresses to
	// their owner; the free-text StackName is display-only.
	TenantID      string
	OwnerID       string
	StackName     string
	StackKit      string
	WorkDir       string
	StackSpecPath string
	OutputDir     string
	RuntimeTarget *ManagedRuntimeTarget
	// Progress, when set, receives job-facing progress messages such as
	// waiting for another rollout's generation to finish.
	Progress func(message string)
}

type StackKitArtifactGenerateResult struct {
	StackSpecPath    string
	OutputDir        string
	ResolvedPlanPath string
	Metadata         map[string]string
}

type StackKitArtifactGenerator interface {
	GenerateStackKitArtifacts(ctx context.Context, req StackKitArtifactGenerateRequest) (*StackKitArtifactGenerateResult, error)
}

type OwnerSpecBootstrap = runtimeaction.OwnerSpecBootstrap
type RuntimeActionResponse = runtimeaction.Response
type RuntimeActionTarget = runtimeaction.RuntimeTarget
type PlatformNode = runtimeaction.PlatformNode
type NodePlatformTarget = runtimeaction.NodePlatformTarget
type NodeBootstrap = runtimeaction.NodeBootstrap
type SSHBootstrap = runtimeaction.SSHBootstrap
type PreviewPolicy = runtimeaction.PreviewPolicy

type RuntimeActionRequest struct {
	Action             runtimeaction.Action `json:"action"`
	StackID            string               `json:"stack_id"`
	StackName          string               `json:"stack_name,omitempty"`
	StackKit           string               `json:"stackkit,omitempty"`
	TenantID           string               `json:"tenant_id,omitempty"`
	OwnerID            string               `json:"owner_id,omitempty"`
	StackSpec          json.RawMessage      `json:"stack_spec,omitempty"`
	StackSpecPath      string               `json:"stack_spec_path,omitempty"`
	TofuDir            string               `json:"tofu_dir,omitempty"`
	UnifiedPath        string               `json:"unified_path,omitempty"`
	OwnerSpecBootstrap *OwnerSpecBootstrap  `json:"owner_spec_bootstrap,omitempty"`
	RuntimeTarget      *RuntimeActionTarget `json:"runtime_target,omitempty"`
	PlatformNodes      []PlatformNode       `json:"platform_nodes,omitempty"`
	PreviewPolicy      *PreviewPolicy       `json:"preview_policy,omitempty"`
	HomelabEnrollment  *HomelabEnrollment   `json:"homelab_enrollment,omitempty"`
}

type HomelabEnrollment struct {
	TenantID         string         `json:"tenant_id,omitempty"`
	OwnerID          string         `json:"owner_id,omitempty"`
	StackID          string         `json:"stack_id,omitempty"`
	LeaseID          string         `json:"lease_id,omitempty"`
	ServerURL        string         `json:"server_url,omitempty"`
	ServerID         string         `json:"server_id"`
	RuntimeAgentID   string         `json:"runtime_agent_id"`
	AgentToken       string         `json:"agent_token,omitempty"`
	HeartbeatURL     string         `json:"heartbeat_url,omitempty"`
	InventoryURL     string         `json:"inventory_url,omitempty"`
	ChannelBootstrap map[string]any `json:"channel_bootstrap,omitempty"`
}

type RuntimeActionRunner interface {
	Run(ctx context.Context, req RuntimeActionRequest) error
}

type RuntimeActionResultRunner interface {
	RunWithResult(ctx context.Context, req RuntimeActionRequest) (map[string]interface{}, error)
}

type RuntimeActionDescriptor struct {
	Action  string
	Target  string
	BaseURL string
	Path    string
}

type RuntimeActionDescriber interface {
	RuntimeActionDescriptor() RuntimeActionDescriptor
}

type RuntimeDiagnosticsRequest struct {
	Action         string
	Reason         string
	JobID          string
	StackID        string
	TenantID       string
	LeaseID        string
	OperationID    string
	ServerID       string
	RuntimeAgentID string
	Provider       string
	TargetKind     string
	RuntimeTarget  *RuntimeActionTarget
	ActionEndpoint RuntimeActionDescriptor
	Elapsed        time.Duration
	Err            error
}

type RuntimeDiagnosticsBinding struct {
	JobID          string
	StackID        string
	TenantID       string
	LeaseID        string
	OperationID    string
	ServerID       string
	RuntimeAgentID string
	Provider       string
}

type RuntimeDiagnosticsBundle struct {
	Status      string
	Reason      string
	Action      string
	Binding     RuntimeDiagnosticsBinding
	Target      map[string]interface{}
	Endpoint    map[string]interface{}
	Commands    []RuntimeDiagnosticsCommand
	Error       string
	StartedAt   time.Time
	CompletedAt time.Time
	DurationMS  int64
}

type RuntimeDiagnosticsCommand struct {
	Name       string `json:"name"`
	Command    string `json:"command"`
	ExitStatus int    `json:"exit_status"`
	Output     string `json:"output,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

type RuntimeDiagnosticsCollector interface {
	CollectRuntimeDiagnostics(ctx context.Context, req RuntimeDiagnosticsRequest) (*RuntimeDiagnosticsBundle, error)
}

type RuntimeTargetBootstrapper interface {
	BootstrapRuntimeTarget(ctx context.Context, target *RuntimeActionTarget) (*RuntimeTargetBootstrapResult, error)
}

type StackKitPrepRunner interface {
	PrepareStackKitRuntimeTarget(ctx context.Context, req RuntimeActionRequest) (*RuntimeTargetBootstrapResult, error)
}

type RuntimeActions struct {
	LeaseManager          ManagedLeaseManager
	LeaseDecommissioner   ManagedLeaseDecommissioner
	RuntimeTargetResolver ManagedRuntimeTargetResolver
	StackKitPrepRunner    StackKitPrepRunner
	TargetBootstrapper    RuntimeTargetBootstrapper
	StackKitGenerator     StackKitArtifactGenerator
	SimulationGate        RuntimeActionRunner
	DiagnosticsCollector  RuntimeDiagnosticsCollector
	// NextManagedProvider names the provider that can take a server of the
	// offering now, or "" when none is left beside the ones already tried.
	NextManagedProvider func(ctx context.Context, tenantID, offeringID, orderedProvider, orderedRegion string, tried []string) string
	// NotifyOrderRefused tells the customer that an order ended because its
	// provider refused it and no other one takes it.
	NotifyOrderRefused func(ctx context.Context, request ManagedLeaseRequest, refused *ManagedProvisionRefusedError)
	// HostKeyPins keeps the managed-target SSH host-key pins in the
	// control-plane database. When nil, the data-directory file holds them.
	HostKeyPins RuntimeHostKeyPinBackend
}
