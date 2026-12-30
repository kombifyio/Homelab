package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func (r *MonthlyRuntimeTargetResolver) leaseMetadataTargetOrPending(ctx context.Context, tenantID, leaseID string) (*ManagedRuntimeTarget, error) {
	if r == nil || r.Leases == nil {
		return nil, nil
	}
	lease, err := r.nativeActiveLease(ctx, tenantID, leaseID)
	if err != nil {
		return nil, err
	}
	if target := ManagedRuntimeTargetFromMetadata(lease.Metadata); target != nil {
		enriched, err := r.enrichTargetFromLeaseMetadata(target, lease.Metadata)
		if err != nil {
			return nil, err
		}
		target = enriched
		target.Source = firstNonEmpty(target.Source, "lease-metadata")
		return target, nil
	}
	status := strings.ToLower(strings.TrimSpace(lease.Metadata[metadataKeyRuntimeEnrollState]))
	switch status {
	case runtimeEnrollmentStatusFailed:
		return nil, r.leaseEnrollmentFailureFromLease(*lease, leaseID)
	case runtimeEnrollmentStatusPending, runtimeEnrollmentStatusRetrying:
		return nil, r.leaseEnrollmentPendingCauseFromLease(*lease, leaseID, monthlyruntime.ErrEnrollmentPending)
	default:
		return nil, nil
	}
}

