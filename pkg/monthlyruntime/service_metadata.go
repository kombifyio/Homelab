package monthlyruntime

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/guardbootstrap"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func runtimeActionMetadata(resp *serverruntime.LeaseRuntimeActionResponse, action serverruntime.RuntimeAction) map[string]string {
	if resp == nil {
		return nil
	}
	metadata := cloneRuntimeActionMetadata(resp.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	put := func(key, value string) {
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key != "" && value != "" {
			metadata[key] = value
		}
	}
	put("runtime_last_action", string(action))
	put("runtime_observed_state", resp.ObservedState)
	put("runtime_lease_state", resp.LeaseState)
	if action == serverruntime.RuntimeActionStatus && reconnectProvesEnrollment(resp) {
		put("runtime_enrollment_status", enrollmentStatusEnrolled)
	}
	if resp.Status != nil {
		put("runtime_status_updated_at", resp.Status.UpdatedAt)
		put("runtime_public_ip", resp.Status.PublicIP)
		put("node_public_ip", resp.Status.PublicIP)
		put("public_ip", resp.Status.PublicIP)
		put("runtime_private_ip", resp.Status.PrivateIP)
		put("node_private_ip", resp.Status.PrivateIP)
	}
	if resp.SSH != nil {
		host := firstNonEmpty(resp.SSH.Host, resp.SSH.DisplayHost, resp.SSH.NodePublicIP, resp.SSH.NodePrivateIP)
		statusPublicIP := ""
		if resp.Status != nil {
			statusPublicIP = resp.Status.PublicIP
		}
		publicIP := firstNonEmpty(resp.SSH.NodePublicIP, statusPublicIP, host)
		privateIP := resp.SSH.NodePrivateIP
		put("runtime_ssh_host", host)
		put("runtime_host", host)
		put("runtime_public_ip", publicIP)
		put("node_public_ip", publicIP)
		put("public_ip", publicIP)
		put("runtime_private_ip", privateIP)
		put("node_private_ip", privateIP)
		put("runtime_ssh_user", resp.SSH.User)
		put("runtime_ssh_host_key", resp.SSH.HostKey)
		if resp.SSH.Port > 0 {
			put("runtime_ssh_port", strconv.Itoa(resp.SSH.Port))
		}
		putEncryptedRuntimeCredential(metadata, "runtime_ssh_private_key_enc", resp.SSH.PrivateKey)
		putEncryptedRuntimeCredential(metadata, "runtime_client_private_key_enc", resp.SSH.ClientPrivateKey)
		putEncryptedRuntimeCredential(metadata, "runtime_ssh_password_enc", resp.SSH.Password)
	}
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

func cloneRuntimeActionMetadata(metadata map[string]string) map[string]string {
	out := cloneMetadata(metadata)
	for key := range out {
		if runtimeActionMetadataSensitiveKey(key) || runtimeActionMetadataProviderIdentityKey(key) {
			delete(out, key)
		}
	}
	return out
}

func runtimeActionMetadataProviderIdentityKey(key string) bool {
	switch strings.TrimSpace(key) {
	case MetadataKeyProviderID, MetadataKeyLeaseProvider, MetadataKeySimulateProviderID:
		return true
	default:
		return false
	}
}

func runtimeActionMetadataSensitiveKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "private_key",
		"ssh_private_key",
		"runtime_ssh_private_key",
		"client_private_key",
		"runtime_client_private_key",
		"password",
		"ssh_password",
		"runtime_ssh_password",
		"key_path",
		"ssh_key_path",
		"runtime_ssh_key_path":
		return true
	default:
		return false
	}
}

