package providercontrol

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/internal/safeconv"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"strconv"
	"strings"
)

type supportReplacementSourceMetadata struct {
	StackName string
	Region    string
	StackKit  string
	NodeRole  string
	Services  []string
}

func resolveSupportReplacementProvisionInputsTx(
	ctx context.Context,
	tx *sql.Tx,
	req SupportReplacementProvisionRequest,
	sr SupportReplacementRecord,
) (string, int64, supportReplacementSourceMetadata, error) {
	var slotKey string
	if err := tx.QueryRowContext(ctx, `
		SELECT slot_key
		FROM managed_runtime_server_slots
		WHERE tenant_id = $1 AND slot_id = $2
	`, sr.TenantID, sr.RuntimeSlotID).Scan(&slotKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("%w: managed runtime slot %q not found", ErrNativeAdmissionConflict, sr.RuntimeSlotID)
		}
		return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("providercontrol: load support replacement slot key: %w", err)
	}
	slotKey = strings.ToLower(strings.TrimSpace(slotKey))
	if reqKey := strings.ToLower(strings.TrimSpace(req.RuntimeSlotKey)); reqKey != "" && reqKey != slotKey {
		return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("%w: requested runtime_slot_key %q does not match slot %q", ErrNativeAdmissionConflict, reqKey, slotKey)
	}

	var destOrdinal int64
	if sr.DestinationGenerationOrdinal != nil && *sr.DestinationGenerationOrdinal > 0 {
		destOrdinal = *sr.DestinationGenerationOrdinal
	} else {
		var maxOrdinal int64
		if err := tx.QueryRowContext(ctx, `
			SELECT coalesce(max(generation_ordinal), 0)
			FROM managed_runtime_server_slot_generations
			WHERE tenant_id = $1 AND slot_id = $2
		`, sr.TenantID, sr.RuntimeSlotID).Scan(&maxOrdinal); err != nil {
			return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("providercontrol: compute destination slot ordinal: %w", err)
		}
		destOrdinal = maxOrdinal + 1
	}
	if destOrdinal < 1 {
		// The ordinal is carried as an unsigned slot generation below; a
		// non-positive value must be refused, not clamped to 0.
		return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("%w: destination ordinal %d must be positive", ErrNativeAdmissionConflict, destOrdinal)
	}
	if destOrdinal <= sr.SourceGenerationOrdinal {
		return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("%w: destination ordinal %d must exceed source ordinal %d", ErrNativeAdmissionConflict, destOrdinal, sr.SourceGenerationOrdinal)
	}

	var meta supportReplacementSourceMetadata
	var servicesCSV string
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(NULLIF(BTRIM(l.lease_json->'metadata'->>'stack_name'), ''), NULLIF(BTRIM(s.name), ''), $3),
			COALESCE(NULLIF(BTRIM(l.lease_json->'metadata'->>'provider_region'), ''), NULLIF(BTRIM(l.lease_json->'resource'->>'region'), ''), 'de/fra/2'),
			COALESCE(NULLIF(BTRIM(l.lease_json->'metadata'->>'stackkit'), ''), 'cloud-kit'),
			COALESCE(NULLIF(BTRIM(l.lease_json->'metadata'->>'node_role'), ''), 'foundation'),
			COALESCE(NULLIF(BTRIM(l.lease_json->'metadata'->>'requested_services'), ''), '')
		FROM techstack_vm_leases AS l
		LEFT JOIN servers AS s
		  ON s.tenant_id = l.tenant_id
		 AND s.id = $4
		WHERE l.tenant_id = $1 AND l.id = $2
	`, sr.TenantID, sr.SourceLeaseID, sr.StackID, sr.SourceServerID).Scan(
		&meta.StackName, &meta.Region, &meta.StackKit, &meta.NodeRole, &servicesCSV,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("%w: source lease %q not found", ErrNativeAdmissionConflict, sr.SourceLeaseID)
		}
		return "", 0, supportReplacementSourceMetadata{}, fmt.Errorf("providercontrol: load source lease metadata: %w", err)
	}
	for _, item := range strings.Split(servicesCSV, ",") {
		if item = strings.TrimSpace(item); item != "" {
			meta.Services = append(meta.Services, item)
		}
	}
	if meta.Services == nil {
		meta.Services = []string{}
	}
	return slotKey, destOrdinal, meta, nil
}

func supportReplacementStableID(prefix string, parts ...string) string {
	hash := sha256.New()
	for _, part := range parts {
		_, _ = hash.Write([]byte(part))
		_, _ = hash.Write([]byte{0})
	}
	return prefix + "-" + hex.EncodeToString(hash.Sum(nil)[:16])
}

func buildSupportReplacementNativeRequest(
	req SupportReplacementProvisionRequest,
	sr SupportReplacementRecord,
	slotKey string,
	destOrdinal int64,
	sourceMeta supportReplacementSourceMetadata,
) (NativeProvisionAdmissionRequest, error) {
	ordinalText := strconv.FormatInt(destOrdinal, 10)
	leaseID := vmlease.LeaseID(supportReplacementStableID("lease", sr.TenantID, sr.StackID, slotKey, ordinalText))
	serverID := strings.TrimSpace(req.RuntimeServerID)
	if serverID == "" {
		serverID = runtimeidentity.LeaseServerID(string(leaseID))
	}
	idempotencyKey := strings.TrimSpace(req.IdempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = "support-replacement-provision:" + sr.ReplacementID
	}
	region := strings.TrimSpace(req.Region)
	if region == "" && sourceMeta.Region != "" {
		// The source is an IONOS server. Its lease can name a place it was never
		// built in; the replacement goes where the server really stands.
		region = monthlyruntime.NormalizeIONOSDatacenter(sourceMeta.Region)
	}
	if region == "" {
		region = "de/fra/2"
	}
	stackName := strings.TrimSpace(sourceMeta.StackName)
	if stackName == "" {
		stackName = sr.StackID
	}
	stackkit := strings.TrimSpace(sourceMeta.StackKit)
	if stackkit == "" {
		stackkit = "cloud-kit"
	}
	nodeRole := strings.TrimSpace(sourceMeta.NodeRole)
	if nodeRole == "" {
		nodeRole = "foundation"
	}
	serverName := strings.TrimSpace(req.ServerName)
	if serverName == "" {
		serverName = "memory-cube-s-" + sr.StackID + "-" + ordinalText
	}
	instanceID := strings.TrimSpace(req.InstanceID)
	desiredSpecRef := strings.TrimSpace(req.DesiredSpecRef)
	if desiredSpecRef == "" {
		desiredSpecRef = "desired-spec://homelab/leases/" + string(leaseID) + "/revisions/1"
	}
	desiredSpec := req.DesiredSpec
	if len(desiredSpec) == 0 {
		services := sourceMeta.Services
		if services == nil {
			services = []string{}
		}
		payload, err := json.Marshal(struct {
			SchemaVersion               string   `json:"schema_version"`
			ProviderID                  string   `json:"provider_id"`
			OfferingID                  string   `json:"offering_id"`
			ProviderPackage             string   `json:"provider_package"`
			ProviderExecutionOfferingID string   `json:"provider_execution_offering_id"`
			Region                      string   `json:"region"`
			StackID                     string   `json:"stack_id"`
			StackName                   string   `json:"stack_name"`
			StackKit                    string   `json:"stackkit"`
			NodeRole                    string   `json:"node_role"`
			RuntimeSlotKey              string   `json:"runtime_slot_key"`
			RuntimeSlotGeneration       uint64   `json:"runtime_slot_generation"`
			Services                    []string `json:"services"`
			SupportReplacementID        string   `json:"support_replacement_id"`
			NoChargeConfirmed           bool     `json:"no_charge_confirmed"`
		}{
			SchemaVersion:               "homelab/provider-desired-spec/v2",
			ProviderID:                  SupportReplacementTargetProvider,
			OfferingID:                  SupportReplacementTargetPackageID,
			ProviderPackage:             SupportReplacementTargetVariantName,
			ProviderExecutionOfferingID: SupportReplacementTargetProductSlug,
			Region:                      region,
			StackID:                     sr.StackID,
			StackName:                   stackName,
			StackKit:                    stackkit,
			NodeRole:                    nodeRole,
			RuntimeSlotKey:              slotKey,
			RuntimeSlotGeneration:       safeconv.Int64ToUint64(destOrdinal),
			Services:                    services,
			SupportReplacementID:        sr.ReplacementID,
			NoChargeConfirmed:           true,
		})
		if err != nil {
			return NativeProvisionAdmissionRequest{}, fmt.Errorf("providercontrol: encode support replacement desired spec: %w", err)
		}
		desiredSpec = payload
	}
	leaseMetadata := map[string]string{
		runtimeOfferingMetadataKey:                            string(serverruntime.RuntimeOfferingStandard),
		monthlyruntime.MetadataKeyProviderPackage:             SupportReplacementTargetVariantName,
		monthlyruntime.MetadataKeyProviderExecutionOfferingID: SupportReplacementTargetProductSlug,
		"stack_id":                            sr.StackID,
		"stack_name":                          stackName,
		"stackkit":                            stackkit,
		"node_role":                           nodeRole,
		"server_node_role":                    nodeRole,
		"requested_services":                  strings.Join(sourceMeta.Services, ","),
		"runtime_slot_key":                    slotKey,
		"runtime_slot_id":                     sr.RuntimeSlotID,
		"runtime_slot_generation":             ordinalText,
		"provider_region":                     region,
		monthlyruntime.MetadataKeyRuntimeLane: serverruntime.RuntimeLaneMonthly,
		monthlyruntime.MetadataKeyServerMode:  serverruntime.RuntimeLaneMonthly,
		monthlyruntime.MetadataKeyBillingMode: monthlyruntime.BillingSubscription,
		"support_replacement":                 sr.ReplacementID,
		"no_charge_confirmed":                 "true",
	}
	lease := vmlease.Lease{
		ID: leaseID,
		Subject: vmlease.Subject{
			Kind:  vmlease.SubjectUser,
			ID:    sr.OwnerSubjectID,
			OrgID: sr.TenantID,
		},
		Resource: vmlease.ResourceRef{
			ProviderID: SupportReplacementTargetProvider,
			Region:     region,
		},
		DesiredState:   vmlease.DesiredStateRunning,
		BillingMode:    vmlease.BillingModeSubscription,
		LifecycleClass: vmlease.LifecycleClassSubscription,
		RestartPolicy:  vmlease.RestartPolicyOnUnexpectedStop,
		RecreatePolicy: vmlease.RecreatePolicyManual,
		Metadata:       leaseMetadata,
	}
	return NativeProvisionAdmissionRequest{
		TenantID:              sr.TenantID,
		RuntimeSlotKey:        slotKey,
		RuntimeSlotID:         sr.RuntimeSlotID,
		RuntimeSlotGeneration: safeconv.Int64ToUint64(destOrdinal),
		RuntimeServerID:       serverID,
		OwnerSubjectID:        sr.OwnerSubjectID,
		IdempotencyKey:        idempotencyKey,
		ValidFor:              req.ValidFor,
		Lease:                 lease,
		Server: NativeAdmissionServer{
			InstanceID: instanceID,
			StackID:    sr.StackID,
			Name:       serverName,
			Metadata: map[string]any{
				"provider_id":             SupportReplacementTargetProvider,
				"offering_id":             SupportReplacementTargetPackageID,
				"stackkit":                stackkit,
				"node_role":               nodeRole,
				"runtime_slot_key":        slotKey,
				"runtime_slot_id":         sr.RuntimeSlotID,
				"runtime_slot_generation": safeconv.Int64ToUint64(destOrdinal),
				"support_replacement_id":  sr.ReplacementID,
				"target_product_slug":     SupportReplacementTargetProductSlug,
				"target_variant_name":     SupportReplacementTargetVariantName,
				"target_provider_profile": SupportReplacementTargetProviderProfile,
				"no_charge_confirmed":     true,
			},
		},
		DesiredSpecRef:       desiredSpecRef,
		DesiredSpec:          desiredSpec,
		SupportReplacementID: sr.ReplacementID,
	}, nil
}

func normalizeSupportReplacementProvision(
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

func normalizeSupportReplacementAuthorization(
	req AuthorizeSupportReplacementRequest,
) (AuthorizeSupportReplacementRequest, string, error) {
	norm := AuthorizeSupportReplacementRequest{
		TenantID:               strings.TrimSpace(req.TenantID),
		ReplacementID:          strings.TrimSpace(req.ReplacementID),
		OwnerSubjectID:         strings.TrimSpace(req.OwnerSubjectID),
		StackID:                strings.TrimSpace(req.StackID),
		SourceLeaseID:          strings.TrimSpace(req.SourceLeaseID),
		CaseRef:                strings.TrimSpace(req.CaseRef),
		Reason:                 strings.TrimSpace(req.Reason),
		AuthorizedBy:           strings.TrimSpace(req.AuthorizedBy),
		ReasonCategory:         strings.TrimSpace(req.ReasonCategory),
		OwnerDecisionRef:       strings.TrimSpace(req.OwnerDecisionRef),
		EvidenceRef:            strings.TrimSpace(req.EvidenceRef),
		IdempotencyKey:         strings.TrimSpace(req.IdempotencyKey),
		NoChargeConfirmed:      req.NoChargeConfirmed,
		TargetProvider:         strings.TrimSpace(req.TargetProvider),
		TargetPackageID:        strings.TrimSpace(req.TargetPackageID),
		TargetVariantName:      strings.TrimSpace(req.TargetVariantName),
		TargetProductSlug:      strings.TrimSpace(req.TargetProductSlug),
		TargetExecutionProfile: strings.TrimSpace(req.TargetExecutionProfile),
		TargetProviderProfile:  strings.TrimSpace(req.TargetProviderProfile),
	}
	if norm.TenantID == "" || (norm.SourceLeaseID == "" && norm.StackID == "") ||
		norm.CaseRef == "" || norm.Reason == "" || norm.AuthorizedBy == "" || norm.EvidenceRef == "" || norm.IdempotencyKey == "" {
		return AuthorizeSupportReplacementRequest{}, "", fmt.Errorf("%w: tenant_id, source_lease_id or stack_id, case_ref, reason, authorized_by, evidence_ref, and idempotency_key are required", ErrInvalidRequest)
	}
	switch norm.ReasonCategory {
	case SupportReplacementReasonOutOfMemory, SupportReplacementReasonMemoryPressure, SupportReplacementReasonTooSmallForApps:
	default:
		return AuthorizeSupportReplacementRequest{}, "", fmt.Errorf("%w: reason_category must be out_of_memory, memory_pressure or too_small_for_apps", ErrInvalidRequest)
	}
	if !norm.NoChargeConfirmed {
		return AuthorizeSupportReplacementRequest{}, "", fmt.Errorf("%w: no_charge_confirmed must be true for free Memory Cube S support replacement", ErrInvalidRequest)
	}
	if (norm.TargetProvider != "" && norm.TargetProvider != SupportReplacementTargetProvider) ||
		(norm.TargetPackageID != "" && norm.TargetPackageID != SupportReplacementTargetPackageID) ||
		(norm.TargetVariantName != "" && norm.TargetVariantName != SupportReplacementTargetVariantName) ||
		(norm.TargetProductSlug != "" && norm.TargetProductSlug != SupportReplacementTargetProductSlug) ||
		(norm.TargetExecutionProfile != "" && norm.TargetExecutionProfile != SupportReplacementTargetExecutionProfile) ||
		(norm.TargetProviderProfile != "" && norm.TargetProviderProfile != SupportReplacementTargetProviderProfile) {
		return AuthorizeSupportReplacementRequest{}, "", fmt.Errorf("%w: support replacement target is strictly pinned to IONOS Memory Cube S", ErrInvalidRequest)
	}
	payload, _ := json.Marshal(struct {
		TenantID               string `json:"tenant_id"`
		ReplacementID          string `json:"replacement_id"`
		OwnerSubjectID         string `json:"owner_subject_id"`
		StackID                string `json:"stack_id"`
		SourceLeaseID          string `json:"source_lease_id"`
		CaseRef                string `json:"case_ref"`
		Reason                 string `json:"reason"`
		AuthorizedBy           string `json:"authorized_by"`
		EvidenceRef            string `json:"evidence_ref"`
		TargetProductSlug      string `json:"target_product_slug"`
		TargetExecutionProfile string `json:"target_execution_profile"`
		TargetProviderProfile  string `json:"target_provider_profile"`
		NoChargeConfirmed      bool   `json:"no_charge_confirmed"`
		ReasonCategory         string `json:"reason_category"`
		OwnerDecisionRef       string `json:"owner_decision_ref"`
	}{
		TenantID:               norm.TenantID,
		ReplacementID:          norm.ReplacementID,
		OwnerSubjectID:         norm.OwnerSubjectID,
		StackID:                norm.StackID,
		SourceLeaseID:          norm.SourceLeaseID,
		CaseRef:                norm.CaseRef,
		Reason:                 norm.Reason,
		AuthorizedBy:           norm.AuthorizedBy,
		EvidenceRef:            norm.EvidenceRef,
		TargetProductSlug:      SupportReplacementTargetProductSlug,
		TargetExecutionProfile: SupportReplacementTargetExecutionProfile,
		TargetProviderProfile:  SupportReplacementTargetProviderProfile,
		NoChargeConfirmed:      true,
		ReasonCategory:         norm.ReasonCategory,
		OwnerDecisionRef:       norm.OwnerDecisionRef,
	})
	sum := sha256.Sum256(payload)
	return norm, "sha256:" + hex.EncodeToString(sum[:]), nil
}
