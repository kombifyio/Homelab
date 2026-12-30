package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func (o *Orchestrator) managedRuntimePayloadForStackWithRequirements(ctx context.Context, stack *orchestratorStack, opts ProvisionStackOptions) (map[string]interface{}, error) {
	requiredLeaseID := strings.TrimSpace(opts.RequiredLeaseID)
	requiredServerID := strings.TrimSpace(opts.RequiredServerID)
	if requiredLeaseID == "" && requiredServerID == "" {
		return o.managedRuntimePayloadForStack(ctx, stack)
	}
	if requiredLeaseID == "" || requiredServerID == "" {
		return nil, fmt.Errorf("%w: exact managed rollout requires both lease and server IDs", stackrouting.ErrInvalid)
	}
	lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, requiredLeaseID)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve exact routing lease: %v", stackrouting.ErrUnavailable, err)
	}
	if lease == nil {
		return nil, fmt.Errorf("%w: exact active foundation lease was not found", stackrouting.ErrInvalid)
	}
	if canonical := runtimeidentity.LeaseServerID(requiredLeaseID); canonical == "" || canonical != requiredServerID {
		return nil, fmt.Errorf("%w: canonical server does not match required routing lease", stackrouting.ErrInvalid)
	}
	payload := stackManagedRuntimePayload(stack)
	for key, value := range managedRuntimePayloadFromLease(*lease) {
		payload[key] = value
	}
	return payload, nil
}

func (o *Orchestrator) exactManagedRuntimeLeaseForStack(ctx context.Context, stack *orchestratorStack, leaseID string) (*vmlease.Lease, error) {
	if o == nil || o.leaseLister == nil || stack == nil || strings.TrimSpace(stack.tenantID) == "" || strings.TrimSpace(stack.ownerID) == "" || strings.TrimSpace(stack.id) == "" {
		return nil, fmt.Errorf("managed runtime lease authority is not configured")
	}
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return nil, nil
	}
	record, err := o.leaseLister.GetInventory(ctx, stack.tenantID, vmlease.LeaseID(leaseID))
	if errors.Is(err, vmleases.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if record == nil || strings.TrimSpace(string(record.Lease.ID)) != leaseID {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	lease := record.Lease
	if !record.NativeActive() ||
		(!monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) && !customerUbuntuLease(lease)) ||
		!managedRuntimeLeaseVisibleToStackOwner(lease, stack) ||
		strings.TrimSpace(lease.Metadata["stack_id"]) != strings.TrimSpace(stack.id) ||
		(!isFoundationRoleLease(lease) && !customerUbuntuLease(lease)) {
		return nil, fmt.Errorf("%w: requested lease is not a native-active foundation target for this stack", stackrouting.ErrInvalid)
	}
	return &lease, nil
}

func (o *Orchestrator) managedRuntimePayloadForStack(ctx context.Context, stack *orchestratorStack) (map[string]interface{}, error) {
	stackPayload := stackManagedRuntimePayload(stack)
	// Prefer an active foundation lease resolved from the lease store over the
	// stack record's lease_id. The stack record can carry a stale or cancelled
	// subscription lease — e.g. after a failed rollout followed by an add-server
	// that minted a fresh foundation lease — and the deploy must resolve the
	// StackKit-rollout SSH target from the active foundation lease, never the
	// cancelled primary. managedRuntimeLeasePayload already filters to active,
	// owner-visible, stack-scoped leases and prefers the foundation role, so its
	// result supersedes the (possibly stale) stack-record fields when present.
	// Native-only provider control deliberately has no stack-record fallback:
	// a historical lease_id or provider alias is inventory, not execution
	// authority. Managed stacks without a native-active lease therefore stop
	// before a deploy job can be enqueued.
	leasePayload, err := o.managedRuntimeLeasePayload(ctx, stack)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
	}
	if payloadHasManagedRuntimeLease(leasePayload) {
		return leasePayload, nil
	}
	if payloadHasManagedRuntimeLease(stackPayload) {
		return nil, ErrManagedRuntimeLeaseNotNativeActive
	}
	return stackPayload, nil
}

