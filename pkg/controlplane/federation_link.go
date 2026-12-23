package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The state of a Modern Homelab's link row (migration 246; brief
// docs/plans/modern-homelab-brief-s7-link-renewal.md).
const (
	FederationLinkActive  = "active"
	FederationLinkRemoved = "removed"

	FederationLinkRenewed     = "renewed"
	FederationLinkWaiting     = "waiting"
	FederationLinkFailed      = "failed"
	FederationLinkNeedsPerson = "needs_person"
)

// FederationLink is the public record of one Modern Homelab's inter-site link:
// its binding, the newest lease both servers installed, the member
// certificate's and identity bundle's expiry, the last live observation of
// the link and the last renewal decision. It holds no key material.
type FederationLink struct {
	TenantID              string
	StackID               string
	FabricRef             string
	BindingHash           string
	SpecStackID           string
	HomeNodeRef           string
	CloudNodeRef          string
	PlanHash              string
	HomeSpecPath          string
	HomeServerID          string
	CloudServerID         string
	HomeAgentID           string
	CloudAgentID          string
	CloudAddress          string
	LeaseIssuedAt         time.Time
	LeaseNotAfter         time.Time
	HomeKernel            string
	CloudKernel           string
	CertificateValidUntil *time.Time
	BundleExpiresAt       *time.Time
	MemberIdentity        string
	LinkUp                bool
	LinkCode              string
	ObservedAt            time.Time
	State                 string
	Outcome               string
	ReasonCode            string
	ReasonServerID        string
	Attempts              int
	NextAttemptAt         time.Time
	ClaimedUntil          *time.Time
	SourceJobID           string
	SourceAt              time.Time
	UpdatedAt             time.Time
}

// FederationLinkStore keeps the link rows. UpdateFederationLink reads the
// stack's row under a row lock (nil when there is none) and writes what
// update returns in the same transaction: a nil result leaves the row as it
// is, so every write rule lives with the caller and two writers never
// interleave.
type FederationLinkStore interface {
	GetFederationLink(ctx context.Context, tenantID, stackID string) (*FederationLink, error)
	ListFederationLinks(ctx context.Context, tenantID string) ([]FederationLink, error)
	UpdateFederationLink(ctx context.Context, tenantID, stackID string, update func(current *FederationLink) (*FederationLink, error)) error
	DeleteFederationLink(ctx context.Context, tenantID, stackID string) error
	// EndPendingLinkRenewal cancels one modern_link_renew job only while it
	// is still pending (compare and set): a job any instance already started
	// is never hit. It reports whether the job was ended.
	EndPendingLinkRenewal(ctx context.Context, tenantID, stackID, jobID, reason string, at time.Time) (bool, error)
}

const federationLinkColumns = `tenant_id, stack_id, fabric_ref, binding_hash, spec_stack_id, home_node_ref,
	cloud_node_ref, plan_hash, home_spec_path, home_server_id, cloud_server_id, home_agent_id, cloud_agent_id,
	cloud_address, lease_issued_at, lease_not_after, home_kernel, cloud_kernel, certificate_valid_until,
	bundle_expires_at, member_identity, link_up, link_code, observed_at, state, outcome, reason_code, reason_server_id,
	attempts, next_attempt_at, claimed_until, source_job_id, source_at, updated_at`

type federationLinkScanner interface{ Scan(...any) error }

func scanFederationLink(row federationLinkScanner) (*FederationLink, error) {
	var link FederationLink
	var certificate, bundle, claimed sql.NullTime
	if err := row.Scan(&link.TenantID, &link.StackID, &link.FabricRef, &link.BindingHash, &link.SpecStackID,
		&link.HomeNodeRef, &link.CloudNodeRef, &link.PlanHash, &link.HomeSpecPath, &link.HomeServerID,
		&link.CloudServerID, &link.HomeAgentID, &link.CloudAgentID, &link.CloudAddress, &link.LeaseIssuedAt,
		&link.LeaseNotAfter, &link.HomeKernel, &link.CloudKernel, &certificate, &bundle, &link.MemberIdentity, &link.LinkUp,
		&link.LinkCode, &link.ObservedAt, &link.State, &link.Outcome, &link.ReasonCode, &link.ReasonServerID,
		&link.Attempts, &link.NextAttemptAt, &claimed, &link.SourceJobID, &link.SourceAt, &link.UpdatedAt); err != nil {
		return nil, err
	}
	link.CertificateValidUntil = nullTimePointer(certificate)
	link.BundleExpiresAt = nullTimePointer(bundle)
	link.ClaimedUntil = nullTimePointer(claimed)
	for _, value := range []*time.Time{&link.LeaseIssuedAt, &link.LeaseNotAfter, &link.ObservedAt, &link.NextAttemptAt, &link.SourceAt, &link.UpdatedAt} {
		*value = value.UTC()
	}
	return &link, nil
}

func (s *PostgresStore) GetFederationLink(ctx context.Context, tenantID, stackID string) (*FederationLink, error) {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return nil, fmt.Errorf("controlplane: tenant and stack are required")
	}
	var link *FederationLink
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var scanErr error
		link, scanErr = scanFederationLink(tx.QueryRowContext(ctx, `SELECT `+federationLinkColumns+`
			FROM stack_federation_links WHERE tenant_id = $1 AND stack_id = $2`, tenantID, stackID))
		return scanErr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return link, err
}

