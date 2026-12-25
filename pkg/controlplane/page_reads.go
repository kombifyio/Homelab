package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A page read collects what one page needs in a single tenant transaction. The
// separate list reads open one transaction each: begin, context token, its
// verification, tenant setting and commit around one query, so the registry
// page made 49 round trips for nine queries and held one of the six hosted
// connections for all of them (platform-yo9gvt).
//
// The boundary is unchanged: withTenant opens the transaction, every statement
// is the one the separate read runs, under the same row security, and nothing
// outlives the call. A page read answers completely or not at all; a caller
// falls back to the separate reads, which decide which part is optional.

// RegistryPage is what the registry read needs of one tenant.
type RegistryPage struct {
	Stacks  []Stack
	Workers []Worker
	Servers []ServerRuntime
	Nodes   []Node
	// Services holds only the rows Runtimes does not carry as measured rows;
	// every other row of the table is in Runtimes under the same id.
	Services []Service
	Runtimes []ServiceRuntime
	// StackJobs holds the latest jobs of the owner's stacks without any service.
	StackJobs map[string][]Job
	Moves     []WorkloadRelocationStatus
}

// RegistryPageJobLimit is how many of a stack's jobs the registry looks through
// for the outputs of its last rollout.
const RegistryPageJobLimit = 20

type RegistryPageReader interface {
	ReadRegistryPage(ctx context.Context, tenantID, ownerSubjectID string, now time.Time) (*RegistryPage, error)
}

// ServicePage is what the service and application lists need of one tenant,
// filtered to one stack when stackID is set. Stacks are never filtered.
type ServicePage struct {
	Stacks   []Stack
	Runtimes []ServiceRuntime
	Servers  []ServerRuntime
}

type ServicePageReader interface {
	ReadServicePage(ctx context.Context, tenantID, stackID string) (*ServicePage, error)
}

// unmeasuredServicesByTenantSQL is ListServicesByTenant without the rows the
// first query of listServiceRuntimesTx returns: exactly the rest, also for a
// row without a target_kind, which that query does not return either.
var unmeasuredServicesByTenantSQL = `
		SELECT ` + serviceReadColumns + `
		FROM services
		WHERE tenant_id = $1 AND server_id IS NULL AND target_kind IS DISTINCT FROM 'managed_workload'
		ORDER BY created_at ASC, id ASC
	`

func (s *PostgresStore) ReadRegistryPage(ctx context.Context, tenantID, ownerSubjectID string, now time.Time) (*RegistryPage, error) {
	ownerSubjectID = strings.TrimSpace(ownerSubjectID)
	if ownerSubjectID == "" {
		return nil, fmt.Errorf("controlplane: tenant and owner required")
	}
	page := &RegistryPage{StackJobs: map[string][]Job{}}
	err := s.readPage(ctx, tenantID, func(tx *sql.Tx, tenantID string) (err error) {
		if page.Stacks, err = queryTenantRowsTx(ctx, tx, tenantID, stacksByTenantSQL, scanStack); err != nil {
			return err
		}
		owned := page.stacksOf(ownerSubjectID)
		if len(owned) == 0 {
			return nil // nothing below belongs to this owner's answer
		}
		if page.Workers, err = queryTenantRowsTx(ctx, tx, tenantID, workersByTenantSQL, scanWorker); err != nil {
			return err
		}
		if page.Servers, err = queryTenantRowsTx(ctx, tx, tenantID, s.serversByTenantSQL(""), scanServerRuntime); err != nil {
			return err
		}
		if page.Nodes, err = queryTenantRowsTx(ctx, tx, tenantID, nodesByTenantSQL, scanNode); err != nil {
			return err
		}
		if page.Services, err = queryTenantRowsTx(ctx, tx, tenantID, unmeasuredServicesByTenantSQL, scanService); err != nil {
			return err
		}
		if page.Runtimes, err = listServiceRuntimesTx(ctx, tx, tenantID, "", ""); err != nil {
			return err
		}
		for _, stackID := range page.withoutServices(owned) {
			if page.StackJobs[stackID], err = queryTenantRowsTx(ctx, tx, tenantID, jobsByStackSQL, scanJobWithPayload, stackID, RegistryPageJobLimit); err != nil {
				return err
			}
		}
		page.Moves, err = listWorkloadRelocationStatusesTx(ctx, tx, tenantID, ownerSubjectID, now.UTC())
		return err
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (p *RegistryPage) stacksOf(ownerSubjectID string) []string {
	var owned []string
	for i := range p.Stacks {
		if p.Stacks[i].OwnerSubjectID == ownerSubjectID {
			owned = append(owned, p.Stacks[i].ID)
		}
	}
	return owned
}

func (p *RegistryPage) withoutServices(stackIDs []string) []string {
	served := map[string]bool{}
	for i := range p.Services {
		served[p.Services[i].StackID] = true
	}
	for i := range p.Runtimes {
		served[p.Runtimes[i].StackID] = true
	}
	return slices.DeleteFunc(stackIDs, func(stackID string) bool { return served[stackID] })
}

func (s *PostgresStore) ReadServicePage(ctx context.Context, tenantID, stackID string) (*ServicePage, error) {
	page := &ServicePage{}
	stackID = strings.TrimSpace(stackID)
	err := s.readPage(ctx, tenantID, func(tx *sql.Tx, tenantID string) (err error) {
		if page.Stacks, err = queryTenantRowsTx(ctx, tx, tenantID, stacksByTenantSQL, scanStack); err != nil {
			return err
		}
		if page.Runtimes, err = listServiceRuntimesTx(ctx, tx, tenantID, stackID, ""); err != nil {
			return err
		}
		args := []any{}
		if stackID != "" {
			args = append(args, stackID)
		}
		page.Servers, err = queryTenantRowsTx(ctx, tx, tenantID, s.serversByTenantSQL(stackID), scanServerRuntime, args...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (s *PostgresStore) readPage(ctx context.Context, tenantID string, read func(tx *sql.Tx, tenantID string) error) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return fmt.Errorf("controlplane: tenant id required")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error { return read(tx, tenantID) })
}
