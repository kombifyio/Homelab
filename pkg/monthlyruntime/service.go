package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

const (
	enrollmentStatusEnrolled     = "enrolled"
	runtimeObservedStateNotFound = "not_found"
	runtimeActionTimeout         = 3 * time.Minute
)

var decommissionRuntimeActionTimeout = 45 * time.Second

var encryptRuntimeCredential = encryptRuntimeCredentialIfPossible

var decommissionRuntimeRetryDelays = []time.Duration{
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

const (
	ManagedRuntimeEntitlementDeniedMessage = "Managed monthly runtime is not enabled for this account"
	ManagedRuntimeEntitlementErrorCode     = "managed_runtime_feature_disabled"
	ManagedRuntimeCapability               = FeatureHomelabManagedRuntime
	FeatureHomelabManagedRuntime           = "homelab.managed.runtime"
	FeatureHomelabManagedRuntimeCloudKit   = "homelab.managed.runtime.cloudkit"
	EntitlementReasonCheckerUnavailable    = "feature_checker_unavailable"
	EntitlementReasonFeatureDisabled       = "required_feature_disabled"
	EntitlementReasonFeatureCheckFailed    = "feature_check_failed"
	EntitlementReasonProviderUnsupported   = "managed_provider_unsupported"
)

var (
	ErrForbidden                        = errors.New("monthlyruntime: lease is not visible to user")
	ErrFeatureDisabled                  = errors.New("monthlyruntime: monthly runtime feature disabled")
	ErrInvalidLease                     = errors.New("monthlyruntime: lease is not a monthly runtime lease")
	ErrEnrollmentPending                = errors.New("monthlyruntime: lease is not enrolled")
	ErrRuntimeClient                    = errors.New("monthlyruntime: managed runtime client not configured")
	ErrExecutionAuthorityInactive       = errors.New("monthlyruntime: lease is not active under Homelab Runtime provider control")
	ErrCustodyResolutionConfirmation    = errors.New("monthlyruntime: custody resolution requires explicit provider-cleanup confirmation")
	ErrCustodyResolutionProviderManaged = errors.New("monthlyruntime: provider-managed custody must be decommissioned through provider control")
	// ErrDecommissionJournalUnavailable prevents a confirmed provider teardown
	// from being hidden behind a canceled lease when its durable proof cannot be
	// recorded.
	ErrDecommissionJournalUnavailable = errors.New("monthlyruntime: decommission operation journal unavailable")
	// ErrDecommissionGenerationUnavailable prevents provider teardown unless
	// the exact current lease resource generation can be bound into its proof.
	ErrDecommissionGenerationUnavailable = errors.New("monthlyruntime: decommission resource generation unavailable")
	// ErrRuntimeVMGone is returned when the runtime reports that the managed VM
	// behind an ENROLLED lease no longer exists at the provider (reaped by the
	// orphan sweeper, decommissioned out of band, or lost provider-side). The
	// lease is a ghost: polling it can never succeed, so callers must treat this
	// as terminal and re-provision instead of waiting.
	ErrRuntimeVMGone = errors.New("monthlyruntime: managed VM no longer exists at the provider")
	// ErrDecommissionBlockedProtected is returned when a user-facing
	// decommission (including force) targets a protected demo anchor lease.
	// Internal control-plane calls (req.Internal) bypass the protection.
	ErrDecommissionBlockedProtected = errors.New("monthlyruntime: decommission blocked, lease is protected")
	// ErrDemoRestricted is returned when a runtime action is disabled for the
	// shared public demo account (e.g. SSH access).
	ErrDemoRestricted = errors.New("monthlyruntime: action disabled for the demo account")
)

type FeatureDisabledError struct {
	FeatureKey string
	// ProviderID is the provider of the lease whose feature is disabled.
	ProviderID string
}

func (e *FeatureDisabledError) Error() string {
	if strings.TrimSpace(e.FeatureKey) == "" {
		return ErrFeatureDisabled.Error()
	}
	return fmt.Sprintf("%s: %s", ErrFeatureDisabled, e.FeatureKey)
}

func (e *FeatureDisabledError) Unwrap() error {
	return ErrFeatureDisabled
}

type LeaseAuthority interface {
	Get(ctx context.Context, tenantID string, id vmlease.LeaseID) (*vmlease.Lease, error)
	Patch(ctx context.Context, tenantID string, id vmlease.LeaseID, req vmleases.PatchRequest) (*vmlease.Lease, error)
}

type LeaseInventoryReader interface {
	GetInventory(ctx context.Context, tenantID string, id vmlease.LeaseID) (*vmleases.LeaseInventoryRecord, error)
}

type RuntimeClient interface {
	RuntimeAction(ctx context.Context, req serverruntime.LeaseRuntimeActionRequest) (*serverruntime.LeaseRuntimeActionResponse, error)
}

type canonicalRuntimeActionAuthority interface {
	RuntimeClient
	validateRuntimeAction(serverruntime.RuntimeAction) error
	enrollmentAuthoritative() bool
}

type OperationRecorder interface {
	RecordOperation(ctx context.Context, event vmleases.OperationEvent) error
}

type StrictOperationRecorder interface {
	RecordOperationStrict(ctx context.Context, event vmleases.OperationEvent) error
}

type ConfirmedDecommissionReader interface {
	HasConfirmedDecommission(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, resourceGenerationDigest string) (bool, error)
}

type OperationReader interface {
	ListOperations(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, limit int) ([]vmleases.OperationEvent, error)
}

type FeatureChecker interface {
	IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error)
}

