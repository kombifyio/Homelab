package core

import "time"

// =============================================================================
// Two-Phase Unifier: RequirementsSpec
// =============================================================================
// RequirementsSpec is the output of Phase 2 (Unifier.Analyze).
// It bridges IntentSpec → UnifiedSpec by calculating what the user needs
// before actual deployment planning.

// RequirementsSpec contains the Unifier's analysis of what's needed.
// This is produced BEFORE worker registration and UnifiedSpec generation.
type RequirementsSpec struct {
	APIVersion string               `json:"apiVersion,omitempty" yaml:"apiVersion,omitempty"`
	Kind       string               `json:"kind,omitempty" yaml:"kind,omitempty"` // "RequirementsSpec"
	Metadata   RequirementsMetadata `json:"metadata,omitempty" yaml:"metadata,omitempty"`

	DecisionContext     *DecisionContext `json:"decisionContext,omitempty" yaml:"decisionContext,omitempty"`
	DecisionContextHash string           `json:"decisionContextHash,omitempty" yaml:"decisionContextHash,omitempty"`
	DecisionTrace       *DecisionTrace   `json:"decisionTrace,omitempty" yaml:"decisionTrace,omitempty"`
	DecisionTraceHash   string           `json:"decisionTraceHash,omitempty" yaml:"decisionTraceHash,omitempty"`

	// StackKit chosen by Unifier (or explicit from IntentSpec.Kit)
	StackKit string `json:"stackKit"`

	// Auto-detected Add-ons based on goals/services
	DetectedAddons []string `json:"detectedAddons,omitempty"`

	// Worker requirements (min specs, count)
	RequiredWorkers WorkerRequirements `json:"requiredWorkers"`

	// Credentials that need to be configured (API keys, etc.)
	RequiredCredentials []CredentialRequirement `json:"requiredCredentials,omitempty"`

	// Pre-checks that must pass before deployment
	RequiredPreChecks []PreCheckDefinition `json:"requiredPreChecks,omitempty"`

	// Environment gaps that must be resolved or acknowledged before rollout.
	EnvironmentGaps []EnvironmentGap `json:"environmentGaps,omitempty" yaml:"environmentGaps,omitempty"`

	// Capability-guided UI / CLI guidance derived from OperatorCapabilityProfile.
	Guidance []DecisionGuidance `json:"guidance,omitempty" yaml:"guidance,omitempty"`

	// Defaults applied by Unifier (from StackKit + policies)
	AppliedDefaults map[string]any `json:"appliedDefaults,omitempty"`

	// Human-readable summary for UI display
	Description string `json:"description"`

	// Source IntentSpec reference (for traceability)
	IntentName string `json:"intentName,omitempty"`
}

// DecisionContext is the immutable input bundle used by the Unifier decision plane.
// It keeps user intent separate from environment reality and operator capability.
type DecisionContext struct {
	APIVersion string `json:"apiVersion,omitempty" yaml:"apiVersion,omitempty"`
	Kind       string `json:"kind,omitempty" yaml:"kind,omitempty"`

	IntentRef   IntentReference            `json:"intentRef,omitempty" yaml:"intentRef,omitempty"`
	Channel     string                     `json:"channel,omitempty" yaml:"channel,omitempty"`
	Source      string                     `json:"source,omitempty" yaml:"source,omitempty"`
	Constraints []DecisionConstraint       `json:"constraints,omitempty" yaml:"constraints,omitempty"`
	Environment *EnvironmentInventory      `json:"environment,omitempty" yaml:"environment,omitempty"`
	Operator    *OperatorCapabilityProfile `json:"operator,omitempty" yaml:"operator,omitempty"`
}

// IntentReference points at the user-owned intent without embedding or rewriting it.
type IntentReference struct {
	Name       string `json:"name,omitempty" yaml:"name,omitempty"`
	StackID    string `json:"stackId,omitempty" yaml:"stackId,omitempty"`
	SourceFile string `json:"sourceFile,omitempty" yaml:"sourceFile,omitempty"`
	SourceHash string `json:"sourceHash,omitempty" yaml:"sourceHash,omitempty"`
}