func putEncryptedRuntimeCredential(metadata map[string]string, key, value string) {
	if metadata == nil {
		return
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	encrypted, ok := encryptRuntimeCredential(value)
	if !ok {
		return
	}
	if encrypted = strings.TrimSpace(encrypted); encrypted != "" {
		metadata[key] = encrypted
	}
}

func encryptRuntimeCredentialIfPossible(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	if auth.IsEncrypted(value) {
		return value, true
	}
	encryptor, err := auth.ConfiguredEncryptor()
	if err != nil {
		if errors.Is(err, auth.ErrKeyTooShort) {
			slog.Error("monthly_runtime_credential_encryption_misconfigured", "error", err)
		}
		return "", false
	}
	encrypted, err := encryptor.Encrypt(value)
	if err != nil {
		return "", false
	}
	return encrypted, true
}

func persistedSSHInfoResponse(tenantID string, lease vmlease.Lease, offeringID serverruntime.RuntimeOfferingID, action serverruntime.RuntimeAction) *serverruntime.LeaseRuntimeActionResponse {
	host := firstNonEmpty(
		lease.Metadata["runtime_ssh_host"],
		lease.Metadata["runtime_host"],
		lease.Metadata["runtime_public_ip"],
		lease.Metadata["node_public_ip"],
		lease.Metadata["public_ip"],
	)
	hostKey := strings.TrimSpace(lease.Metadata[vmleases.MetadataKeySSHHostKey])
	if host == "" || hostKey == "" {
		return nil
	}
	port := runtimeSSHPort(lease.Metadata["runtime_ssh_port"])
	user := firstNonEmpty(lease.Metadata["runtime_ssh_user"], guardbootstrap.ExecutionChannelUser)
	publicIP := firstNonEmpty(lease.Metadata["runtime_public_ip"], lease.Metadata["node_public_ip"], lease.Metadata["public_ip"], host)
	privateIP := firstNonEmpty(lease.Metadata["runtime_private_ip"], lease.Metadata["node_private_ip"])
	state := firstNonEmpty(lease.Metadata["runtime_observed_state"], string(lease.DesiredState), "unknown")
	updatedAt := firstNonEmpty(lease.Metadata["runtime_status_updated_at"], lease.RenewedAt.Format(time.RFC3339))
	return &serverruntime.LeaseRuntimeActionResponse{
		TenantID:      strings.TrimSpace(tenantID),
		LeaseID:       string(lease.ID),
		Action:        action,
		OfferingID:    offeringID,
		DesiredState:  string(lease.DesiredState),
		ObservedState: state,
		LeaseState:    firstNonEmpty(lease.Metadata["runtime_lease_state"], "valid"),
		SSHEnabled:    true,
		Status: &serverruntime.NodeStatus{
			ID:        strings.TrimSpace(lease.Resource.EngineVMID),
			State:     state,
			PublicIP:  publicIP,
			PrivateIP: privateIP,
			UpdatedAt: updatedAt,
		},
		SSH: &serverruntime.SSHInfo{
			Host:          host,
			DisplayHost:   host,
			User:          user,
			Port:          port,
			NodePublicIP:  publicIP,
			NodePrivateIP: privateIP,
			Command:       fmt.Sprintf("ssh -p %d %s@%s", port, user, host),
			HostKey:       hostKey,
		},
		Metadata: cloneMetadata(lease.Metadata),
	}
}

func runtimeSSHPort(value string) int {
	if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed > 0 {
		return parsed
	}
	return 22
}

func publicRuntimeResponse(resp *serverruntime.LeaseRuntimeActionResponse, lease vmlease.Lease) *RuntimeResponse {
	out := &RuntimeResponse{
		TenantID:          strings.TrimSpace(lease.Subject.OrgID),
		LeaseID:           string(lease.ID),
		RuntimeOfferingID: OfferingIDFromMetadata(lease.Metadata),
		DesiredState:      string(lease.DesiredState),
		EnrollmentStatus:  strings.TrimSpace(lease.Metadata["runtime_enrollment_status"]),
	}
	if runID := lease.Metadata[vmlease.MetadataRunID]; runID != "" {
		out.RunLifetime = &RunLifetimeResponse{RunID: runID, ExpiresAt: lease.ValidUntil}
	}
	if resp == nil {
		return out
	}
	out.TenantID = firstNonEmpty(resp.TenantID, out.TenantID)
	out.LeaseID = firstNonEmpty(resp.LeaseID, out.LeaseID)
	out.Action = resp.Action
	out.RuntimeOfferingID = firstRuntimeOfferingID(resp.OfferingID, out.RuntimeOfferingID)
	out.DesiredState = firstNonEmpty(resp.DesiredState, out.DesiredState)
	out.ObservedState = strings.TrimSpace(resp.ObservedState)
	out.LeaseState = strings.TrimSpace(resp.LeaseState)
	out.LeaseReason = strings.TrimSpace(resp.LeaseReason)
	if lease.CancelledAt != nil {
		out.DesiredState = string(lease.DesiredState)
		if out.ObservedState != runtimeObservedStateReconciliationPending {
			out.LeaseState = leaseStateCancelled
		}
	}
	out.SSHEnabled = resp.SSHEnabled
	out.Status = resp.Status
	out.SSH = resp.SSH
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstRuntimeOfferingID(values ...serverruntime.RuntimeOfferingID) serverruntime.RuntimeOfferingID {
	for _, value := range values {
		if strings.TrimSpace(string(value)) != "" {
			return value
		}
	}
	return ""
}
