package recoveryproof

import (
	"crypto/ed25519"
	"errors"
	"time"
)

const (
	// ApplicationRecoveryReceiptSchema is the Guard A producer receipt schema.
	ApplicationRecoveryReceiptSchema = "stackkit.application-recovery-receipt/v1"
	// RestoreDrillReportSchema is the outer restore-drill report schema that may embed applicationRecovery.
	RestoreDrillReportSchema = "stackkit.restore-drill-report/v1"
	// BackupSurvivalReceiptSchema is the Guard G producer receipt schema.
	BackupSurvivalReceiptSchema = "stackkit.guard-backup-survival-receipt/v1"
	// BoundSurvivalEnvelopeSchema is the optional Homelab-bound Guard G envelope schema.
	BoundSurvivalEnvelopeSchema = "kombify.guard-backup-survival-bound/v1"
	// JoinedSchema is the schema tag of the joined qualification receipt.
	JoinedSchema = "kombify.application-recovery-survival.v1"

	maxReceiptBytes = 1 << 20
	maxListEntries  = 64
	readbackMethod  = "volume-file-tree-sha256/v1"
)

// Status is the verdict on one proof. Only StatusVerified supports a claim.
type Status string

const (
	StatusVerified    Status = "verified"
	StatusAbsent      Status = "absent"
	StatusStale       Status = "stale"
	StatusFuture      Status = "future"
	StatusIncomplete  Status = "incomplete"
	StatusInvalid     Status = "invalid"
	StatusUnqualified Status = "unqualified"
)

// Policy bounds the evidence the consumer accepts. Every field must be set: a
// zero bound is a configuration error, never an unlimited one.
type Policy struct {
	// RecoveryMaxAge is how old a recovery drill completion may be at evaluation time.
	RecoveryMaxAge time.Duration
	// SurvivalMaxAge is how old a Guard G survival receipt may be at evaluation time.
	SurvivalMaxAge time.Duration
	// MaxFutureSkew is how far an observation may lie ahead of the evaluation
	// clock before it counts as a future receipt.
	MaxFutureSkew time.Duration
	// MaxRecoverySeconds is the longest measured drill duration the receipt may
	// report; a slower drill is unqualified evidence of a different system.
	MaxRecoverySeconds int64
	// SurvivalPublicKey, when set, pins the trusted Ed25519 public key of
	// the node that produced the Guard G backup survival receipt.
	SurvivalPublicKey ed25519.PublicKey
	// RequireSurvivalSignature requires SurvivalPublicKey to be set and fails
	// closed if a non-empty Guard G survival receipt is unsigned or invalid.
	RequireSurvivalSignature bool
}

// DefaultPolicy is the bound of the first supported slice: one day for both
// proofs, two minutes of clock skew, a one hour recovery.
func DefaultPolicy() Policy {
	return Policy{
		RecoveryMaxAge:     24 * time.Hour,
		SurvivalMaxAge:     24 * time.Hour,
		MaxFutureSkew:      2 * time.Minute,
		MaxRecoverySeconds: 3600,
	}
}

// Validate refuses a policy with an unset or non-positive bound.
func (p Policy) Validate() error {
	switch {
	case p.RecoveryMaxAge <= 0:
		return errors.New("recoveryproof: policy recovery max age must be positive")
	case p.SurvivalMaxAge <= 0:
		return errors.New("recoveryproof: policy survival max age must be positive")
	case p.MaxFutureSkew <= 0:
		return errors.New("recoveryproof: policy future skew must be positive")
	case p.MaxRecoverySeconds <= 0:
		return errors.New("recoveryproof: policy recovery bound must be positive")
	case len(p.SurvivalPublicKey) != 0 && len(p.SurvivalPublicKey) != ed25519.PublicKeySize:
		return errors.New("recoveryproof: policy survival public key must be an Ed25519 public key")
	case p.RequireSurvivalSignature && len(p.SurvivalPublicKey) != ed25519.PublicKeySize:
		return errors.New("recoveryproof: policy requires a trusted Ed25519 survival public key")
	}
	return nil
}

