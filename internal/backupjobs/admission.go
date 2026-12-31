package backupjobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const (
	// DenialRemoteCopyCapExceeded reports that measured off-site backup storage
	// has reached or exceeded the plan's fixed remote-copy cap (D-2026-12-25-02).
	DenialRemoteCopyCapExceeded = "remote_copy_cap_exceeded"
	// DenialRemoteCopyUsageUnavailable reports that a plan carries a fixed
	// remote-copy cap but control-plane storage usage could not be measured
	// (fail-closed per CONSTITUTION.md rule 21).
	DenialRemoteCopyUsageUnavailable = "remote_copy_usage_unavailable"
	// DenialRemoteCopyCapUnavailable reports that the persisted remote-copy cap
	// could not be read before admission.
	DenialRemoteCopyCapUnavailable = "remote_copy_cap_unavailable"
)

// UsageReader reports the measured object-store total for one stack. It is the
// control-plane measurement, never the node-reported repository size: the node
// figure sums one generation's logical bytes and is neither kombify's cost nor
// the customer's protected total.
type UsageReader interface {
	Usage(ctx context.Context, tenantID, stackID, nodeRef string) (backupstore.StoredUsage, error)
}

// CapReader returns the optional fixed off-site storage cap in bytes for one
// stack (D-2026-12-25-02). 0 means uncapped (retention-limited).
type CapReader interface {
	MaxBytes(ctx context.Context, tenantID, stackID, nodeRef string) (int64, error)
}

// AdmissionConfig composes the entitlement gate and the usage meter into the
// single decision the scanner and the routes both resolve.
//
// Uncapped plans remain retention-limited (ENTITLEMENTS-ARCHITECTURE.md §12.2.4,
// owner decision 2026-09-28): the meter records what the store holds and never
// denies an uncapped backup. D-2026-12-25-02 amends that rule for Pro
// photo/video remote copy, which carries a fixed storage cap (200 GB at the
// Beta introductory price, 500 GB at the regular price): when MaxBytes > 0,
// admission checks control-plane measured StoredUsage and fails closed when
// usage reaches the cap or cannot be measured for an existing store.
type AdmissionConfig struct {
	Features monthlyruntime.BackupFeatureChecker
	Usage    UsageReader
	Caps     CapReader
}

// NewAdmission returns the fail-closed backup entitlement gate.
func NewAdmission(cfg AdmissionConfig) (jobs.BackupAdmission, error) {
	if cfg.Features == nil {
		return nil, fmt.Errorf("backupjobs: admission requires a feature checker")
	}
	if cfg.Usage == nil {
		return nil, fmt.Errorf("backupjobs: admission requires a usage reader")
	}
	return func(ctx context.Context, req jobs.BackupAdmissionRequest) (jobs.BackupAdmissionDecision, error) {
		entitlement := monthlyruntime.EvaluateBackupEntitlement(ctx, cfg.Features, req.UserID, req.IncludeContent)
		if entitlement.Denied {
			return jobs.BackupAdmissionDecision{
				Denied:  true,
				Details: entitlement.BackupEntitlementDenialDetails(),
			}, nil
		}
		var maxBytes int64
		if cfg.Caps != nil {
			var err error
			maxBytes, err = cfg.Caps.MaxBytes(ctx, req.TenantID, req.StackID, req.NodeRef)
			if err != nil {
				return remoteCopyCapUnavailableDecision(), err
			}
		}
		if decision, denied := enforceRemoteCopyCap(ctx, cfg.Usage, req.TenantID, req.StackID, req.NodeRef, maxBytes); denied {
			return decision, nil
		}
		return jobs.BackupAdmissionDecision{IncludeContent: req.IncludeContent}, nil
	}, nil
}

