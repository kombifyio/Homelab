package main

import (
	"context"
	"errors"
	"strings"
	"time"

	storageauth "github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Terms 17.2 export downloads and the day-30 backup retirement
// (D-2026-12-03-04, section 6.5) over the stack's encrypted backup custody.
//
// Download links are minted only with the stack's own per-stack R2 token
// (backupstore.NewExportSignerForCustody), never with the platform's
// account-wide credentials: a customer request that finds the per-stack token
// revoked reports the store as unavailable instead of falling back to admin
// credentials. Links point straight at R2; no byte passes through Homelab.
//
// The day-30 sweep (monthlyruntime.SweepExpiredBillingHolds) gets the
// retirement adapter below; billing_hold_sweep_wiring.go gives it its tenant
// directory and schedules it.

// backupExportCustody is the part of the encrypted backup custody the export
// links read (backupstore.PostgresCustodyStore).
type backupExportCustody interface {
	Get(ctx context.Context, tenantID, stackID string) (backupstore.Credentials, error)
	BackupStoreAbsent(ctx context.Context, tenantID, stackID string) (bool, error)
}

// custodyBackupExports mints export links from the stack's custody.
type custodyBackupExports struct {
	custody backupExportCustody
	// newSigner builds the per-stack signer; nil means
	// backupstore.NewExportSignerForCustody.
	newSigner func(context.Context, backupstore.Credentials) (*backupstore.ExportSigner, error)
}

func (c custodyBackupExports) PresignBackupExportPage(ctx context.Context, tenantID, stackID string, page monthlyruntime.ExportPageRequest) (monthlyruntime.BackupExportPage, error) {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	credentials, err := c.activeCustody(ctx, tenantID, stackID)
	if err != nil {
		return monthlyruntime.BackupExportPage{}, err
	}
	newSigner := c.newSigner
	if newSigner == nil {
		newSigner = backupstore.NewExportSignerForCustody
	}
	signer, err := newSigner(ctx, credentials)
	if err != nil || signer == nil {
		return monthlyruntime.BackupExportPage{}, monthlyruntime.ErrBackupExportUnavailable
	}
	signed, err := signer.PresignExportPage(ctx, stackID, backupstore.ExportListOptions{
		ContinuationToken: page.ContinuationToken,
		MaxKeys:           page.MaxKeys,
	}, backupstore.DefaultExportLinkTTL)
	if errors.Is(err, backupstore.ErrBucketMissing) {
		return monthlyruntime.BackupExportPage{}, monthlyruntime.ErrBackupExportBucketMissing
	}
	if err != nil {
		return monthlyruntime.BackupExportPage{}, monthlyruntime.ErrBackupExportUnavailable
	}
	out := monthlyruntime.BackupExportPage{
		Downloads:             make([]monthlyruntime.BackupDownload, 0, len(signed.Links)),
		NextContinuationToken: signed.NextContinuationToken,
		Truncated:             signed.Truncated,
	}
	for _, link := range signed.Links {
		out.Downloads = append(out.Downloads, monthlyruntime.NewBackupDownload(
			link.Key, link.Method, link.URL, link.ExpiresAt, link.SizeBytes, link.ETag, link.LastModified))
	}
	return out, nil
}

// activeCustody returns the stack's active per-stack credentials, or the
// export error that names why there are none.
func (c custodyBackupExports) activeCustody(ctx context.Context, tenantID, stackID string) (backupstore.Credentials, error) {
	if c.custody == nil || tenantID == "" || stackID == "" {
		return backupstore.Credentials{}, monthlyruntime.ErrBackupExportUnavailable
	}
	credentials, err := c.custody.Get(ctx, tenantID, stackID)
	if errors.Is(err, backupstore.ErrCustodyNotFound) {
		// No active custody: either no store exists (or it was wiped), or the
		// per-stack token was revoked while the bucket is still retained.
		absent, absentErr := c.custody.BackupStoreAbsent(ctx, tenantID, stackID)
		if absentErr == nil && absent {
			return backupstore.Credentials{}, monthlyruntime.ErrBackupExportNoStore
		}
		return backupstore.Credentials{}, monthlyruntime.ErrBackupExportUnavailable
	}
	if err != nil || credentials.TenantID != tenantID || credentials.StackID != stackID {
		return backupstore.Credentials{}, monthlyruntime.ErrBackupExportUnavailable
	}
	return credentials, nil
}

// custodyBackupRetirer records the retention deadline at the window end; the
// backup wipe sweeper (backup_retention_wiring.go) purges the bucket and
// deletes its token once the deadline has passed.
type custodyBackupRetirer struct {
	custody backupstore.RetentionRepository
}

func (r custodyBackupRetirer) RetireBackupStore(ctx context.Context, tenantID, stackID string, wipeAfter time.Time) (bool, error) {
	if r.custody == nil {
		return false, errors.New("managed backup custody is not configured")
	}
	_, err := r.custody.Retire(ctx, tenantID, stackID, wipeAfter)
	if errors.Is(err, backupstore.ErrCustodyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// bindBillingExport composes the export links and the backup retirement onto
// the monthly-runtime service. Without encrypted custody neither is composed:
// export requests then report not_configured and the sweep never retires.
func bindBillingExport(svc *monthlyruntime.Service, deps routeDeps) {
	if svc == nil || deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		return
	}
	custody, err := backupstore.NewPostgresCustodyStore(deps.v2.db.DB, storageauth.GetEncryptor())
	if err != nil {
		return
	}
	svc.BackupExports = custodyBackupExports{custody: custody}
	svc.BackupRetirer = custodyBackupRetirer{custody: custody}
}
