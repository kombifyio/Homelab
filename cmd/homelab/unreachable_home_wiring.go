package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// postgresHomeAccess reads, inside the lease's own tenant scope, whether the
// homelab of a managed server exists and its owner can open the tenant.
type postgresHomeAccess struct {
	db            *sql.DB
	defaultTenant string
}

// ReadHomeAccess follows the hosted sign-in: a person opens their own tenant
// usr:<subject>, the demo identity opens the demo tenant, and everybody else
// needs an active membership, which never opens a shared fallback tenant. An
// organization's server is open as long as the organization has an active member.
func (r postgresHomeAccess) ReadHomeAccess(ctx context.Context, tenantID, stackID string, owner vmlease.Subject) (monthlyruntime.HomeAccess, error) {
	var access monthlyruntime.HomeAccess
	if r.db == nil {
		return access, errors.New("home access: database not configured")
	}
	tx, err := tenantcontext.Begin(ctx, r.db, &sql.TxOptions{ReadOnly: true}, tenantID)
	if err != nil {
		return access, fmt.Errorf("home access: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM stacks WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL),
		       EXISTS (SELECT 1 FROM techstack_memberships
		               WHERE tenant_id = $1 AND status = 'active' AND ($4 OR user_id = $3 OR subject_id = $3))
	`, tenantID, stackID, owner.ID, owner.Kind == vmlease.SubjectOrg).Scan(&access.HomeExists, &access.OwnerAdmitted); err != nil {
		return access, fmt.Errorf("home access: %w", err)
	}
	switch {
	case isOwnerTenantID(tenantID, owner.ID), demoguard.IsDemoUser(owner.ID) && demoguard.IsDemoTenant(tenantID):
		access.OwnerAdmitted = true
	case hostedSharedTenantRefused(true, owner.ID, tenantID, r.defaultTenant):
		access.OwnerAdmitted = false
	}
	return access, nil
}

// reportUnreachableHomes logs every managed server whose homelab nobody can
// open and sends it to error reporting, so the company notices a server it
// pays for that no owner can see or end.
func reportUnreachableHomes(log *logger.Logger, homes []monthlyruntime.UnreachableHome) {
	for _, home := range homes {
		if log != nil {
			log.Error("managed_home_unreachable", "tenant_id", home.TenantID, "lease_id", home.LeaseID,
				"provider_id", home.ProviderID, "reason", home.Reason)
		}
		captureManagedHomeUnreachable(home.LeaseID, home.ProviderID, home.Reason)
	}
}
