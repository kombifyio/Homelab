package providercontrol

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

type credentialHandleRow struct {
	HandleID                string
	HandleVersion           int64
	ProviderID              string
	CredentialMode          CredentialMode
	SubjectKind             string
	SubjectID               string
	GrantID                 string
	Scope                   string
	CustodyRef              string
	ConnectionRef           string
	PersistedCustodyHash    string
	PersistedConnectionHash string
	ValidFrom               time.Time
	ValidUntil              time.Time
}

func loadCredentialHandle(
	ctx context.Context,
	tx *sql.Tx,
	tenantID string,
	selection leaseProfileSelection,
	credentialMode CredentialMode,
) (credentialHandleRow, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT
    handle_id,
    handle_version,
    provider_id,
    credential_mode,
    subject_kind,
    subject_id,
    grant_id,
    credential_scope,
    custody_ref,
    connection_ref,
    custody_hash,
    connection_hash,
    valid_from,
    valid_until
FROM provider_credential_handles
WHERE tenant_id = $1
  AND provider_id = $2
  AND credential_mode = $3
  AND subject_kind = $4
  AND subject_id = $5
  AND revoked_at IS NULL
  AND valid_from IS NOT NULL
  AND valid_until IS NOT NULL
  AND valid_from <= clock_timestamp()
  AND valid_until > clock_timestamp()
  AND custody_hash IS NOT NULL
  AND connection_hash IS NOT NULL
ORDER BY handle_version DESC, handle_id
LIMIT 2`, tenantID, selection.ProviderID, string(credentialMode), selection.SubjectKind, selection.SubjectID)
	if err != nil {
		return credentialHandleRow{}, unavailableProfile("credential handle lookup failed", err)
	}
	defer func() { _ = rows.Close() }()

	handles := make([]credentialHandleRow, 0, 2)
	for rows.Next() {
		var row credentialHandleRow
		var mode string
		if err := rows.Scan(
			&row.HandleID,
			&row.HandleVersion,
			&row.ProviderID,
			&mode,
			&row.SubjectKind,
			&row.SubjectID,
			&row.GrantID,
			&row.Scope,
			&row.CustodyRef,
			&row.ConnectionRef,
			&row.PersistedCustodyHash,
			&row.PersistedConnectionHash,
			&row.ValidFrom,
			&row.ValidUntil,
		); err != nil {
			return credentialHandleRow{}, unavailableProfile("credential handle scan failed", err)
		}
		row.CredentialMode = CredentialMode(strings.TrimSpace(mode))
		handles = append(handles, row)
	}
	if err := rows.Err(); err != nil {
		return credentialHandleRow{}, unavailableProfile("credential handle read failed", err)
	}
	// A renewed platform credential leaves the handle of the previous one valid
	// until that one expires. The version is the expiry, so the newest counts.
	if len(handles) == 2 && credentialMode == CredentialModeManaged && handles[0].HandleVersion > handles[1].HandleVersion {
		handles = handles[:1]
	}
	if len(handles) != 1 {
		return credentialHandleRow{}, unavailableProfile("exactly one unrevoked credential handle is required", nil)
	}
	row := handles[0]
	row.HandleID = strings.TrimSpace(row.HandleID)
	row.ProviderID = strings.TrimSpace(row.ProviderID)
	row.SubjectKind = strings.TrimSpace(row.SubjectKind)
	row.SubjectID = strings.TrimSpace(row.SubjectID)
	row.GrantID = strings.TrimSpace(row.GrantID)
	row.Scope = strings.TrimSpace(row.Scope)
	row.CustodyRef = strings.TrimSpace(row.CustodyRef)
	row.ConnectionRef = strings.TrimSpace(row.ConnectionRef)
	row.PersistedCustodyHash = strings.ToLower(strings.TrimSpace(row.PersistedCustodyHash))
	row.PersistedConnectionHash = strings.ToLower(strings.TrimSpace(row.PersistedConnectionHash))
	if !validCredentialHandleRow(row, selection, credentialMode) {
		return credentialHandleRow{}, unavailableProfile("credential handle is invalid", nil)
	}
	return row, nil
}

func validCredentialHandleRow(
	row credentialHandleRow,
	selection leaseProfileSelection,
	credentialMode CredentialMode,
) bool {
	if !validCredentialHandleIdentity(row) {
		return false
	}
	if row.ProviderID != selection.ProviderID || row.CredentialMode != credentialMode {
		return false
	}
	if row.SubjectKind != selection.SubjectKind || row.SubjectID != selection.SubjectID {
		return false
	}
	return executionProfileDigestPattern.MatchString(row.PersistedCustodyHash) &&
		executionProfileDigestPattern.MatchString(row.PersistedConnectionHash) &&
		!row.ValidFrom.IsZero() && row.ValidUntil.After(row.ValidFrom)
}

func validCredentialHandleIdentity(row credentialHandleRow) bool {
	if row.HandleID == "" || len(row.HandleID) > 256 || row.HandleVersion <= 0 {
		return false
	}
	if !validCredentialText(row.GrantID) || !validCredentialText(row.Scope) {
		return false
	}
	return validCredentialReferences(row)
}

func validCredentialText(value string) bool {
	return value != "" && len(value) <= 512
}

func validCredentialReferences(row credentialHandleRow) bool {
	if len(row.CustodyRef) > 512 || !custodyRefPattern.MatchString(row.CustodyRef) {
		return false
	}
	return len(row.ConnectionRef) <= 512 && connectionRefPattern.MatchString(row.ConnectionRef)
}
