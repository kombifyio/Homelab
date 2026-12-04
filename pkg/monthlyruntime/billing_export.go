package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
)

// Terms 17.2 export downloads (D-2026-12-03-04, section 6.5).
//
// Inside an open export window the owner's export request returns one bounded
// page of direct, short-lived object-storage GET links for the stack's managed
// backup store. The links are minted with the stack's own per-stack custody
// credentials and point straight at object storage: no backup byte ever passes
// through this control plane (Render download prohibition,
// CI-CD-PLATFORM-STANDARD.md). The links are bearer capabilities, so they are
// returned to the owner once and never logged or journaled; the journal keeps
// only the link count, the store status and the truncation flag.

const (
	// Backup store states of an export request.
	BackupStoreStatusReady         = "ready"
	BackupStoreStatusNotConfigured = "not_configured"
	BackupStoreStatusNoBackupStore = "no_backup_store"
	BackupStoreStatusBucketMissing = "bucket_missing"
	BackupStoreStatusUnavailable   = "unavailable"

	// OperationStatusExportLinksIssued journals that download links were
	// handed to the owner (metadata only, never the links).
	OperationStatusExportLinksIssued = "export_links_issued"

	// DefaultExportPageKeys and MaxExportPageKeys bound one page of links.
	DefaultExportPageKeys = 100
	MaxExportPageKeys     = 500
	// MaxExportContinuationTokenBytes bounds the opaque page cursor.
	MaxExportContinuationTokenBytes = 2048
)

var (
	// ErrExportPageInvalid rejects a malformed page request (400).
	ErrExportPageInvalid = errors.New("monthlyruntime: export page request is invalid")
	// ErrBackupExportNoStore: the stack never had a managed backup store, or
	// it was wiped.
	ErrBackupExportNoStore = errors.New("monthlyruntime: no managed backup store exists for this stack")
	// ErrBackupExportBucketMissing: the store is recorded but its bucket is
	// gone at the provider.
	ErrBackupExportBucketMissing = errors.New("monthlyruntime: managed backup bucket is missing")
	// ErrBackupExportUnavailable: the store exists but no link could be minted
	// now (custody unreadable, token revoked, provider error).
	ErrBackupExportUnavailable = errors.New("monthlyruntime: managed backup store is unavailable")
)

// ExportPageRequest selects one page of backup download links.
type ExportPageRequest struct {
	// ContinuationToken is the opaque cursor of the previous page.
	ContinuationToken string
	// MaxKeys bounds the page; zero means DefaultExportPageKeys.
	MaxKeys int32
}

// Normalize validates the request and applies the default page size.
func (r ExportPageRequest) Normalize() (ExportPageRequest, error) {
	if r.MaxKeys < 0 || r.MaxKeys > MaxExportPageKeys {
		return ExportPageRequest{}, ErrExportPageInvalid
	}
	if r.MaxKeys == 0 {
		r.MaxKeys = DefaultExportPageKeys
	}
	if len(r.ContinuationToken) > MaxExportContinuationTokenBytes {
		return ExportPageRequest{}, ErrExportPageInvalid
	}
	for i := 0; i < len(r.ContinuationToken); i++ {
		// Provider cursors are printable ASCII; anything else is not ours.
		if c := r.ContinuationToken[i]; c < 0x21 || c > 0x7e {
			return ExportPageRequest{}, ErrExportPageInvalid
		}
	}
	return r, nil
}