func payloadHasManagedRuntimeLease(payload map[string]interface{}) bool {
	leaseID := stringFromAny(payload[runtimeFieldLeaseID])
	if strings.TrimSpace(leaseID) == "" {
		return false
	}
	return strings.TrimSpace(stringFromAny(payload[runtimeFieldLane])) == runtimeLaneMonthly ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldConnectionMode])) == runtimeConnectionManaged ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldProvisionMode])) == runtimeProvisionKombify ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldLeaseProvider])) != "" ||
		strings.TrimSpace(stringFromAny(payload[runtimeFieldOfferingID])) != ""
}

func (o *Orchestrator) managedRuntimeLeasePayload(ctx context.Context, stack *orchestratorStack) (map[string]interface{}, error) {
	selected, err := o.managedRuntimeLeaseForStack(ctx, stack)
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return nil, nil
	}
	return managedRuntimePayloadFromLease(*selected), nil
}

func (o *Orchestrator) managedRuntimeLeaseForStack(ctx context.Context, stack *orchestratorStack) (*vmlease.Lease, error) {
	if !managedRuntimeLeaseLookupReady(o, stack) {
		return nil, fmt.Errorf("managed runtime lease authority is not configured")
	}
	records, err := o.leaseLister.ListInventoryByTenant(ctx, stack.tenantID)
	if err != nil {
		return nil, err
	}
	selected := selectManagedRuntimeLease(records, stack)
	if selected == nil {
		return nil, nil
	}
	copy := *selected
	return &copy, nil
}

func managedRuntimeLeaseLookupReady(o *Orchestrator, stack *orchestratorStack) bool {
	if o == nil || o.leaseLister == nil || stack == nil {
		return false
	}
	return strings.TrimSpace(stack.tenantID) != "" && strings.TrimSpace(stack.ownerID) != "" && strings.TrimSpace(stack.id) != ""
}

func selectManagedRuntimeLease(records []vmleases.LeaseInventoryRecord, stack *orchestratorStack) *vmlease.Lease {
	// Prefer the FOUNDATION lease. The deploy resolves the StackKit-rollout SSH
	// target from this lease, and that target must be the stack's control-plane
	// node — never a worker, and never a stale/cancelled subscription lease. A
	// stack with a foundation plus a worker exposes two active leases sharing the
	// same stack_id; without the role preference the most-recently-renewed one
	// wins, which can be the worker and sends the rollout to the wrong host.
	var selected, foundation *vmlease.Lease
	for i := range records {
		record := &records[i]
		if !record.NativeActive() {
			continue
		}
		lease := &record.Lease
		if !managedRuntimeLeaseMatchesStack(*lease, stack) {
			continue
		}
		if isFoundationRoleLease(*lease) {
			if foundation == nil || lease.RenewedAt.After(foundation.RenewedAt) {
				foundation = lease
			}
			continue
		}
		if selected == nil || lease.RenewedAt.After(selected.RenewedAt) {
			selected = lease
		}
	}
	if foundation != nil {
		return foundation
	}
	return selected
}

func managedRuntimeLeaseMatchesStack(lease vmlease.Lease, stack *orchestratorStack) bool {
	if !monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) || !managedRuntimeLeaseVisibleToStackOwner(lease, stack) {
		return false
	}
	return strings.TrimSpace(lease.Metadata["stack_id"]) == strings.TrimSpace(stack.id)
}

// isFoundationRoleLease reports whether a managed-runtime lease belongs to the
// stack's foundation / control-plane node (the valid StackKit-rollout SSH
// target) rather than a worker. An unset role is treated as foundation for
// backward compatibility with single-server stacks whose primary lease carries
// no explicit role.
func isFoundationRoleLease(lease vmlease.Lease) bool {
	switch strings.ToLower(strings.TrimSpace(lease.Metadata["role"])) {
	case "", runtimeRoleFoundation, "control-plane", "primary", runtimeRoleMain:
		return true
	default:
		return false
	}
}