// Subject names what a receipt is about. A joined claim requires equality of
// all three members.
type Subject struct {
	NodeID     string `json:"node_id"`
	WorkloadID string `json:"workload_id"`
	TargetID   string `json:"target_id"`
}

// Versions are the exact pinned versions and artifact digests the evidence was produced at.
type Versions struct {
	StackKit             string            `json:"stackkit"`
	Application          string            `json:"application"`
	PostgreSQL           string            `json:"postgresql"`
	ModuleRef            string            `json:"module_ref,omitempty"`
	PlanHash             string            `json:"plan_hash,omitempty"`
	ManifestHash         string            `json:"manifest_hash,omitempty"`
	PolicyArtifactDigest string            `json:"policy_artifact_digest,omitempty"`
	KopiaHelperImage     string            `json:"kopia_helper_image,omitempty"`
	Dependencies         map[string]string `json:"dependencies,omitempty"`
}

// ScopeDetail records the exact scope verified by the application recovery drill.
type ScopeDetail struct {
	SiteRef              string   `json:"site_ref"`
	NodeRef              string   `json:"node_ref"`
	LinuxProfile         string   `json:"linux_profile"`
	LiveProject          string   `json:"live_project"`
	CloneProject         string   `json:"clone_project"`
	BackedUpVolumes      []string `json:"backed_up_volumes"`
	StagedVolumes        []string `json:"staged_volumes"`
	RestoredVolumes      []string `json:"restored_volumes"`
	VerifiedDependencies []string `json:"verified_dependencies"`
	ConfigFilesVerified  []string `json:"config_files_verified"`
	SecretSlotsVerified  []string `json:"secret_slots_verified"`
}

// EvidenceAge records the timestamps and measured durations of the recovery drill.
type EvidenceAge struct {
	SnapshotAnchorID   string    `json:"snapshot_anchor_id"`
	SnapshotCreatedAt  time.Time `json:"snapshot_created_at"`
	SnapshotAgeSeconds int64     `json:"snapshot_age_seconds"`
	RestoreResultID    string    `json:"restore_result_id"`
	RestoreCompletedAt time.Time `json:"restore_completed_at"`
	DrillStartedAt     time.Time `json:"drill_started_at"`
	DrillCompletedAt   time.Time `json:"drill_completed_at"`
	DrillDurationMS    int64     `json:"drill_duration_ms"`
}

// Claim is the verdict on one proof with the facts a reader needs: the exact
// versions and scope, the evidence age, explicit unknowns and not-claimed bounds.
type Claim struct {
	Status           Status       `json:"status"`
	Reason           string       `json:"reason,omitempty"`
	DrillID          string       `json:"drill_id,omitempty"`
	Subject          *Subject     `json:"subject,omitempty"`
	Versions         *Versions    `json:"versions,omitempty"`
	Scope            string       `json:"scope,omitempty"`
	ScopeDetail      *ScopeDetail `json:"scope_detail,omitempty"`
	EvidenceAge      *EvidenceAge `json:"evidence_age,omitempty"`
	ObservedAt       *time.Time   `json:"observed_at,omitempty"`
	AgeSeconds       int64        `json:"age_seconds,omitempty"`
	Digest           string       `json:"digest,omitempty"`
	BindingDigest    string       `json:"binding_digest,omitempty"`
	Canary           *CanaryRef   `json:"canary,omitempty"`
	Unknowns         []string     `json:"unknowns,omitempty"`
	NotClaimed       []string     `json:"not_claimed,omitempty"`
	RecoverySeconds  int64        `json:"recovery_seconds,omitempty"`
	SnapshotAnchorID string       `json:"snapshot_anchor_id,omitempty"`
	DatabaseName     string       `json:"database_name,omitempty"`
	PublicTableCount int64        `json:"public_table_count,omitempty"`
	EntryHTTPStatus  int          `json:"entry_http_status,omitempty"`
}

// CanaryRef identifies the disposable canary object verified by Guard G.
type CanaryRef struct {
	Key       string `json:"key"`
	VersionID string `json:"version_id"`
}
