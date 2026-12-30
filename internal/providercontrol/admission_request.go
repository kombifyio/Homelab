package providercontrol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func normalizeNativeProvisionAdmission(
	request NativeProvisionAdmissionRequest,
) (NativeProvisionAdmissionRequest, [sha256.Size]byte, string, error) {
	request = normalizeNativeProvisionFields(request)
	if err := validateNativeAdmissionIdentity(request); err != nil {
		return NativeProvisionAdmissionRequest{}, [sha256.Size]byte{}, "", err
	}
	if err := validateNativeAdmissionLease(request); err != nil {
		return NativeProvisionAdmissionRequest{}, [sha256.Size]byte{}, "", err
	}
	canonicalDesired, err := canonicalJSON(request.DesiredSpec)
	if err != nil {
		return NativeProvisionAdmissionRequest{}, [sha256.Size]byte{}, "", fmt.Errorf("%w: desired spec payload must be valid JSON: %v", ErrInvalidRequest, err)
	}
	request.DesiredSpec = canonicalDesired
	serverMetadata, err := canonicalAdmissionMetadata(request.Server.Metadata)
	if err != nil {
		return NativeProvisionAdmissionRequest{}, [sha256.Size]byte{}, "", err
	}
	request.Server.Metadata = serverMetadata
	digestPayload, err := marshalNativeAdmissionDigest(request)
	if err != nil {
		return NativeProvisionAdmissionRequest{}, [sha256.Size]byte{}, "", err
	}
	digest := sha256.Sum256(digestPayload)
	return request, digest, "sha256:" + hex.EncodeToString(digest[:]), nil
}

func normalizeNativeProvisionFields(request NativeProvisionAdmissionRequest) NativeProvisionAdmissionRequest {
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.RuntimeSlotKey = strings.ToLower(strings.TrimSpace(request.RuntimeSlotKey))
	request.RuntimeSlotID = strings.TrimSpace(request.RuntimeSlotID)
	if request.RuntimeSlotGeneration == 0 {
		request.RuntimeSlotGeneration = 1
	}
	request.RuntimeServerID = strings.TrimSpace(request.RuntimeServerID)
	request.OwnerSubjectID = strings.TrimSpace(request.OwnerSubjectID)
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	request.DesiredSpecRef = strings.TrimSpace(request.DesiredSpecRef)
	request.Lease = cloneAdmissionLease(request.Lease)
	request.Lease.ID = vmlease.LeaseID(strings.TrimSpace(string(request.Lease.ID)))
	request.Lease.Subject.ID = strings.TrimSpace(request.Lease.Subject.ID)
	request.Lease.Subject.OrgID = strings.TrimSpace(request.Lease.Subject.OrgID)
	request.Lease.Resource.ProviderID = strings.ToLower(strings.TrimSpace(request.Lease.Resource.ProviderID))
	request.Lease.Resource.Region = strings.ToLower(strings.TrimSpace(request.Lease.Resource.Region))
	request.Server.InstanceID = strings.TrimSpace(request.Server.InstanceID)
	request.Server.StackID = strings.TrimSpace(request.Server.StackID)
	request.Server.Name = strings.TrimSpace(request.Server.Name)
	if request.ValidFor == 0 {
		request.ValidFor = vmleases.DefaultNativeAdmissionValidity
	}
	return request
}

func validateNativeAdmissionIdentity(request NativeProvisionAdmissionRequest) error {
	if incompleteNativeAdmissionIdentity(request) {
		return fmt.Errorf(
			"%w: tenant, runtime slot, lease, runtime server, owner, server name, idempotency key, and desired spec ref are required",
			ErrInvalidRequest,
		)
	}
	if request.Lease.Subject.OrgID != request.TenantID {
		return fmt.Errorf("%w: lease tenant does not match admission tenant", ErrInvalidRequest)
	}
	if !managedRuntimeSlotKeyPattern.MatchString(request.RuntimeSlotKey) {
		return fmt.Errorf("%w: runtime slot key is not canonical", ErrInvalidRequest)
	}
	if request.RuntimeSlotID != DeriveManagedRuntimeSlotID(request.TenantID, request.Server.StackID, request.RuntimeSlotKey) {
		return fmt.Errorf("%w: runtime slot id does not match tenant/stack/slot identity", ErrInvalidRequest)
	}
	return nil
}

func incompleteNativeAdmissionIdentity(request NativeProvisionAdmissionRequest) bool {
	return request.TenantID == "" || request.RuntimeSlotKey == "" || request.RuntimeSlotID == "" || request.RuntimeSlotGeneration == 0 ||
		request.RuntimeServerID == "" || request.OwnerSubjectID == "" || request.Server.StackID == "" ||
		request.IdempotencyKey == "" || len(request.IdempotencyKey) > 256 || request.Lease.ID == "" ||
		request.Server.Name == "" || request.DesiredSpecRef == ""
}