// DecisionConstraint captures a hard or soft decision input supplied by UI, CLI, or policy.
type DecisionConstraint struct {
	Key      string `json:"key" yaml:"key"`
	Value    string `json:"value,omitempty" yaml:"value,omitempty"`
	Source   string `json:"source,omitempty" yaml:"source,omitempty"`
	Required bool   `json:"required,omitempty" yaml:"required,omitempty"`
}

// EnvironmentInventory is the current or planned Homelab reality known to Homelab.
type EnvironmentInventory struct {
	SnapshotID      string                   `json:"snapshotId,omitempty" yaml:"snapshotId,omitempty"`
	GeneratedAt     time.Time                `json:"generatedAt,omitempty" yaml:"generatedAt,omitempty"`
	ComputeNodes    []EnvironmentComputeNode `json:"computeNodes,omitempty" yaml:"computeNodes,omitempty"`
	AccessEndpoints []AccessEndpoint         `json:"accessEndpoints,omitempty" yaml:"accessEndpoints,omitempty"`
	Assets          []EnvironmentAsset       `json:"assets,omitempty" yaml:"assets,omitempty"`
	NetworkSignals  []EnvironmentSignal      `json:"networkSignals,omitempty" yaml:"networkSignals,omitempty"`
	TLSSignals      []EnvironmentSignal      `json:"tlsSignals,omitempty" yaml:"tlsSignals,omitempty"`
	Reachability    []EnvironmentSignal      `json:"reachability,omitempty" yaml:"reachability,omitempty"`
	PreCheckResults []PreCheckResult         `json:"preCheckResults,omitempty" yaml:"preCheckResults,omitempty"`
	ObservedAt      time.Time                `json:"observedAt,omitempty" yaml:"observedAt,omitempty"`
	Source          string                   `json:"source,omitempty" yaml:"source,omitempty"`
}

// StorageVolume is one mounted filesystem a connected server reported.
// External is true when the volume is not the root filesystem.
type StorageVolume struct {
	MountPoint string `json:"mountPoint,omitempty" yaml:"mountPoint,omitempty"`
	SizeGB     int    `json:"sizeGb,omitempty" yaml:"sizeGb,omitempty"`
	FreeGB     int    `json:"freeGb,omitempty" yaml:"freeGb,omitempty"`
	Filesystem string `json:"filesystem,omitempty" yaml:"filesystem,omitempty"`
	Label      string `json:"label,omitempty" yaml:"label,omitempty"`
	External   bool   `json:"external,omitempty" yaml:"external,omitempty"`
}

// StorageCapacityFact is the Guard-observed filesystem class, type, ownership
// support, and free GiB of a host's container/application data root.
type StorageCapacityFact struct {
	SourceRef         string  `json:"sourceRef,omitempty"`
	Path              string  `json:"path,omitempty"`
	FreeGiB           float64 `json:"freeGiB,omitempty"`
	FilesystemType    string  `json:"filesystemType,omitempty"`
	FilesystemClass   string  `json:"filesystemClass,omitempty"`
	SupportsOwnership bool    `json:"supportsOwnership,omitempty"`
}

// ExternalStoragePlacement is the one data layout for every package when the
// internal disk cannot hold the selected use cases. The operating system stays
// on the internal disk. Paths sit on the external mount.
type ExternalStoragePlacement struct {
	NodeID            string `json:"nodeId,omitempty" yaml:"nodeId,omitempty"`
	MountPoint        string `json:"mountPoint" yaml:"mountPoint"`
	DataRoot          string `json:"dataRoot" yaml:"dataRoot"`
	BackupRoot        string `json:"backupRoot" yaml:"backupRoot"`
	StacksRoot        string `json:"stacksRoot" yaml:"stacksRoot"`
	MediaRoot         string `json:"mediaRoot" yaml:"mediaRoot"`
	ContainerDataRoot string `json:"containerDataRoot,omitempty" yaml:"containerDataRoot,omitempty"`
	VolumeSizeGB      int    `json:"volumeSizeGb,omitempty" yaml:"volumeSizeGb,omitempty"`
}

