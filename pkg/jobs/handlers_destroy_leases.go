package jobs

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/kombifyio/homelab/internal/portinventory"
)

func boundPortTeardownSnapshot(job *Job) (portinventory.TeardownSnapshot, error) {
	if job == nil {
		return portinventory.TeardownSnapshot{}, portinventory.ErrTeardownSnapshotMismatch
	}
	snapshotValue, ok := job.Snapshot().Result[PortTeardownSnapshotResultField]
	if !ok {
		return portinventory.TeardownSnapshot{}, fmt.Errorf("%w: durable teardown snapshot is missing", portinventory.ErrTeardownSnapshotMismatch)
	}
	snapshot, err := portinventory.DecodeTeardownSnapshot(snapshotValue)
	if err != nil {
		return portinventory.TeardownSnapshot{}, err
	}
	if snapshot.TenantID != payloadString(job.Payload, tenantIDField) ||
		snapshot.OwnerSubjectID != payloadString(job.Payload, "owner_id") ||
		snapshot.KitDeploymentID != job.TargetID {
		return portinventory.TeardownSnapshot{}, portinventory.ErrTeardownSnapshotMismatch
	}
	return snapshot, nil
}

func releasePortTeardownSnapshotForJob(ctx context.Context, cfg *ProvisionConfig, job *Job) error {
	if cfg == nil || cfg.PortInventory == nil {
		return nil
	}
	snapshot, err := boundPortTeardownSnapshot(job)
	if err != nil {
		return err
	}
	return releasePortTeardownSnapshot(ctx, cfg, job, snapshot)
}

func releasePortTeardownSnapshot(ctx context.Context, cfg *ProvisionConfig, job *Job, snapshot portinventory.TeardownSnapshot) error {
	if err := cfg.PortInventory.ReleaseTeardownSnapshot(ctx, snapshot); err != nil {
		return err
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[PortTeardownReleasedResultField] = snapshot.SnapshotDigest
	})
	return nil
}

func managedRuntimeDecommissionRequired(job *Job) (bool, error) {
	if job == nil {
		return false, fmt.Errorf("%w: destroy job is missing", ErrManagedLeaseDecommissionProofRequired)
	}
	if job.Type == JobTypeReconcileLease {
		return true, nil
	}
	required, classified := job.Payload[ManagedRuntimeDecommissionRequiredField].(bool)
	if !classified {
		return false, fmt.Errorf("%w: destroy job has no managed-runtime classification", ErrManagedLeaseDecommissionProofRequired)
	}
	return required, nil
}

func destroyManagedRuntimeLeases(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue) (*ManagedLeaseDecommissionResult, error) {
	required, err := managedRuntimeDecommissionRequired(job)
	if err != nil {
		return nil, err
	}
	if !required {
		return &ManagedLeaseDecommissionResult{}, nil
	}
	if cfg == nil || cfg.RuntimeActions.LeaseDecommissioner == nil {
		return nil, ErrManagedLeaseDecommissionUnavailable
	}
	tenantID := payloadString(job.Payload, tenantIDField)
	ownerID := payloadString(job.Payload, "owner_id")
	if tenantID == "" || ownerID == "" {
		return nil, fmt.Errorf("%w: managed destroy requires tenant_id and owner_id", ErrManagedLeaseDecommissionProofRequired)
	}
	q.UpdateProgress(job.ID, 5, "Decommissioning managed runtime leases...")
	result, err := cfg.RuntimeActions.LeaseDecommissioner.DecommissionManagedLeases(ctx, ManagedLeaseDecommissionRequest{
		StackID:                  job.TargetID,
		TenantID:                 tenantID,
		OwnerID:                  ownerID,
		LeaseID:                  payloadString(job.Payload, leaseIDField),
		ResourceGenerationDigest: payloadString(job.Payload, resourceGenerationDigestField),
	})
	if err != nil {
		return result, err
	}
	if err := validateManagedLeaseDecommissionProofs(ManagedLeaseDecommissionRequest{
		StackID:                  job.TargetID,
		TenantID:                 tenantID,
		OwnerID:                  ownerID,
		LeaseID:                  payloadString(job.Payload, leaseIDField),
		ResourceGenerationDigest: payloadString(job.Payload, resourceGenerationDigestField),
	}, result); err != nil {
		return result, err
	}
	if result != nil && result.Decommissioned > 0 {
		q.UpdateProgress(job.ID, 15, fmt.Sprintf("Decommissioned %d managed runtime lease(s)", result.Decommissioned))
	}
	return result, nil
}

func validateManagedLeaseDecommissionProofs(req ManagedLeaseDecommissionRequest, result *ManagedLeaseDecommissionResult) error {
	if result == nil || len(result.Proofs) == 0 {
		return ErrManagedLeaseDecommissionProofRequired
	}
	if result.Skipped != 0 {
		return fmt.Errorf("%w: decommission skipped %d authoritative candidate(s)", ErrManagedLeaseDecommissionProofRequired, result.Skipped)
	}
	leaseIDs, err := validatedManagedLeaseResultIDs(result)
	if err != nil {
		return err
	}

	decommissioned := 0
	proofLeaseIDs := make(map[string]struct{}, len(result.Proofs))
	for _, proof := range result.Proofs {
		terminalDecommission, proofErr := validateManagedLeaseDecommissionProof(
			req,
			proof,
			leaseIDs,
			proofLeaseIDs,
		)
		if proofErr != nil {
			return proofErr
		}
		if terminalDecommission {
			decommissioned++
		}
	}
	if decommissioned != result.Decommissioned {
		return fmt.Errorf("%w: decommission count does not match terminal proofs", ErrManagedLeaseDecommissionProofRequired)
	}
	if len(proofLeaseIDs) != len(leaseIDs) {
		return fmt.Errorf("%w: terminal proofs do not cover every result lease", ErrManagedLeaseDecommissionProofRequired)
	}
	return nil
}

