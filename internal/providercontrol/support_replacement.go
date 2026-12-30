package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"time"
)

const (
	SupportReplacementTargetProvider         = "ionos"
	SupportReplacementTargetPackageID        = "monthly-runtime-standard"
	SupportReplacementTargetVariantName      = "Memory Cube S"
	SupportReplacementTargetProductSlug      = "ionos-cube-standard-memory"
	SupportReplacementTargetExecutionProfile = "ionos-memory-cube-s-standard"
	SupportReplacementTargetProviderProfile  = "ionos-cloudapi-v6-memory-s"

	SupportReplacementPhaseAuthorized            = "authorized"
	SupportReplacementPhaseAccepted              = "accepted"
	SupportReplacementPhaseDestinationAdmitted   = "destination_admitted"
	SupportReplacementPhaseStaging               = "staging"
	SupportReplacementPhaseCutoverInProgress     = "cutover_in_progress"
	SupportReplacementPhaseCutoverVerified       = "cutover_verified"
	SupportReplacementPhaseSourceDecommissioning = "source_decommissioning"
	SupportReplacementPhaseCompleted             = "completed"
	SupportReplacementPhaseRollingBack           = "rolling_back"
	SupportReplacementPhaseRolledBack            = "rolled_back"
	SupportReplacementPhaseFencedConflict        = "fenced_conflict"
	SupportReplacementPhaseCancelled             = "cancelled"
)

type SupportReplacementRecord struct {
	TenantID                      string          `json:"tenant_id"`
	ReplacementID                 string          `json:"replacement_id"`
	OwnerSubjectID                string          `json:"owner_subject_id"`
	StackID                       string          `json:"stack_id"`
	RuntimeSlotID                 string          `json:"runtime_slot_id"`
	SourceLeaseID                 string          `json:"source_lease_id"`
	SourceServerID                string          `json:"source_server_id"`
	SourceResourceGenerationID    string          `json:"source_resource_generation_id"`
	SourceGenerationOrdinal       int64           `json:"source_generation_ordinal"`
	SourceProvider                string          `json:"source_provider"`
	SourcePackageID               string          `json:"source_package_id"`
	SourceProductSlug             string          `json:"source_product_slug"`
	SourceExecutionProfile        string          `json:"source_execution_profile"`
	TargetProvider                string          `json:"target_provider"`
	TargetPackageID               string          `json:"target_package_id"`
	TargetVariantName             string          `json:"target_variant_name"`
	TargetProductSlug             string          `json:"target_product_slug"`
	TargetExecutionProfile        string          `json:"target_execution_profile"`
	TargetProviderProfile         string          `json:"target_provider_profile"`
	NoChargeConfirmed             bool            `json:"no_charge_confirmed"`
	CaseRef                       string          `json:"case_ref"`
	Reason                        string          `json:"reason"`
	AuthorizedBy                  string          `json:"authorized_by"`
	AuthorizedAt                  time.Time       `json:"authorized_at"`
	EvidenceRef                   string          `json:"evidence_ref"`
	CustomerAcceptedAt            *time.Time      `json:"customer_accepted_at,omitempty"`
	CustomerAcceptedBy            string          `json:"customer_accepted_by,omitempty"`
	IdempotencyKey                string          `json:"idempotency_key"`
	RequestDigest                 string          `json:"request_digest"`
	DestinationLeaseID            string          `json:"destination_lease_id,omitempty"`
	DestinationServerID           string          `json:"destination_server_id,omitempty"`
	DestinationResourceGeneration string          `json:"destination_resource_generation_id,omitempty"`
	DestinationGenerationOrdinal  *int64          `json:"destination_generation_ordinal,omitempty"`
	DestinationOperationID        string          `json:"destination_operation_id,omitempty"`
	DestinationWritesObserved     bool            `json:"destination_writes_observed"`
	CutoverVerifiedAt             *time.Time      `json:"cutover_verified_at,omitempty"`
	SourceTeardownOperationID     string          `json:"source_teardown_operation_id,omitempty"`
	RollbackReason                string          `json:"rollback_reason,omitempty"`
	FencedConflictReason          string          `json:"fenced_conflict_reason,omitempty"`
	CheckpointJSON                json.RawMessage `json:"checkpoint_json,omitempty"`
	Phase                         string          `json:"phase"`
	SettledAt                     *time.Time      `json:"settled_at,omitempty"`
	CreatedAt                     time.Time       `json:"created_at"`
	UpdatedAt                     time.Time       `json:"updated_at"`
	ReasonCategory                string          `json:"reason_category"`
	OwnerDecisionRef              string          `json:"owner_decision_ref,omitempty"`
	ConsentVersion                string          `json:"consent_version,omitempty"`
	ClosedReason                  string          `json:"closed_reason,omitempty"`
	Created                       bool            `json:"created"`
}