// ListFederationLinks returns the tenant's link rows, active ones first. A
// tenant holds one row per Modern Homelab, so the list is small; it is still
// bounded.
func (s *PostgresStore) ListFederationLinks(ctx context.Context, tenantID string) ([]FederationLink, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant is required")
	}
	links := []FederationLink{}
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+federationLinkColumns+`
			FROM stack_federation_links WHERE tenant_id = $1
			ORDER BY state, next_attempt_at, stack_id LIMIT 500`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			link, scanErr := scanFederationLink(rows)
			if scanErr != nil {
				return scanErr
			}
			links = append(links, *link)
		}
		return rows.Err()
	})
	return links, err
}

func (s *PostgresStore) UpdateFederationLink(ctx context.Context, tenantID, stackID string, update func(current *FederationLink) (*FederationLink, error)) error {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" || update == nil {
		return fmt.Errorf("controlplane: tenant, stack and update are required")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		current, err := scanFederationLink(tx.QueryRowContext(ctx, `SELECT `+federationLinkColumns+`
			FROM stack_federation_links WHERE tenant_id = $1 AND stack_id = $2 FOR UPDATE`, tenantID, stackID))
		if errors.Is(err, sql.ErrNoRows) {
			current, err = nil, nil
		}
		if err != nil {
			return err
		}
		next, err := update(current)
		if err != nil || next == nil {
			return err
		}
		next.TenantID, next.StackID = tenantID, stackID
		args := []any{tenantID, stackID, next.FabricRef, next.BindingHash, next.SpecStackID, next.HomeNodeRef,
			next.CloudNodeRef, next.PlanHash, next.HomeSpecPath, next.HomeServerID, next.CloudServerID, next.HomeAgentID,
			next.CloudAgentID, next.CloudAddress, next.LeaseIssuedAt.UTC(), next.LeaseNotAfter.UTC(),
			firstNonEmpty(next.HomeKernel, "installed"), firstNonEmpty(next.CloudKernel, "installed"),
			nullableTime(next.CertificateValidUntil), nullableTime(next.BundleExpiresAt), next.MemberIdentity, next.LinkUp, next.LinkCode,
			next.ObservedAt.UTC(), firstNonEmpty(next.State, FederationLinkActive), firstNonEmpty(next.Outcome, FederationLinkRenewed),
			next.ReasonCode, next.ReasonServerID, next.Attempts, next.NextAttemptAt.UTC(), nullableTime(next.ClaimedUntil),
			next.SourceJobID, next.SourceAt.UTC()}
		if current == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO stack_federation_links (tenant_id, stack_id, fabric_ref,
				binding_hash, spec_stack_id, home_node_ref, cloud_node_ref, plan_hash, home_spec_path, home_server_id,
				cloud_server_id, home_agent_id, cloud_agent_id, cloud_address, lease_issued_at, lease_not_after,
				home_kernel, cloud_kernel, certificate_valid_until, bundle_expires_at, member_identity, link_up, link_code,
				observed_at, state, outcome, reason_code, reason_server_id, attempts, next_attempt_at, claimed_until,
				source_job_id, source_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,
				$27,$28,$29,$30,$31,$32,$33)`, args...)
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE stack_federation_links SET fabric_ref = $3, binding_hash = $4,
			spec_stack_id = $5, home_node_ref = $6, cloud_node_ref = $7, plan_hash = $8, home_spec_path = $9,
			home_server_id = $10, cloud_server_id = $11, home_agent_id = $12, cloud_agent_id = $13,
			cloud_address = $14, lease_issued_at = $15, lease_not_after = $16, home_kernel = $17, cloud_kernel = $18,
			certificate_valid_until = $19, bundle_expires_at = $20, member_identity = $21, link_up = $22,
			link_code = $23, observed_at = $24, state = $25, outcome = $26, reason_code = $27,
			reason_server_id = $28, attempts = $29, next_attempt_at = $30, claimed_until = $31,
			source_job_id = $32, source_at = $33,
			updated_at = now()
			WHERE tenant_id = $1 AND stack_id = $2`, args...)
		return err
	})
}

func (s *PostgresStore) DeleteFederationLink(ctx context.Context, tenantID, stackID string) error {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return fmt.Errorf("controlplane: tenant and stack are required")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM stack_federation_links WHERE tenant_id = $1 AND stack_id = $2`, tenantID, stackID)
		return err
	})
}

// EndPendingLinkRenewal implements FederationLinkStore: a stranded or
// unenqueued renewal is cancelled by compare and set on state = 'pending'.
func (s *PostgresStore) EndPendingLinkRenewal(ctx context.Context, tenantID, stackID, jobID, reason string, at time.Time) (bool, error) {
	tenantID, stackID, jobID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(jobID)
	if tenantID == "" || stackID == "" || jobID == "" {
		return false, fmt.Errorf("controlplane: tenant, stack and job are required")
	}
	at = at.UTC()
	ended := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET state = 'cancelled', message = 'Link renewal ended', error = $4, error_details = NULL,
				completed_at = $5, updated_at = $5,
				execution_owner_id = NULL, execution_lease_expires_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND id = $3
				AND type = 'modern_link_renew' AND state = 'pending'
		`, tenantID, stackID, jobID, reason, at)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		ended = err == nil && n == 1
		return err
	})
	return ended, err
}