// EnvironmentComputeNode is a normalized compute node from user spec, registry, or lease state.
type EnvironmentComputeNode struct {
	ID       string `json:"id,omitempty" yaml:"id,omitempty"`
	Name     string `json:"name,omitempty" yaml:"name,omitempty"`
	Role     string `json:"role,omitempty" yaml:"role,omitempty"`
	Provider string `json:"provider,omitempty" yaml:"provider,omitempty"`
	Status   string `json:"status,omitempty" yaml:"status,omitempty"`
	CPU      int    `json:"cpu,omitempty" yaml:"cpu,omitempty"`
	RAMMB    int    `json:"ramMb,omitempty" yaml:"ramMb,omitempty"`
	DiskGB   int    `json:"diskGb,omitempty" yaml:"diskGb,omitempty"`
	// Volumes are mounted filesystems other than the root disk. Package data
	// can move onto one of them when DiskGB is too small for the selection.
	Volumes                     []StorageVolume   `json:"volumes,omitempty" yaml:"volumes,omitempty"`
	Arch                        string            `json:"arch,omitempty" yaml:"arch,omitempty"`
	OS                          string            `json:"os,omitempty" yaml:"os,omitempty"`
	Source                      string            `json:"source,omitempty" yaml:"source,omitempty"`
	Tags                        map[string]string `json:"tags,omitempty" yaml:"tags,omitempty"`
	GPU                         *GPUInfo          `json:"gpu,omitempty" yaml:"gpu,omitempty"`
	AMD64MicroarchitectureLevel int               `json:"amd64MicroarchitectureLevel,omitempty" yaml:"amd64MicroarchitectureLevel,omitempty"`
}

// AccessEndpoint describes a domain, subdomain, mail address, auth endpoint, or service URL.
type AccessEndpoint struct {
	ID       string `json:"id,omitempty" yaml:"id,omitempty"`
	Kind     string `json:"kind,omitempty" yaml:"kind,omitempty"`
	Value    string `json:"value,omitempty" yaml:"value,omitempty"`
	Source   string `json:"source,omitempty" yaml:"source,omitempty"`
	Verified bool   `json:"verified,omitempty" yaml:"verified,omitempty"`
}

// EnvironmentAsset describes non-compute resources that affect rollout decisions.
type EnvironmentAsset struct {
	ID     string `json:"id,omitempty" yaml:"id,omitempty"`
	Kind   string `json:"kind,omitempty" yaml:"kind,omitempty"`
	Name   string `json:"name,omitempty" yaml:"name,omitempty"`
	Value  string `json:"value,omitempty" yaml:"value,omitempty"`
	Source string `json:"source,omitempty" yaml:"source,omitempty"`
	Ready  bool   `json:"ready,omitempty" yaml:"ready,omitempty"`
}

// EnvironmentSignal captures lower-level environment evidence used by the decision plane.
type EnvironmentSignal struct {
	Key        string `json:"key" yaml:"key"`
	Value      string `json:"value,omitempty" yaml:"value,omitempty"`
	Confidence string `json:"confidence,omitempty" yaml:"confidence,omitempty"`
	Source     string `json:"source,omitempty" yaml:"source,omitempty"`
}

// OperatorCapabilityProfile describes how much technical control the operator can handle.
type OperatorCapabilityProfile struct {
	Score      int                          `json:"score" yaml:"score"`
	Band       string                       `json:"band" yaml:"band"`
	Confidence float64                      `json:"confidence,omitempty" yaml:"confidence,omitempty"`
	Source     string                       `json:"source,omitempty" yaml:"source,omitempty"`
	Evidence   []OperatorCapabilityEvidence `json:"evidence,omitempty" yaml:"evidence,omitempty"`
	UpdatedAt  time.Time                    `json:"updatedAt,omitempty" yaml:"updatedAt,omitempty"`
}

// OperatorCapabilityEvidence records why a capability score was chosen.
type OperatorCapabilityEvidence struct {
	Signal string `json:"signal" yaml:"signal"`
	Weight int    `json:"weight,omitempty" yaml:"weight,omitempty"`
	Source string `json:"source,omitempty" yaml:"source,omitempty"`
}