type AuthorizeSupportReplacementRequest struct {
	TenantID       string
	ReplacementID  string
	OwnerSubjectID string
	StackID        string
	SourceLeaseID  string
	CaseRef        string
	Reason         string
	// ReasonCategory is what the person and the weekly report see; Reason
	// stays support's own note.
	ReasonCategory string
	// OwnerDecisionRef names the decision that admits one move beyond the
	// fleet limit.
	OwnerDecisionRef       string
	AuthorizedBy           string
	EvidenceRef            string
	IdempotencyKey         string
	NoChargeConfirmed      bool
	TargetProvider         string
	TargetPackageID        string
	TargetVariantName      string
	TargetProductSlug      string
	TargetExecutionProfile string
	TargetProviderProfile  string
}

type AcceptSupportReplacementRequest struct {
	TenantID       string
	ReplacementID  string
	OwnerSubjectID string
	AcceptedBy     string
	// ConsentVersion is the version of the text the person agreed to.
	ConsentVersion string
}

type SupportReplacementProvisionRequest struct {
	TenantID        string
	ReplacementID   string
	RuntimeSlotKey  string
	RuntimeServerID string
	IdempotencyKey  string
	ValidFor        time.Duration
	DesiredSpecRef  string
	DesiredSpec     json.RawMessage
	Region          string
	ServerName      string
	InstanceID      string
}

type SupportReplacementTransitionRequest struct {
	TenantID                  string
	ReplacementID             string
	Phase                     string
	DestinationWritesObserved *bool
	CutoverVerifiedAt         *time.Time
	SourceTeardownOperationID string
	RollbackReason            string
	FencedConflictReason      string
	CheckpointPatchJSON       json.RawMessage
}

type SupportReplacementCapacitySnapshot struct {
	HeldCapacity        int   `json:"held_capacity"`
	UnreleasedSlots     int   `json:"unreleased_slots"`
	ActiveOrdinal       int64 `json:"active_ordinal"`
	SourceReleased      bool  `json:"source_released"`
	DestinationReleased bool  `json:"destination_released"`
}

