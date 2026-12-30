package providercontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

func (p *postgresProviderReceiptRuntimeProjector) ApplyTx(
	ctx context.Context,
	tx *sql.Tx,
	prepared preparedProviderReceiptRuntimeProjection,
) error {
	if prepared.serverEvent != nil {
		result, eventErr := p.servers.ApplyServerEventTx(ctx, tx, *prepared.serverEvent)
		if eventErr != nil {
			return fmt.Errorf("providercontrol: project provider receipt to runtime server: %w", eventErr)
		}
		if result == nil || !result.Applied || result.Server == nil {
			return fmt.Errorf("%w: provider receipt runtime server projection was not applied", ErrLedgerConflict)
		}
	}
	if prepared.capacityRelease != nil {
		if releaseErr := insertManagedRuntimeCapacityReleaseTx(ctx, tx, *prepared.capacityRelease); releaseErr != nil {
			return releaseErr
		}
	}
	if prepared.runtimeTarget != nil {
		if targetErr := projectProviderRuntimeTargetTx(ctx, tx, *prepared.runtimeTarget); targetErr != nil {
			return targetErr
		}
	}
	return nil
}

func runtimeTargetFromProviderReceipt(
	record OperationRecord,
	receipt providerexecutor.Receipt,
) (*providerRuntimeTargetProjection, error) {
	serverID := ""
	publicIP := ""
	for _, resource := range receipt.Resources {
		switch resource.BindingID {
		case runtimeServerBindingID:
			if serverID != "" {
				return nil, fmt.Errorf("%w: provider receipt contains duplicate runtime server roles", ErrCleanupCustody)
			}
			parsed, parseErr := runtimeServerIDFromNativeRef(resource.NativeRef)
			if parseErr != nil {
				return nil, fmt.Errorf("%w: invalid runtime server reference: %v", ErrCleanupCustody, parseErr)
			}
			serverID = parsed
		case runtimePublicIPBindingID:
			if publicIP != "" {
				return nil, fmt.Errorf("%w: provider receipt contains duplicate runtime public IP roles", ErrCleanupCustody)
			}
			parsed, parseErr := runtimePublicIPv4FromNativeRef(resource.NativeRef)
			if parseErr != nil {
				return nil, fmt.Errorf("%w: invalid runtime public IP reference: %v", ErrCleanupCustody, parseErr)
			}
			publicIP = parsed
		}
	}
	if serverID == "" || publicIP == "" {
		return nil, fmt.Errorf("%w: provider receipt is missing an exact runtime target", ErrCleanupCustody)
	}
	return &providerRuntimeTargetProjection{
		TenantID: record.Command.TenantID, LeaseID: record.Command.LeaseID,
		RuntimeServerID:      record.Command.RuntimeServerID,
		ResourceGenerationID: record.Command.ResourceGenerationID,
		ProviderID:           record.Command.ProviderID, EngineVMID: serverID, PublicIP: publicIP,
		ObservedAt: receipt.IssuedAt.UTC(),
	}, nil
}

func runtimeServerIDFromNativeRef(nativeRef string) (string, error) {
	parsed, err := parseRuntimeNativeRef(nativeRef)
	if err != nil {
		return "", err
	}
	if parsed.RawPath != "" || parsed.Opaque != "" {
		return "", errors.New("encoded or opaque paths are not accepted")
	}
	if (parsed.Scheme == "" && (parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/"))) ||
		(parsed.Scheme != "" && parsed.Host == "") {
		return "", errors.New("server reference must be an absolute path or hierarchical URI")
	}
	if strings.HasSuffix(parsed.Path, "/") {
		return "", errors.New("server reference must end with an exact identifier")
	}
	path := strings.Trim(parsed.Path, "/")
	if path == "" {
		return "", errors.New("server path is empty")
	}
	parts := strings.Split(path, "/")
	serverID := parts[len(parts)-1]
	if serverID == "" || serverID == "." || serverID == ".." ||
		strings.IndexFunc(serverID, unicode.IsSpace) >= 0 {
		return "", errors.New("server identifier is invalid")
	}
	return serverID, nil
}

func runtimePublicIPv4FromNativeRef(nativeRef string) (string, error) {
	parsed, err := parseRuntimeNativeRef(nativeRef)
	if err != nil {
		return "", err
	}
	if parsed.Scheme == "" || parsed.Opaque != "" || parsed.Path != "" || parsed.RawPath != "" ||
		parsed.Port() != "" {
		return "", errors.New("public IP reference must be an authority-only URI")
	}
	address, err := netip.ParseAddr(parsed.Hostname())
	if err != nil || !address.Is4() || !address.IsGlobalUnicast() || address.IsPrivate() ||
		sharedIPv4AddressSpace.Contains(address) {
		return "", errors.New("public IP reference must contain a publicly routable IPv4 address")
	}
	return address.String(), nil
}

func parseRuntimeNativeRef(nativeRef string) (*url.URL, error) {
	if nativeRef == "" || strings.TrimSpace(nativeRef) != nativeRef ||
		strings.IndexFunc(nativeRef, unicode.IsControl) >= 0 {
		return nil, errors.New("native reference is empty or contains whitespace or control characters")
	}
	parsed, err := url.Parse(nativeRef)
	if err != nil {
		return nil, fmt.Errorf("parse native reference: %w", err)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, errors.New("userinfo, query, and fragment are not accepted")
	}
	return parsed, nil
}

func projectProviderRuntimeTargetTx(
	ctx context.Context,
	tx *sql.Tx,
	target providerRuntimeTargetProjection,
) error {
	result, err := tx.ExecContext(ctx, `
UPDATE techstack_vm_leases
SET engine_vm_id = $6,
    lease_json = jsonb_set(
      jsonb_set(
        jsonb_set(
          lease_json,
          '{resource,engine_vm_id}', to_jsonb($6::text), true
        ),
        '{resource,vm_id}', to_jsonb($6::text), true
      ),
      '{metadata}',
      COALESCE(lease_json->'metadata', '{}'::jsonb) ||
      jsonb_build_object(
        'runtime_public_ip', $7::text,
        'runtime_ssh_host', $7::text,
        'runtime_ssh_user', 'kombify',
        'runtime_ssh_port', '22'
      ),
      true
    ),
    updated_at = clock_timestamp()
WHERE tenant_id = $1
  AND id = $2
  AND server_id = $3
  AND resource_generation_id = $4::uuid
  AND provider_id = $5
  AND cancelled_at IS NULL`,
		target.TenantID, target.LeaseID, target.RuntimeServerID,
		target.ResourceGenerationID, target.ProviderID, target.EngineVMID, target.PublicIP,
	)
	if err != nil {
		return fmt.Errorf("providercontrol: project provider runtime target: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		return fmt.Errorf("%w: provider runtime target projection lost lease custody", ErrLeaseFence)
	}
	return nil
}

func receiptProjectsRuntimeLifecycle(
	command providerexecutor.Command,
	next providerexecutor.Receipt,
) bool {
	if command.Operation == providerexecutor.OperationProvision {
		return (next.Status == providerexecutor.StatusSucceeded && next.Phase == providerexecutor.PhasePresent) ||
			(next.Status == providerexecutor.StatusFailed && next.Phase == providerexecutor.PhaseFailed)
	}
	return command.Operation == providerexecutor.OperationDecommission &&
		next.Status == providerexecutor.StatusSucceeded &&
		next.Phase == providerexecutor.PhaseAbsent
}