// DecisionTrace is the explainable output of the decision plane.
type DecisionTrace struct {
	SelectedStackKit string   `json:"selectedStackKit,omitempty" yaml:"selectedStackKit,omitempty"`
	StackKitProfile  string   `json:"stackKitProfile,omitempty" yaml:"stackKitProfile,omitempty"`
	Foundation       string   `json:"foundation,omitempty" yaml:"foundation,omitempty"`
	Addons           []string `json:"addons,omitempty" yaml:"addons,omitempty"`
	DeploymentMode   string   `json:"deploymentMode,omitempty" yaml:"deploymentMode,omitempty"`
	ComputeTier      string   `json:"computeTier,omitempty" yaml:"computeTier,omitempty"`
	// StoragePlacement is set when package data moves onto one external volume
	// because the internal disk cannot hold the selected use cases. Every
	// package reads the same roots.
	StoragePlacement    *ExternalStoragePlacement `json:"storagePlacement,omitempty" yaml:"storagePlacement,omitempty"`
	PAAS                string                    `json:"paas,omitempty" yaml:"paas,omitempty"`
	Reasons             []DecisionReason          `json:"reasons,omitempty" yaml:"reasons,omitempty"`
	BlockingGaps        []EnvironmentGap          `json:"blockingGaps,omitempty" yaml:"blockingGaps,omitempty"`
	Guidance            []DecisionGuidance        `json:"guidance,omitempty" yaml:"guidance,omitempty"`
	DecisionContextHash string                    `json:"decisionContextHash,omitempty" yaml:"decisionContextHash,omitempty"`
}

// DecisionReason explains a concrete resolver choice.
type DecisionReason struct {
	Code    string `json:"code" yaml:"code"`
	Message string `json:"message" yaml:"message"`
	Source  string `json:"source,omitempty" yaml:"source,omitempty"`
}

// EnvironmentGap is a missing or misaligned environment capability.
type EnvironmentGap struct {
	Code     string `json:"code" yaml:"code"`
	Message  string `json:"message" yaml:"message"`
	Severity string `json:"severity,omitempty" yaml:"severity,omitempty"`
	Blocking bool   `json:"blocking,omitempty" yaml:"blocking,omitempty"`
	Source   string `json:"source,omitempty" yaml:"source,omitempty"`
}

// DecisionGuidance is UI/CLI guidance derived from the operator capability profile.
type DecisionGuidance struct {
	Code    string `json:"code" yaml:"code"`
	Level   string `json:"level,omitempty" yaml:"level,omitempty"`
	Message string `json:"message" yaml:"message"`
	Surface string `json:"surface,omitempty" yaml:"surface,omitempty"`
}

// CredentialRequirement defines a credential the user must provide.
type CredentialRequirement struct {
	// Unique key for this credential (e.g., "cloudflare_api_token")
	Key string `json:"key"`

	// Human-readable label
	Label string `json:"label"`

	// Description of what this credential is for
	Description string `json:"description"`

	// Whether this is required or optional
	Required bool `json:"required"`

	// Type hint for UI (e.g., "api_key", "password", "oauth")
	Type string `json:"type"`

	// URL to docs/setup instructions
	HelpURL string `json:"helpUrl,omitempty"`
}

// PreCheckDefinition defines a check that must pass before deployment.
type PreCheckDefinition struct {
	// Type of check (e.g., "gpu_detection", "docker_version")
	Type string `json:"type"`

	// Human-readable description
	Description string `json:"description"`

	// Minimum version if applicable
	MinVersion string `json:"minVersion,omitempty"`

	// Whether failure is blocking or just a warning
	Blocking bool `json:"blocking"`
}

// PreCheckResult is the outcome of running a PreCheckDefinition.
type PreCheckResult struct {
	// Reference to the original check
	Type string `json:"type"`

	// Status: "passed", "failed", "skipped", "warning"
	Status string `json:"status"`

	// Details about the result
	Details map[string]any `json:"details,omitempty"`

	// Error message if failed
	Error string `json:"error,omitempty"`
}
