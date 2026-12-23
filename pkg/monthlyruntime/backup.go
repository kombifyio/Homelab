package monthlyruntime

// Entitlements of the off-site backup copy. The backup on the server itself and
// on a connected drive depends on no plan (D-2026-12-21-17).
// Feature keys ride the same Stripe/FGA/Flagship entitlement chain as the
// managed-runtime keys and resolve at the edge as signed flags. Both default
// to off in pkg/features, so the gate is fail-closed by construction. Enforcement
// happens BEFORE any job enqueue, provider call, or storage provisioning
// (ENTITLEMENTS-ARCHITECTURE.md §13).

import (
	"context"
	"strings"
)

const (
	// FeatureBackupConfig gates the off-site copy of configuration (starter+).
	FeatureBackupConfig = "homelab.backup.config"
	// FeatureBackupContent gates the off-site copy of content (pro+).
	FeatureBackupContent = "homelab.backup.content"

	// BackupCapability names the capability in denial envelopes.
	BackupCapability = "homelab.backup"

	// BackupEntitlementErrorCode marks an off-site copy denied by the
	// entitlement gate.
	BackupEntitlementErrorCode = "backup_entitlement_denied"
)

// BackupFeatureChecker matches the feature service surface the route layer
// already injects for managed-runtime gates.
type BackupFeatureChecker interface {
	IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error)
}

// BackupEntitlementDecision reports the gate outcome. Deny reasons reuse the
// managed-runtime entitlement reason codes so the frontend parses one shape.
type BackupEntitlementDecision struct {
	Denied           bool
	ReasonCode       string
	RequiredFeatures []string
	MissingFeatures  []string
}

// RequiredFeatureKeysForBackup lists the keys a backup request must hold.
// Content-class backups require the content feature on top of config.
func RequiredFeatureKeysForBackup(includeContent bool) []string {
	keys := []string{FeatureBackupConfig}
	if includeContent {
		keys = append(keys, FeatureBackupContent)
	}
	return keys
}

// EvaluateBackupEntitlement is the fail-closed gate: a missing checker, a
// check error, or a disabled feature all deny. There is no storage budget:
// backups are retention-limited, not gigabyte-limited.
func EvaluateBackupEntitlement(ctx context.Context, checker BackupFeatureChecker, userID string, includeContent bool) BackupEntitlementDecision {
	required := RequiredFeatureKeysForBackup(includeContent)
	if checker == nil {
		return BackupEntitlementDecision{
			Denied:           true,
			ReasonCode:       EntitlementReasonCheckerUnavailable,
			RequiredFeatures: required,
		}
	}
	for _, featureKey := range required {
		enabled, err := checker.IsEnabled(ctx, featureKey, userID)
		if err != nil {
			return BackupEntitlementDecision{
				Denied:           true,
				ReasonCode:       EntitlementReasonFeatureCheckFailed,
				RequiredFeatures: required,
				MissingFeatures:  []string{featureKey},
			}
		}
		if !enabled {
			return BackupEntitlementDecision{
				Denied:           true,
				ReasonCode:       EntitlementReasonFeatureDisabled,
				RequiredFeatures: required,
				MissingFeatures:  []string{featureKey},
			}
		}
	}
	return BackupEntitlementDecision{RequiredFeatures: required}
}

// BackupEntitlementDenialDetails builds the structured 403 envelope for the
// backup entitlement gate, mirroring ManagedRuntimeEntitlementDenialDetails.
func (d BackupEntitlementDecision) BackupEntitlementDenialDetails() map[string]any {
	reasonCode := d.ReasonCode
	if strings.TrimSpace(reasonCode) == "" {
		reasonCode = EntitlementReasonFeatureDisabled
	}
	missing := compactStringSlice(d.MissingFeatures)
	required := compactStringSlice(d.RequiredFeatures)
	if len(missing) == 0 && reasonCode != EntitlementReasonCheckerUnavailable {
		missing = required
	}
	return structuredFailureDetails(failureEnvelope{
		phase: "backup_entitlement", phaseLabel: "Copy in another location",
		errorCode: BackupEntitlementErrorCode, reasonCode: reasonCode,
		capability: BackupCapability, requiredFeatures: required, missingFeatures: missing,
		guidance: map[string]any{
			"title": "The extra copy in another location is not part of this plan",
			"body":  "The backup on the server itself and on a connected drive goes on as before; it needs no plan. A further copy in another location needs Starter or higher for settings and Pro or higher for app data.",
			"next_steps": []string{
				"Upgrade your plan to add the copy in another location.",
				"Connect a drive to the server for a second copy without a plan.",
			},
		},
	}, map[string]any{
		"remediation": "Choose a plan that includes the copy in another location, or copy only the settings there.",
	})
}