func managedRuntimeLeaseVisibleToStackOwner(lease vmlease.Lease, stack *orchestratorStack) bool {
	if stack == nil {
		return false
	}
	if strings.TrimSpace(lease.Subject.OrgID) != strings.TrimSpace(stack.tenantID) {
		return false
	}
	if strings.TrimSpace(lease.Subject.ID) == strings.TrimSpace(stack.ownerID) {
		return true
	}
	return lease.Subject.Kind == vmlease.SubjectOrg
}

func managedRuntimePayloadFromLease(lease vmlease.Lease) map[string]interface{} {
	metadata := lease.Metadata
	payload := map[string]interface{}{
		runtimeFieldLeaseID: string(lease.ID),
	}
	put := func(key, value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			payload[key] = value
		}
	}
	put(runtimeFieldLane, firstNonEmptyString(metadata[runtimeFieldLane], runtimeLaneMonthly))
	put(runtimeFieldOfferingID, metadata[runtimeFieldOfferingID])
	put(runtimeFieldLeaseProvider, firstNonEmptyString(lease.Resource.ProviderID, metadata[runtimeFieldLeaseProvider], metadata[runtimeFieldSimProviderID]))
	put(runtimeFieldProviderRegion, firstNonEmptyString(lease.Resource.Region, metadata[runtimeFieldProviderRegion], metadata["region"]))
	put(runtimeFieldSimProviderID, firstNonEmptyString(metadata[runtimeFieldSimProviderID], lease.Resource.ProviderID))
	put(runtimeFieldConnectionMode, firstNonEmptyString(metadata[runtimeFieldConnectionMode], runtimeConnectionManaged))
	put(runtimeFieldProvisionMode, firstNonEmptyString(metadata[runtimeFieldProvisionMode], runtimeProvisionKombify))
	put(runtimeFieldStackKitRef, metadata[runtimeFieldStackKitRef])
	put(runtimeFieldNodeLifecycle, metadata[runtimeFieldNodeLifecycle])
	put("billing_mode", string(lease.BillingMode))
	put(runtimeFieldBillingCadence, metadata[runtimeFieldBillingCadence])
	put(runtimeFieldDesiredState, string(lease.DesiredState))
	put(runtimeFieldVerification, metadata[runtimeFieldVerification])
	put(stackKitRuntimePublicIP, firstNonEmptyString(metadata[stackKitRuntimePublicIP], metadata["node_public_ip"], metadata["public_ip"]))
	put(runtimeFieldPrivateIP, firstNonEmptyString(metadata[runtimeFieldPrivateIP], metadata["node_private_ip"], metadata["private_ip"]))
	put(runtimeFieldSSHHost, firstNonEmptyString(metadata[runtimeFieldSSHHost], metadata["runtime_host"]))
	put(runtimeFieldSSHUser, metadata[runtimeFieldSSHUser])
	put(runtimeFieldSSHPort, metadata[runtimeFieldSSHPort])
	return payload
}

func stackManagedRuntimePayload(stack *orchestratorStack) map[string]interface{} {
	payload := map[string]interface{}{}
	for _, key := range []string{
		runtimeFieldLeaseID,
		runtimeFieldLane,
		runtimeFieldOfferingID,
		runtimeFieldLeaseProvider,
		runtimeFieldProviderRegion,
		runtimeFieldIONOSDatacenter,
		runtimeFieldSimProviderID,
		runtimeFieldConnectionMode,
		runtimeFieldProvisionMode,
		runtimeFieldInstallCommand,
		runtimeFieldStackKitRef,
		runtimeFieldNodeLifecycle,
		"billing_mode",
		runtimeFieldBillingCadence,
		runtimeFieldDesiredState,
		runtimeFieldVerification,
		stackKitRuntimePublicIP,
		runtimeFieldPrivateIP,
		runtimeFieldSSHHost,
		runtimeFieldSSHUser,
		runtimeFieldSSHPort,
	} {
		value := strings.TrimSpace(stackStringValue(stack, key))
		if value != "" {
			payload[key] = value
		}
	}
	return payload
}

func stackStringValue(stack *orchestratorStack, key string) string {
	if stack == nil || strings.TrimSpace(key) == "" {
		return ""
	}
	return stringFromAny(stack.config[key])
}