// BackupDownload is one direct, presigned object-storage GET link. URL is a
// bearer capability valid until ExpiresAt; it carries no account credential
// and no repository password.
type BackupDownload struct {
	Key          string `json:"key"`
	Method       string `json:"method"`
	URL          string `json:"url"`
	ExpiresAt    string `json:"expires_at"`
	SizeBytes    int64  `json:"size_bytes"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
}

// BackupExportPage is one page of download links.
type BackupExportPage struct {
	Downloads             []BackupDownload
	NextContinuationToken string
	Truncated             bool
}

// BackupExportProvider mints download links for one stack's managed backup
// store. The tenant and stack always come from the owner's lease, never from
// the caller. It returns ErrBackupExportNoStore, ErrBackupExportBucketMissing
// or another error for a store that exists but cannot be read now.
type BackupExportProvider interface {
	PresignBackupExportPage(ctx context.Context, tenantID, stackID string, page ExportPageRequest) (BackupExportPage, error)
}

// ExportRequestStatus is the response of an export request: the window and
// its bundle manifest plus one page of backup download links.
type ExportRequestStatus struct {
	ExportWindowStatus
	BackupStoreStatus           string           `json:"backup_store_status"`
	BackupDownloads             []BackupDownload `json:"backup_downloads"`
	BackupNextContinuationToken string           `json:"backup_next_continuation_token,omitempty"`
	BackupTruncated             bool             `json:"backup_truncated"`
}

// backupExportPage mints one page of links for the lease's own stack. It never
// fails the export request: a store that cannot be read is reported honestly
// through the status.
func (s *Service) backupExportPage(ctx context.Context, tenantID string, lease vmlease.Lease, page ExportPageRequest) (string, BackupExportPage) {
	empty := BackupExportPage{Downloads: []BackupDownload{}}
	stackID := strings.TrimSpace(lease.Metadata["stack_id"])
	if stackID == "" {
		return BackupStoreStatusNoBackupStore, empty
	}
	if s.BackupExports == nil {
		return BackupStoreStatusNotConfigured, empty
	}
	result, err := s.BackupExports.PresignBackupExportPage(ctx, tenantID, stackID, page)
	switch {
	case errors.Is(err, ErrBackupExportNoStore):
		return BackupStoreStatusNoBackupStore, empty
	case errors.Is(err, ErrBackupExportBucketMissing):
		return BackupStoreStatusBucketMissing, empty
	case err != nil:
		return BackupStoreStatusUnavailable, empty
	}
	downloads := make([]BackupDownload, 0, len(result.Downloads))
	for _, link := range result.Downloads {
		if !directDownloadLink(link) {
			// A link that is not a direct HTTPS GET is never handed out.
			return BackupStoreStatusUnavailable, empty
		}
		downloads = append(downloads, link)
	}
	result.Downloads = downloads
	if !result.Truncated {
		result.NextContinuationToken = ""
	}
	return BackupStoreStatusReady, result
}

func directDownloadLink(link BackupDownload) bool {
	if link.Method != "GET" || strings.TrimSpace(link.Key) == "" {
		return false
	}
	parsed, err := url.Parse(link.URL)
	return err == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil
}

// issueBackupDownloads journals the issuance strictly (metadata only) before
// the links leave the service, then attaches them to the response.
func (s *Service) issueBackupDownloads(ctx context.Context, tenantID, userID string, lease vmlease.Lease, page ExportPageRequest, out *ExportRequestStatus) error {
	status, links := s.backupExportPage(ctx, tenantID, lease, page)
	detail := fmt.Sprintf("backup_store_status=%s link_count=%d truncated=%t", status, len(links.Downloads), links.Truncated)
	if err := s.billingJournal(ctx, tenantID, lease.ID, userID)(OperationStatusExportLinksIssued, detail); err != nil {
		return ErrBillingAuditUnavailable
	}
	out.BackupStoreStatus = status
	out.BackupDownloads = links.Downloads
	out.BackupNextContinuationToken = links.NextContinuationToken
	out.BackupTruncated = links.Truncated
	slog.Info("managed_export_links_issued", "tenant_id", tenantID, "lease_id", lease.ID,
		"backup_store_status", status, "link_count", len(links.Downloads), "truncated", links.Truncated)
	return nil
}

// exportLinkExpiry formats a link expiry for the response.
func exportLinkExpiry(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// NewBackupDownload builds a response link from the signer's values.
func NewBackupDownload(key, method, signedURL string, expiresAt time.Time, sizeBytes int64, etag string, lastModified time.Time) BackupDownload {
	return BackupDownload{
		Key: key, Method: method, URL: signedURL, ExpiresAt: exportLinkExpiry(expiresAt),
		SizeBytes: sizeBytes, ETag: etag, LastModified: exportLinkExpiry(lastModified),
	}
}
