package providercontrol

import (
	"encoding/json"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
)

func assembleCatalogExecutionProfile(
	tenantID string,
	row catalogProfileRow,
	handle credentialHandleRow,
) (ExecutionProfile, error) {
	capabilityHash := sha256Digest(row.CapabilitySnapshot)
	custodyHash, err := credentialCustodyHash(tenantID, handle)
	if err != nil || custodyHash != handle.PersistedCustodyHash {
		return ExecutionProfile{}, unavailableProfile("credential custody digest mismatch", err)
	}
	connectionHash, err := credentialConnectionHash(tenantID, handle)
	if err != nil || connectionHash != handle.PersistedConnectionHash {
		return ExecutionProfile{}, unavailableProfile("provider connection digest mismatch", err)
	}
	managedBootstrapRequirements, declared, err := normalizeManagedBootstrapNetworkFromSnapshot(row.CapabilitySnapshot)
	if err != nil {
		return ExecutionProfile{}, unavailableProfile("managed bootstrap network capability is invalid", err)
	}
	var managedBootstrapNetwork *ManagedBootstrapNetworkProfile
	if declared {
		resolved, resolveErr := ManagedBootstrapNetworkProfileFor(row.ProviderID, row.AdapterID, managedBootstrapRequirements)
		if resolveErr != nil {
			return ExecutionProfile{}, unavailableProfile("managed bootstrap network execution profile is unavailable", resolveErr)
		}
		managedBootstrapNetwork = &resolved
	}
	executionProfileHash, err := stableProfileHash(struct {
		Version                string                `json:"version"`
		CatalogVersion         string                `json:"catalog_version"`
		ProviderID             string                `json:"provider_id"`
		AdapterID              string                `json:"adapter_id"`
		CredentialMode         CredentialMode        `json:"credential_mode"`
		RuntimeProfileID       string                `json:"runtime_profile_id"`
		OfferingID             string                `json:"offering_id"`
		CanPause               bool                  `json:"can_pause"`
		StopEffect             string                `json:"stop_effect"`
		CanRecreate            bool                  `json:"can_recreate"`
		CapabilitySnapshotHash string                `json:"capability_snapshot_hash"`
		AdapterManifestHash    string                `json:"adapter_manifest_hash"`
		ProvisionDispatchMode  ProvisionDispatchMode `json:"provision_dispatch_mode"`
		CustodyHash            string                `json:"custody_hash"`
		ConnectionHash         string                `json:"connection_hash"`
	}{
		Version: "providercontrol/execution-profile/v2", CatalogVersion: row.CatalogVersion,
		ProviderID: row.ProviderID, AdapterID: row.AdapterID, CredentialMode: row.CredentialMode,
		RuntimeProfileID: row.RuntimeProfileID, OfferingID: row.OfferingID,
		CanPause: row.CanPause, StopEffect: row.StopEffect, CanRecreate: row.CanRecreate,
		CapabilitySnapshotHash: capabilityHash, AdapterManifestHash: row.AdapterManifestHash,
		CustodyHash: custodyHash, ConnectionHash: connectionHash,
		ProvisionDispatchMode: row.ProvisionDispatchMode,
	})
	if err != nil {
		return ExecutionProfile{}, unavailableProfile("hash execution profile", err)
	}
	return ExecutionProfile{
		ProviderID: row.ProviderID, AdapterID: row.AdapterID,
		CredentialMode: row.CredentialMode, RuntimeProfileID: row.RuntimeProfileID,
		OfferingID: row.OfferingID, CatalogVersion: row.CatalogVersion,
		CapabilitySnapshotHash: capabilityHash,
		AdapterManifestHash:    row.AdapterManifestHash,
		ProvisionDispatchMode:  row.ProvisionDispatchMode,
		CustodyRef:             handle.CustodyRef, CustodyHash: custodyHash,
		ConnectionRef: handle.ConnectionRef, ConnectionHash: connectionHash,
		ManagedBootstrapNetwork: managedBootstrapNetwork,
		ExecutionProfileHash:    executionProfileHash,
	}, nil
}

