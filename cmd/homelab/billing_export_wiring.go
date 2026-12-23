package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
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
	Get(ctx context.Context, tenantID, stackID, nodeRef string) (backupstore.Credentials, error)
	UnwipedStoreNodes(ctx context.Context, tenantID, stackID string) ([]string, error)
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
	stores, err := c.activeCustodies(ctx, tenantID, stackID)
	if err != nil {
		return monthlyruntime.BackupExportPage{}, err
	}
	newSigner := c.newSigner
	if newSigner == nil {
		newSigner = backupstore.NewExportSignerForCustody
	}
	// One store (every home but a Modern one) keeps the plain provider
	// cursor. Several stores page one after another so a page never exceeds
	// MaxKeys; the cursor names the server whose store is read and that
	// store's own cursor, so a store that goes away between two pages ends
	// the export with an error instead of skipping the other one.
	stage, token := 0, page.ContinuationToken
	if strings.HasPrefix(token, multiStoreTokenPrefix) {
		var nodeRef string
		nodeRef, token, err = decodeMultiStoreToken(token)
		stage = slices.IndexFunc(stores, func(store backupstore.Credentials) bool { return store.NodeRef == nodeRef })
		if err != nil || stage < 0 {
			return monthlyruntime.BackupExportPage{}, monthlyruntime.ErrBackupExportUnavailable
		}
	}
	signer, err := newSigner(ctx, stores[stage])
	if err != nil || signer == nil {
		return monthlyruntime.BackupExportPage{}, monthlyruntime.ErrBackupExportUnavailable
	}
	signed, err := signer.PresignExportPage(ctx, stackID, backupstore.ExportListOptions{
		ContinuationToken: token,
		MaxKeys:           page.MaxKeys,
	}, backupstore.DefaultExportLinkTTL)
	if errors.Is(err, backupstore.ErrBucketMissing) {
		return monthlyruntime.BackupExportPage{}, monthlyruntime.ErrBackupExportBucketMissing
	}
	if err != nil {
		return monthlyruntime.BackupExportPage{}, monthlyruntime.ErrBackupExportUnavailable
	}
	out := monthlyruntime.BackupExportPage{
		Downloads: make([]monthlyruntime.BackupDownload, 0, len(signed.Links)),
	}
	switch {
	case len(stores) == 1 && page.ContinuationToken == token:
		out.NextContinuationToken, out.Truncated = signed.NextContinuationToken, signed.Truncated
	case signed.Truncated:
		out.NextContinuationToken, out.Truncated = encodeMultiStoreToken(stores[stage].NodeRef, signed.NextContinuationToken), true
	case stage+1 < len(stores):
		out.NextContinuationToken, out.Truncated = encodeMultiStoreToken(stores[stage+1].NodeRef, ""), true
	}
	for _, link := range signed.Links {
		out.Downloads = append(out.Downloads, monthlyruntime.NewBackupDownload(
			link.Key, link.Method, link.URL, link.ExpiresAt, link.SizeBytes, link.ETag, link.LastModified))
	}
	return out, nil
}

// multiStoreTokenPrefix marks a continuation cursor that walks several
// stores of one stack in turn (see PresignBackupExportPage).
const multiStoreTokenPrefix = "m1."

func encodeMultiStoreToken(nodeRef, token string) string {
	body, err := json.Marshal(struct {
		N string `json:"n"`
		T string `json:"t"`
	}{nodeRef, token})
	if err != nil {
		return ""
	}
	return multiStoreTokenPrefix + base64.RawURLEncoding.EncodeToString(body)
}

func decodeMultiStoreToken(token string) (nodeRef, inner string, err error) {
	body, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, multiStoreTokenPrefix))
	if err != nil {
		return "", "", err
	}
	var decoded struct {
		N string `json:"n"`
		T string `json:"t"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return "", "", errors.New("invalid multi-store continuation token")
	}
	return decoded.N, decoded.T, nil
}

// activeCustodies returns the credentials of every store of the stack that
// still holds copies (its one server, or a Modern Homelab's two), or the
// export error that names why they are not all there.
func (c custodyBackupExports) activeCustodies(ctx context.Context, tenantID, stackID string) ([]backupstore.Credentials, error) {
	if c.custody == nil || tenantID == "" || stackID == "" {
		return nil, monthlyruntime.ErrBackupExportUnavailable
	}
	nodes, err := c.custody.UnwipedStoreNodes(ctx, tenantID, stackID)
	if err != nil {
		return nil, monthlyruntime.ErrBackupExportUnavailable
	}
	if len(nodes) == 0 {
		return nil, monthlyruntime.ErrBackupExportNoStore
	}
	stores := make([]backupstore.Credentials, 0, len(nodes))
	for _, nodeRef := range nodes {
		// A store that cannot be read ends the export, also when only its
		// token is gone: the other store alone would look like a complete one.
		credentials, err := c.custody.Get(ctx, tenantID, stackID, nodeRef)
		if err != nil || credentials.TenantID != tenantID || credentials.StackID != stackID {
			return nil, monthlyruntime.ErrBackupExportUnavailable
		}
		stores = append(stores, credentials)
	}
	return stores, nil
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
	// Every server's store of the stack retires together: the billing hold
	// that ends here ends the account's stores as a whole.
	nodes, err := r.custody.StoreNodes(ctx, tenantID, stackID)
	if err != nil {
		return false, err
	}
	retired := false
	for _, node := range nodes {
		if _, err := r.custody.Retire(ctx, tenantID, stackID, node, wipeAfter); err != nil {
			// A store that is already gone has nothing left to retire; it
			// must not fail the retirement of the stack's other stores.
			if errors.Is(err, backupstore.ErrCustodyNotFound) {
				continue
			}
			return retired, err
		}
		retired = true
	}
	return retired, nil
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