func (r *MonthlyRuntimeTargetResolver) nativeActiveLease(ctx context.Context, tenantID, leaseID string) (*vmlease.Lease, error) {
	if r == nil || r.Leases == nil {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	record, err := r.Leases.GetInventory(ctx, strings.TrimSpace(tenantID), vmlease.LeaseID(strings.TrimSpace(leaseID)))
	if err != nil {
		return nil, err
	}
	if record == nil || !record.NativeActive() {
		return nil, monthlyruntime.ErrExecutionAuthorityInactive
	}
	lease := record.Lease
	return &lease, nil
}

func (r *MonthlyRuntimeTargetResolver) enrichTargetFromLeaseMetadata(target *ManagedRuntimeTarget, metadata map[string]string) (*ManagedRuntimeTarget, error) {
	target = cloneManagedRuntimeTarget(target)
	if target == nil || metadata == nil {
		return target, nil
	}
	var err error
	if target.SSHPrivateKey == "" {
		if target.SSHPrivateKey, err = r.decryptLeaseCredential(metadata, metadataKeyRuntimeSSHPrivateKey, "runtime_ssh_private_key"); err != nil {
			return nil, err
		}
	}
	if target.SSHClientPrivateKey == "" {
		if target.SSHClientPrivateKey, err = r.decryptLeaseCredential(metadata, metadataKeyRuntimeClientKey, "runtime_client_private_key"); err != nil {
			return nil, err
		}
	}
	if target.SSHPassword == "" {
		if target.SSHPassword, err = r.decryptLeaseCredential(metadata, metadataKeyRuntimeSSHPassword, "runtime_ssh_password"); err != nil {
			return nil, err
		}
	}
	return normalizeManagedRuntimeTarget(target), nil
}

var managedProviderCredentialResolver = func(string, time.Time) (string, error) {
	return "", nil
}

func attachManagedProviderCredential(target *ManagedRuntimeTarget, provider string) *ManagedRuntimeTarget {
	target = cloneManagedRuntimeTarget(target)
	if target == nil {
		return nil
	}
	privateKey, err := managedProviderCredentialResolver(strings.TrimSpace(provider), time.Now().UTC())
	if err != nil {
		return normalizeManagedRuntimeTarget(target)
	}
	privateKey = strings.TrimSpace(privateKey)
	if privateKey == "" {
		return normalizeManagedRuntimeTarget(target)
	}
	if target.SSHPrivateKey == "" {
		target.SSHPrivateKey = privateKey
		return normalizeManagedRuntimeTarget(target)
	}
	if target.SSHPrivateKey != privateKey {
		target.SSHProviderPrivateKey = privateKey
	}
	return normalizeManagedRuntimeTarget(target)
}

func (r *MonthlyRuntimeTargetResolver) decryptLeaseCredential(metadata map[string]string, keys ...string) (string, error) {
	for _, key := range keys {
		value := strings.TrimSpace(metadata[key])
		if value == "" {
			continue
		}
		if !auth.IsEncrypted(value) {
			return "", fmt.Errorf("%w: lease metadata %q must be encrypted for StackKits rollout handoff", ErrManagedRuntimeTargetCredentialFailed, key)
		}
		decrypt := defaultManagedRuntimeCredentialDecryptor
		if r != nil && r.CredentialDecryptor != nil {
			decrypt = r.CredentialDecryptor
		}
		plain, err := decrypt(value)
		if err != nil {
			return "", fmt.Errorf("%w: decrypt lease metadata %q: %v", ErrManagedRuntimeTargetCredentialFailed, key, err)
		}
		return strings.TrimSpace(plain), nil
	}
	return "", nil
}

func defaultManagedRuntimeCredentialDecryptor(value string) (string, error) {
	return auth.DecryptIfNeeded(auth.GetEncryptor(), value)
}

func (r *MonthlyRuntimeTargetResolver) leaseEnrollmentFailure(ctx context.Context, tenantID, leaseID string) error {
	if r == nil || r.Leases == nil {
		return nil
	}
	lease, err := r.nativeActiveLease(ctx, tenantID, leaseID)
	if err != nil {
		return err
	}
	return r.leaseEnrollmentFailureFromLease(*lease, leaseID)
}

func (r *MonthlyRuntimeTargetResolver) leaseEnrollmentFailureFromLease(lease vmlease.Lease, leaseID string) error {
	status := strings.ToLower(strings.TrimSpace(lease.Metadata[metadataKeyRuntimeEnrollState]))
	if status != runtimeEnrollmentStatusFailed {
		return nil
	}
	cause := strings.TrimSpace(lease.Metadata[metadataKeyRuntimeEnrollError])
	if cause == "" {
		cause = "runtime enrollment status is failed"
	}
	return fmt.Errorf("%w for lease %q: %s", ErrManagedRuntimeEnrollmentFailed, leaseID, cause)
}

func (r *MonthlyRuntimeTargetResolver) leaseEnrollmentPendingCause(ctx context.Context, tenantID, leaseID string, original error) error {
	if r == nil || r.Leases == nil {
		return nil
	}
	lease, err := r.nativeActiveLease(ctx, tenantID, leaseID)
	if err != nil {
		return err
	}
	return r.leaseEnrollmentPendingCauseFromLease(*lease, leaseID, original)
}

func (r *MonthlyRuntimeTargetResolver) leaseEnrollmentPendingCauseFromLease(lease vmlease.Lease, leaseID string, original error) error {
	status := strings.ToLower(strings.TrimSpace(lease.Metadata[metadataKeyRuntimeEnrollState]))
	switch status {
	case runtimeEnrollmentStatusFailed, runtimeEnrollmentStatusPending:
		if status == runtimeEnrollmentStatusFailed {
			return nil
		}
	case runtimeEnrollmentStatusRetrying:
	default:
		if status == "" {
			return nil
		}
	}
	cause := strings.TrimSpace(lease.Metadata[metadataKeyRuntimeEnrollError])
	if cause == "" {
		if status == runtimeEnrollmentStatusPending {
			return fmt.Errorf("managed runtime lease enrollment pending for lease %q: %w", leaseID, original)
		}
		return nil
	}
	return fmt.Errorf("managed runtime lease enrollment %s for lease %q: %s: %w", status, leaseID, cause, original)
}

func managedRuntimeTargetHasRuntimeActionCredential(target *ManagedRuntimeTarget) bool {
	target = normalizeManagedRuntimeTarget(target)
	return target != nil && firstNonEmpty(target.DockerHost, target.SSHClientPrivateKey, target.SSHPrivateKey, target.SSHProviderPrivateKey, target.SSHPassword) != ""
}

func managedRuntimeTargetHasSSHCredential(target *ManagedRuntimeTarget) bool {
	target = normalizeManagedRuntimeTarget(target)
	return target != nil && firstNonEmpty(target.SSHClientPrivateKey, target.SSHPrivateKey, target.SSHProviderPrivateKey, target.SSHPassword) != ""
}

func runtimeActionTargetHasSSHCredential(target *RuntimeActionTarget) bool {
	target = normalizeRuntimeActionTarget(target)
	return target != nil && firstNonEmpty(target.ClientPrivateKey, target.PrivateKey, target.ProviderPrivateKey, target.Password) != ""
}

func managedRuntimeTargetCredentialUnavailableError(leaseID string, target *ManagedRuntimeTarget) error {
	source := "managed-runtime"
	if target != nil {
		source = firstNonEmpty(target.Source, source)
	}
	detail := "RuntimeActionSSHInfo must provide private_key, client_private_key, password, or docker_host for StackKits rollout"
	if strings.TrimSpace(leaseID) == "" {
		return fmt.Errorf("%w: %s target has no transportable rollout credential: %s", ErrManagedRuntimeTargetCredentialFailed, source, detail)
	}
	return fmt.Errorf("%w for lease %q: %s target has no transportable rollout credential: %s", ErrManagedRuntimeTargetCredentialFailed, leaseID, source, detail)
}

func managedRuntimeTargetCredentialUnavailableAfterRuntimeActionError(leaseID string, target *ManagedRuntimeTarget, cause error) error {
	if managedRuntimeTargetCredentialLookupTimedOut(cause) {
		source := "managed-runtime"
		if target != nil {
			source = firstNonEmpty(target.Source, source)
		}
		detail := "RuntimeActionSSHInfo must provide private_key, client_private_key, password, or docker_host for StackKits rollout"
		if strings.TrimSpace(leaseID) == "" {
			return fmt.Errorf("managed runtime target credential lookup pending: %s target has no transportable rollout credential yet: %s; RuntimeActionSSHInfo failed before returning a transportable credential: %w", source, detail, cause)
		}
		return fmt.Errorf("managed runtime target credential lookup pending for lease %q: %s target has no transportable rollout credential yet: %s; RuntimeActionSSHInfo failed before returning a transportable credential: %w", leaseID, source, detail, cause)
	}
	err := managedRuntimeTargetCredentialUnavailableError(leaseID, target)
	if cause == nil {
		return err
	}
	return fmt.Errorf("%w; RuntimeActionSSHInfo failed before returning a transportable credential: %v", err, cause)
}

func managedRuntimeTargetCredentialLookupTimedOut(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "context deadline exceeded") ||
		strings.Contains(text, "timed out") ||
		strings.Contains(text, "timeout")
}