func credentialCustodyHash(tenantID string, handle credentialHandleRow) (string, error) {
	return stableProfileHash(struct {
		Version        string         `json:"version"`
		TenantID       string         `json:"tenant_id"`
		HandleID       string         `json:"handle_id"`
		HandleVersion  int64          `json:"handle_version"`
		ProviderID     string         `json:"provider_id"`
		CredentialMode CredentialMode `json:"credential_mode"`
		SubjectKind    string         `json:"subject_kind"`
		SubjectID      string         `json:"subject_id"`
		GrantID        string         `json:"grant_id"`
		Scope          string         `json:"credential_scope"`
		CustodyRef     string         `json:"custody_ref"`
	}{
		Version: "providercontrol/custody-handle/v1", TenantID: tenantID,
		HandleID: handle.HandleID, HandleVersion: handle.HandleVersion,
		ProviderID: handle.ProviderID, CredentialMode: handle.CredentialMode,
		SubjectKind: handle.SubjectKind, SubjectID: handle.SubjectID,
		GrantID: handle.GrantID, Scope: handle.Scope, CustodyRef: handle.CustodyRef,
	})
}

func credentialConnectionHash(tenantID string, handle credentialHandleRow) (string, error) {
	return stableProfileHash(struct {
		Version        string         `json:"version"`
		TenantID       string         `json:"tenant_id"`
		HandleID       string         `json:"handle_id"`
		HandleVersion  int64          `json:"handle_version"`
		ProviderID     string         `json:"provider_id"`
		CredentialMode CredentialMode `json:"credential_mode"`
		ConnectionRef  string         `json:"connection_ref"`
	}{
		Version: "providercontrol/connection-handle/v1", TenantID: tenantID,
		HandleID: handle.HandleID, HandleVersion: handle.HandleVersion,
		ProviderID: handle.ProviderID, CredentialMode: handle.CredentialMode,
		ConnectionRef: handle.ConnectionRef,
	})
}

func stableProfileHash(value any) (string, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return sha256Digest(payload), nil
}

func canonicalCatalogCapabilities(payload json.RawMessage) (json.RawMessage, error) {
	canonical, err := canonicalJSON(payload)
	if err != nil || len(canonical) > 16*1024 {
		return nil, unavailableProfile("capability snapshot is invalid", err)
	}
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal(canonical, &snapshot); err != nil || snapshot == nil {
		return nil, unavailableProfile("capability snapshot is invalid", err)
	}
	for key, value := range snapshot {
		switch key {
		case "regions", "zones", "instance_types", "architectures":
			if !validCapabilityStringArray(value) {
				return nil, unavailableProfile("capability snapshot is invalid", nil)
			}
		case "network":
			if !validCapabilityNetworkObject(value) {
				return nil, unavailableProfile("capability snapshot is invalid", nil)
			}
		case "storage":
			if !validStorageCapabilities(value) {
				return nil, unavailableProfile("capability snapshot is invalid", nil)
			}
		default:
			return nil, unavailableProfile("capability snapshot is invalid", nil)
		}
	}
	return canonical, nil
}

func validCapabilityStringArray(payload json.RawMessage) bool {
	var values []string
	if err := json.Unmarshal(payload, &values); err != nil || values == nil || len(values) > 32 {
		return false
	}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if !canonicalCatalogIdentifier(value) {
			return false
		}
		if _, duplicate := seen[value]; duplicate {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}

func validStorageCapabilities(payload json.RawMessage) bool {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(payload, &values); err != nil || values == nil {
		return false
	}
	for key, raw := range values {
		switch key {
		case "volume_types":
			if !validCapabilityStringArray(raw) {
				return false
			}
		case "snapshots", "online_resize":
			if string(raw) == "null" {
				return false
			}
			var value bool
			if err := json.Unmarshal(raw, &value); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func canonicalCatalogIdentifier(value string) bool {
	return catalogIdentifierPattern.MatchString(value) && value == strings.TrimSpace(value)
}

func canonicalProviderID(value string) bool {
	if !canonicalCatalogIdentifier(value) {
		return false
	}
	return !providercatalog.IsCompositeProviderAlias(value)
}