// SupportReplacementFenceChecker blocks decommission and writer-restart actions
// on either lease held by an active or fenced_conflict support replacement.
type SupportReplacementFenceChecker interface {
	CheckSupportReplacementLeaseFence(ctx context.Context, tenantID, leaseID string, action serverruntime.RuntimeAction) error
}

type ManagedRunCleanup struct {
	TenantID, OwnerID, LeaseID, AbsenceEvidenceRef string
}

type Service struct {
	ObserveRunCleanup func(context.Context, ManagedRunCleanup) error
	Leases            LeaseAuthority
	Runtime           RuntimeClient
	Features          FeatureChecker
	// CleanupReadback is the native provider-control read-only projection.
	// It is optional for legacy/self-host compatibility, but a missing source
	// never fabricates cleanup success.
	CleanupReadback CleanupReadbackSource
	// BackupStores reads the off-site backup cleanup fact. When nil the fact
	// stays false: absence is never assumed.
	BackupStores BackupStoreReadback
	// Reconcile schedules provider-resource teardown after a forced
	// decommission. When nil, force decommission is refused (see
	// ErrReconciliationUnavailable) so a canceled lease never leaks a VM.
	Reconcile ReconciliationEnqueuer
	// Power executes start/stop as a generation-bound provider-control
	// reconcile. When nil, start and stop fail closed before any mutation.
	Power PowerController
	// SSHAccess applies the generation-bound owner SSH grant over the
	// execution channel. When nil, SSH enable/disable fail closed.
	SSHAccess SSHAccessController
	// Reconnector restarts Guard over the execution channel when the
	// aggregate cannot prove a connection. When nil, reconnect only probes.
	Reconnector AgentReconnector
	// Quarantine applies the operator panic stop's outbound quarantine and
	// owns its durable hold (panic_stop.go). When nil, PanicStop and
	// ReleaseQuarantine fail closed before any change.
	Quarantine EgressQuarantineController
	// BillingHolds owns the durable billing hold and the terms 17.2 export
	// window (billing_suspension.go). When nil, billing suspension and export
	// requests fail closed and no hold can refuse a start.
	BillingHolds BillingHoldStore
	// BackupExports mints the short-lived direct object-storage download
	// links of an export request (billing_export.go). When nil the export
	// request reports backup_store_status not_configured and no links.
	BackupExports BackupExportProvider
	// BackupRetirer records the retention deadline of a stack's managed
	// backup store when the day-30 sweep ends its export window. When nil the
	// sweep never marks a server with a stack as cleaned up.
	BackupRetirer BackupStoreRetirer
	// BillingHoldTenants enumerates the tenants the day-30 sweep visits.
	// When nil SweepExpiredBillingHolds fails closed before any change.
	BillingHoldTenants BillingHoldTenantDirectory
	// HomeAccess lets the same sweep report managed servers whose homelab
	// nobody can open. When nil the sweep reports none.
	HomeAccess HomeAccessReader
	// Addresses removes the managed kombify.me addresses that route to a
	// runtime before its provider teardown is admitted. When nil (self-hosted
	// without the platform identity) no managed addresses exist to remove.
	Addresses AddressDeregistrar
	// SupportReplacementFence blocks deletion, decommission, and writer start
	// when a lease is fenced by an active or conflicted support replacement.
	SupportReplacementFence SupportReplacementFenceChecker
}

// RequiredFeatureKeys are the grants a managed server needs. They name no
// provider: a plan buys a server size, and every managed provider may carry it
// (D-2026-12-21-13).
func RequiredFeatureKeys() []string {
	return []string{
		FeatureHomelabManagedRuntime,
		FeatureHomelabManagedRuntimeCloudKit,
	}
}

func ManagedRuntimeEntitlementDenialDetails(providerID, reasonCode string, requiredFeatures, missingFeatures []string) map[string]any {
	if reasonCode == EntitlementReasonProviderUnsupported {
		providerID = strings.TrimSpace(providerID)
	} else {
		providerID = managedRuntimeProviderID(providerID)
	}
	requiredFeatures = compactStringSlice(requiredFeatures)
	missingFeatures = compactStringSlice(missingFeatures)
	if len(requiredFeatures) == 0 && reasonCode != EntitlementReasonProviderUnsupported {
		requiredFeatures = RequiredFeatureKeys()
	}
	if len(missingFeatures) == 0 && reasonCode != EntitlementReasonCheckerUnavailable && reasonCode != EntitlementReasonProviderUnsupported {
		missingFeatures = requiredFeatures
	}
	if strings.TrimSpace(reasonCode) == "" {
		reasonCode = EntitlementReasonFeatureDisabled
	}
	return structuredFailureDetails(failureEnvelope{
		phase: "managed_runtime_entitlement", phaseLabel: "Managed runtime availability",
		errorCode: ManagedRuntimeEntitlementErrorCode, reasonCode: reasonCode,
		capability: ManagedRuntimeCapability, providerID: providerID,
		requiredFeatures: requiredFeatures, missingFeatures: missingFeatures,
		guidance: map[string]any{
			"title": "Managed server is not active for this account",
			"body":  "This account is not currently entitled to provision kombify-managed monthly runtime servers.",
			"next_steps": []string{
				"Use a user-owned server connection instead.",
				"Ask a workspace admin or kombify support to enable the monthly runtime entitlement.",
			},
		},
	}, map[string]any{
		"remediation": "Use a user-owned server connection, or enable the required monthly runtime entitlement for this account.",
	})
}

func compactStringSlice(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