// enforceRemoteCopyCap checks control-plane measured usage against an optional
// fixed remote-copy byte cap (D-2026-12-25-02). When maxBytes <= 0 (uncapped
// plans), usage is recorded best-effort and never denies. When maxBytes > 0:
//   - ErrCustodyNotFound means no off-site store has been provisioned yet
//     (0 bytes stored), so the first remote copy is allowed.
//   - Any other measurement error or a nil UsageReader fails closed with
//     DenialRemoteCopyUsageUnavailable (CONSTITUTION.md rule 21).
//   - StoredBytes >= maxBytes denies with DenialRemoteCopyCapExceeded. Its
//     guidance never asks for originals to go or for another plan: the copies
//     that exist stay readable, local backups continue, and the person may add
//     a second local drive or wait until older retained versions expire.
func enforceRemoteCopyCap(ctx context.Context, usage UsageReader, tenantID, stackID, nodeRef string, maxBytes int64) (jobs.BackupAdmissionDecision, bool) {
	if maxBytes <= 0 {
		if usage != nil {
			_, _ = usage.Usage(ctx, tenantID, stackID, nodeRef)
		}
		return jobs.BackupAdmissionDecision{}, false
	}
	if usage == nil {
		return remoteCopyUsageUnavailableDecision(maxBytes), true
	}
	stored, err := usage.Usage(ctx, tenantID, stackID, nodeRef)
	if err != nil {
		if errors.Is(err, backupstore.ErrCustodyNotFound) {
			return jobs.BackupAdmissionDecision{}, false
		}
		return remoteCopyUsageUnavailableDecision(maxBytes), true
	}
	if stored.StoredBytes >= maxBytes {
		return remoteCopyCapExceededDecision(stored.StoredBytes, maxBytes), true
	}
	return jobs.BackupAdmissionDecision{}, false
}

func remoteCopyCapExceededDecision(storedBytes, maxBytes int64) jobs.BackupAdmissionDecision {
	limitGB := maxBytes / 1_000_000_000
	limitLabel := fmt.Sprintf("%d GB", limitGB)
	if limitGB == 0 {
		limitLabel = fmt.Sprintf("%d bytes", maxBytes)
	}
	return jobs.BackupAdmissionDecision{
		Denied: true,
		Details: map[string]any{
			"phase":        "backup_entitlement",
			"phase_label":  "Copy in another location",
			"error_code":   monthlyruntime.BackupEntitlementErrorCode,
			"reason_code":  DenialRemoteCopyCapExceeded,
			"capability":   monthlyruntime.BackupCapability,
			"stored_bytes": storedBytes,
			"max_bytes":    maxBytes,
			"guidance": map[string]any{
				"title": "Off-site backup storage limit reached",
				"body": fmt.Sprintf(
					"Your off-site backup copy has reached its included %s limit. Your original photos, videos and files stay untouched, the off-site copies that already exist stay intact and readable, and the backups on this server continue as usual. New off-site copies are paused until older retained versions expire and the measured size is below the limit again.",
					limitLabel,
				),
				"next_steps": []string{
					"Attach a second local USB or external drive to this server for another copy of everything. This needs no plan change.",
					"Or keep everything as it is: off-site copies resume by themselves once older retained versions expire and the next measurement is below the limit.",
				},
			},
			"remediation": "Off-site copies resume once the measured off-site size is below the included limit. A second local drive adds another copy meanwhile without a plan change.",
		},
	}
}

func remoteCopyUsageUnavailableDecision(maxBytes int64) jobs.BackupAdmissionDecision {
	return jobs.BackupAdmissionDecision{
		Denied: true,
		Details: map[string]any{
			"phase":       "backup_entitlement",
			"phase_label": "Copy in another location",
			"error_code":  monthlyruntime.BackupEntitlementErrorCode,
			"reason_code": DenialRemoteCopyUsageUnavailable,
			"capability":  monthlyruntime.BackupCapability,
			"max_bytes":   maxBytes,
			"guidance": map[string]any{
				"title": "Off-site backup storage usage could not be verified",
				"body":  "The current off-site backup size could not be measured against your plan limit. Existing backups remain safe and local backups continue; off-site copies will retry automatically once measurement succeeds.",
				"next_steps": []string{
					"Wait for the next automatic retry once storage metering recovers.",
				},
			},
			"remediation": "Retry off-site backup admission once control-plane storage usage measurement is available.",
		},
	}
}

func remoteCopyCapUnavailableDecision() jobs.BackupAdmissionDecision {
	return jobs.BackupAdmissionDecision{
		Denied: true,
		Details: map[string]any{
			"phase":       "backup_entitlement",
			"phase_label": "Copy in another location",
			"error_code":  monthlyruntime.BackupEntitlementErrorCode,
			"reason_code": DenialRemoteCopyCapUnavailable,
			"capability":  monthlyruntime.BackupCapability,
			"guidance": map[string]any{
				"title": "Off-site backup terms could not be verified",
				"body":  "Your plan's off-site backup limit could not be read. Existing backups remain safe and local backups continue; off-site copies will retry automatically.",
				"next_steps": []string{
					"Wait for the next automatic retry.",
				},
			},
			"remediation": "Retry off-site backup admission once the backup schedule policy can be read.",
		},
	}
}