func (a *NativeAdmission) AuthorizeSupportReplacement(
	ctx context.Context,
	req AuthorizeSupportReplacementRequest,
) (SupportReplacementRecord, error) {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return SupportReplacementRecord{}, fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	norm, digest, err := normalizeSupportReplacementAuthorization(req)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: begin support replacement auth: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, norm.TenantID); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: set tenant context: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		norm.TenantID, "support-replacement:auth:"+norm.IdempotencyKey); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: lock support replacement auth: %w", err)
	}

	if existing, found, err := loadSupportReplacementByIdempotencyTx(ctx, tx, norm.TenantID, norm.IdempotencyKey); err != nil {
		return SupportReplacementRecord{}, err
	} else if found {
		if existing.RequestDigest != digest {
			return SupportReplacementRecord{}, fmt.Errorf("%w: idempotency key %q already used with different support replacement intent", ErrNativeAdmissionConflict, norm.IdempotencyKey)
		}
		if norm.ReplacementID != "" && existing.ReplacementID != norm.ReplacementID {
			return SupportReplacementRecord{}, fmt.Errorf("%w: idempotency key %q belongs to replacement %q", ErrNativeAdmissionConflict, norm.IdempotencyKey, existing.ReplacementID)
		}
		if err := tx.Commit(); err != nil {
			return SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit support replacement replay: %w", err)
		}
		committed = true
		existing.Created = false
		return existing, nil
	}

	if err := expireSupportReplacementOffersTx(ctx, tx, norm.TenantID); err != nil {
		return SupportReplacementRecord{}, err
	}
	source, err := loadEligibleSupportReplacementSourceTx(ctx, tx, norm)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		norm.TenantID, "support-replacement:source:"+source.LeaseID+":"+source.GenerationID); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: lock support replacement source generation: %w", err)
	}
	var activeReplacementID string
	if err := tx.QueryRowContext(ctx, `
		SELECT replacement_id
		FROM managed_runtime_support_replacements
		WHERE tenant_id = $1
		  AND source_lease_id = $2
		  AND source_resource_generation_id = $3
		  AND phase NOT IN ('rolled_back', 'cancelled')
		LIMIT 1
	`, norm.TenantID, source.LeaseID, source.GenerationID).Scan(&activeReplacementID); err == nil {
		return SupportReplacementRecord{}, fmt.Errorf("%w: source lease %q generation %q already has active support replacement %q", ErrNativeAdmissionConflict, source.LeaseID, source.GenerationID, activeReplacementID)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: check active support replacement for source generation: %w", err)
	}
	ownerDecisionRef, err := admitSupportReplacementFleetTx(ctx, tx, norm.OwnerDecisionRef)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	replacementID := norm.ReplacementID
	if replacementID == "" {
		replacementID = "sr-" + uuid.NewString()
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO managed_runtime_support_replacements (
			tenant_id, replacement_id, owner_subject_id, stack_id, runtime_slot_id,
			source_lease_id, source_server_id, source_resource_generation_id, source_generation_ordinal,
			source_provider, source_package_id, source_product_slug, source_execution_profile,
			target_provider, target_package_id, target_variant_name, target_product_slug,
			target_execution_profile, target_provider_profile, no_charge_confirmed,
			case_ref, reason, authorized_by, evidence_ref, idempotency_key, request_digest, phase,
			reason_category, owner_decision_ref
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9,
			'ionos', $10, $11, $12,
			$13, $14, $15, $16,
			$17, $18, true,
			$19, $20, $21, $22, $23, $24, 'authorized',
			$25, NULLIF($26, '')
		)
	`,
		norm.TenantID, replacementID, source.OwnerSubjectID, source.StackID, source.RuntimeSlotID,
		source.LeaseID, source.ServerID, source.GenerationID, source.GenerationOrdinal,
		SupportReplacementTargetPackageID, source.ProductSlug, source.ExecutionProfile,
		SupportReplacementTargetProvider, SupportReplacementTargetPackageID, SupportReplacementTargetVariantName,
		SupportReplacementTargetProductSlug, SupportReplacementTargetExecutionProfile, SupportReplacementTargetProviderProfile,
		norm.CaseRef, norm.Reason, norm.AuthorizedBy, norm.EvidenceRef, norm.IdempotencyKey, digest,
		norm.ReasonCategory, ownerDecisionRef,
	); err != nil {
		return SupportReplacementRecord{}, mapSupportReplacementWriteErr("authorize support replacement", err)
	}
	rec, err := loadSupportReplacementByIDTx(ctx, tx, norm.TenantID, replacementID)
	if err != nil {
		return SupportReplacementRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SupportReplacementRecord{}, fmt.Errorf("providercontrol: commit support replacement auth: %w", err)
	}
	committed = true
	rec.Created = true
	return rec, nil
}