func validatedManagedLeaseResultIDs(result *ManagedLeaseDecommissionResult) (map[string]struct{}, error) {
	if len(result.LeaseIDs) != len(result.Proofs) {
		return nil, fmt.Errorf("%w: lease/proof cardinality mismatch", ErrManagedLeaseDecommissionProofRequired)
	}
	leaseIDs := make(map[string]struct{}, len(result.LeaseIDs))
	for _, leaseID := range result.LeaseIDs {
		leaseID = strings.TrimSpace(leaseID)
		if leaseID == "" {
			return nil, fmt.Errorf("%w: empty result lease_id", ErrManagedLeaseDecommissionProofRequired)
		}
		if _, duplicate := leaseIDs[leaseID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate result lease_id %q", ErrManagedLeaseDecommissionProofRequired, leaseID)
		}
		leaseIDs[leaseID] = struct{}{}
	}
	return leaseIDs, nil
}

func validateManagedLeaseDecommissionProof(
	req ManagedLeaseDecommissionRequest,
	proof ManagedLeaseDecommissionProof,
	leaseIDs map[string]struct{},
	proofLeaseIDs map[string]struct{},
) (bool, error) {
	proof.StackID = strings.TrimSpace(proof.StackID)
	proof.TenantID = strings.TrimSpace(proof.TenantID)
	proof.LeaseID = strings.TrimSpace(proof.LeaseID)
	proof.ProviderID = strings.ToLower(strings.TrimSpace(proof.ProviderID))
	proof.ResourceGenerationID = strings.TrimSpace(proof.ResourceGenerationID)
	proof.ResourceGenerationDigest = strings.TrimSpace(proof.ResourceGenerationDigest)
	proof.ReceiptRef = strings.TrimSpace(proof.ReceiptRef)
	proof.ReceiptDigest = strings.TrimSpace(proof.ReceiptDigest)
	proof.ObservedState = strings.ToLower(strings.TrimSpace(proof.ObservedState))

	if !validManagedLeaseDecommissionProofIdentity(req, proof) {
		return false, fmt.Errorf("%w: incomplete or mismatched proof for lease %q", ErrManagedLeaseDecommissionProofRequired, proof.LeaseID)
	}
	if requestedLeaseID := strings.TrimSpace(req.LeaseID); requestedLeaseID != "" && proof.LeaseID != requestedLeaseID {
		return false, fmt.Errorf("%w: proof lease %q does not match requested lease %q", ErrManagedLeaseDecommissionProofRequired, proof.LeaseID, requestedLeaseID)
	}
	if _, duplicate := proofLeaseIDs[proof.LeaseID]; duplicate {
		return false, fmt.Errorf("%w: duplicate proof lease_id %q", ErrManagedLeaseDecommissionProofRequired, proof.LeaseID)
	}
	proofLeaseIDs[proof.LeaseID] = struct{}{}
	if requestedDigest := strings.TrimSpace(req.ResourceGenerationDigest); requestedDigest != "" && proof.ResourceGenerationDigest != requestedDigest {
		return false, fmt.Errorf("%w: proof generation digest does not match the claimed generation", ErrManagedLeaseDecommissionProofRequired)
	}
	if _, listed := leaseIDs[proof.LeaseID]; !listed {
		return false, fmt.Errorf("%w: proof lease %q is absent from result lease IDs", ErrManagedLeaseDecommissionProofRequired, proof.LeaseID)
	}
	switch proof.ObservedState {
	case ManagedLeaseDecommissionObservedDecommissioned:
		return true, nil
	case ManagedLeaseDecommissionObservedNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("%w: provider state %q is not terminal", ErrManagedLeaseDecommissionProofRequired, proof.ObservedState)
	}
}

func validManagedLeaseDecommissionProofIdentity(req ManagedLeaseDecommissionRequest, proof ManagedLeaseDecommissionProof) bool {
	if proof.StackID == "" || proof.StackID != strings.TrimSpace(req.StackID) {
		return false
	}
	if proof.TenantID == "" || proof.TenantID != strings.TrimSpace(req.TenantID) {
		return false
	}
	if proof.LeaseID == "" || proof.ProviderID == "" {
		return false
	}
	parsedGeneration, err := uuid.Parse(proof.ResourceGenerationID)
	if err != nil || parsedGeneration.String() != proof.ResourceGenerationID {
		return false
	}
	if !validLowerHexDigest(proof.ResourceGenerationDigest) || proof.ReceiptRef == "" {
		return false
	}
	if !validLowerHexDigest(proof.ReceiptDigest) || proof.VerifiedAt.IsZero() {
		return false
	}
	return true
}

func validLowerHexDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}