func validateNativeAdmissionLease(request NativeProvisionAdmissionRequest) error {
	if request.ValidFor < time.Minute || request.ValidFor > vmleases.MaxNativeAdmissionValidity {
		return fmt.Errorf("%w: native lease validity is outside the supported range", ErrInvalidRequest)
	}
	if !request.Lease.ValidFrom.IsZero() || !request.Lease.ValidUntil.IsZero() ||
		!request.Lease.RenewedAt.IsZero() || request.Lease.CancelledAt != nil {
		return fmt.Errorf("%w: native lease authority times must come from database time", ErrInvalidRequest)
	}
	if vmleases.ResourceGenerationID(request.Lease) != "" ||
		strings.TrimSpace(request.Lease.Metadata[vmleases.MetadataKeyDecommissionClaimDigest]) != "" {
		return fmt.Errorf("%w: caller-selected generation custody is forbidden", ErrInvalidRequest)
	}
	if request.Lease.DesiredState != vmlease.DesiredStateRunning &&
		request.Lease.DesiredState != vmlease.DesiredStateStopped {
		return fmt.Errorf("%w: native provision desired state must be running or stopped", ErrInvalidRequest)
	}
	return nil
}

func marshalNativeAdmissionDigest(request NativeProvisionAdmissionRequest) ([]byte, error) {
	digestPayload, err := json.Marshal(struct {
		Version               string                `json:"version"`
		OperationScope        string                `json:"operation_scope"`
		TenantID              string                `json:"tenant_id"`
		RuntimeSlotKey        string                `json:"runtime_slot_key"`
		RuntimeSlotID         string                `json:"runtime_slot_id"`
		RuntimeSlotGeneration uint64                `json:"runtime_slot_generation"`
		RuntimeServerID       string                `json:"runtime_server_id"`
		OwnerSubjectID        string                `json:"owner_subject_id"`
		IdempotencyKey        string                `json:"idempotency_key"`
		ValidForNanos         int64                 `json:"valid_for_nanos"`
		Lease                 vmlease.Lease         `json:"lease"`
		Server                NativeAdmissionServer `json:"server"`
		DesiredSpecRef        string                `json:"desired_spec_ref"`
		DesiredSpec           json.RawMessage       `json:"desired_spec"`
	}{
		Version: nativeAdmissionDigestVersion, OperationScope: nativeProvisionOperationScope,
		TenantID: request.TenantID, RuntimeSlotKey: request.RuntimeSlotKey, RuntimeSlotID: request.RuntimeSlotID,
		RuntimeSlotGeneration: request.RuntimeSlotGeneration,
		RuntimeServerID:       request.RuntimeServerID,
		OwnerSubjectID:        request.OwnerSubjectID, IdempotencyKey: request.IdempotencyKey,
		ValidForNanos: int64(request.ValidFor),
		Lease:         request.Lease, Server: request.Server,
		DesiredSpecRef: request.DesiredSpecRef, DesiredSpec: request.DesiredSpec,
	})
	if err != nil {
		return nil, fmt.Errorf("providercontrol: encode native admission digest: %w", err)
	}
	return digestPayload, nil
}

func canonicalAdmissionMetadata(metadata map[string]any) (map[string]any, error) {
	if metadata == nil {
		return nil, nil
	}
	payload, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("%w: server metadata must be valid JSON", ErrInvalidRequest)
	}
	canonical, err := canonicalJSON(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: server metadata must be valid JSON", ErrInvalidRequest)
	}
	var normalized map[string]any
	if err := json.Unmarshal(canonical, &normalized); err != nil {
		return nil, fmt.Errorf("%w: server metadata must be a JSON object", ErrInvalidRequest)
	}
	return normalized, nil
}

func cloneAdmissionLease(lease vmlease.Lease) vmlease.Lease {
	cloned := lease
	cloned.Metadata = maps.Clone(lease.Metadata)
	if lease.CancelledAt != nil {
		cancelledAt := *lease.CancelledAt
		cloned.CancelledAt = &cancelledAt
	}
	return cloned
}

func nativeServerDesiredState(state vmlease.DesiredState) (serverregistry.DesiredState, error) {
	switch state {
	case vmlease.DesiredStateRunning:
		return serverregistry.DesiredRunning, nil
	case vmlease.DesiredStateStopped:
		return serverregistry.DesiredStopped, nil
	default:
		return "", fmt.Errorf("%w: unsupported native desired state %q", ErrInvalidRequest, state)
	}
}
