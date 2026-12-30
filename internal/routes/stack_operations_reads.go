//nolint:goconst
package routes

import (
	"context"
	"sync"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// stackOperationReads memoizes identical read-only store queries within one
// request computation (strictly scoped to one tenant and owner) so server
// enrichment, service projection, and job/readiness views share a single
// consistent snapshot instead of repeating tenant RLS transactions.
type stackOperationReads struct {
	mu       sync.Mutex
	tenantID string
	ownerID  string

	stacks           map[string]*controlplane.Stack
	serverRuntimes   map[string]cachedServerRuntimes
	serviceRuntimes  map[string]cachedServiceRuntimes
	registryServices map[string]cachedRegistryServices
	jobsByStack      map[string]cachedStackJobs

	workersLoaded bool
	workers       []controlplane.Worker
	workersErr    error

	leasesLoaded bool
	leases       []vmleases.LeaseInventoryRecord
	leasesErr    error
}

type cachedServerRuntimes struct {
	rows []controlplane.ServerRuntime
	err  error
}

type cachedServiceRuntimes struct {
	rows []controlplane.ServiceRuntime
	err  error
}

type cachedRegistryServices struct {
	rows []controlplane.Service
	err  error
}

type cachedStackJobs struct {
	rows []controlplane.Job
}

func newStackOperationReads(tenantID, ownerID string, stacks ...controlplane.Stack) *stackOperationReads {
	r := &stackOperationReads{
		tenantID:         tenantID,
		ownerID:          ownerID,
		stacks:           make(map[string]*controlplane.Stack, len(stacks)),
		serverRuntimes:   make(map[string]cachedServerRuntimes, len(stacks)),
		serviceRuntimes:  make(map[string]cachedServiceRuntimes, len(stacks)),
		registryServices: make(map[string]cachedRegistryServices, len(stacks)),
		jobsByStack:      make(map[string]cachedStackJobs, len(stacks)),
	}
	for i := range stacks {
		copied := stacks[i]
		r.stacks[copied.ID] = &copied
	}
	return r
}

func (r *stackOperationReads) stack(ctx context.Context, h stackOperationsRouteHandlers, stackID string) *controlplane.Stack {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if s, ok := r.stacks[stackID]; ok {
		r.mu.Unlock()
		return s
	}
	r.mu.Unlock()
	if h.stackStore == nil {
		return nil
	}
	s, err := h.stackStore.GetStack(ctx, r.tenantID, stackID)
	if err != nil {
		s = nil
	}
	r.mu.Lock()
	r.stacks[stackID] = s
	r.mu.Unlock()
	return s
}

func (r *stackOperationReads) managedLeases(ctx context.Context, h stackOperationsRouteHandlers) ([]vmleases.LeaseInventoryRecord, error) {
	if r == nil {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	r.mu.Lock()
	if r.leasesLoaded {
		rows, err := r.leases, r.leasesErr
		r.mu.Unlock()
		return rows, err
	}
	r.mu.Unlock()
	rows, err := listManagedRuntimeLeasesChecked(ctx, h.managedRuntimeLeases, r.tenantID, r.ownerID)
	r.mu.Lock()
	if !r.leasesLoaded {
		r.leases, r.leasesErr, r.leasesLoaded = rows, err, true
	} else {
		rows, err = r.leases, r.leasesErr
	}
	r.mu.Unlock()
	return rows, err
}

func (r *stackOperationReads) workersList(ctx context.Context, h stackOperationsRouteHandlers) ([]controlplane.Worker, error) {
	if r == nil || h.workerStore == nil {
		return nil, nil
	}
	r.mu.Lock()
	if r.workersLoaded {
		rows, err := r.workers, r.workersErr
		r.mu.Unlock()
		return rows, err
	}
	r.mu.Unlock()
	rows, err := h.workerStore.ListWorkersByTenant(ctx, r.tenantID)
	r.mu.Lock()
	if !r.workersLoaded {
		r.workers, r.workersErr, r.workersLoaded = rows, err, true
	} else {
		rows, err = r.workers, r.workersErr
	}
	r.mu.Unlock()
	return rows, err
}

func (r *stackOperationReads) listServerRuntimes(ctx context.Context, h stackOperationsRouteHandlers, tenantID, stackID string) ([]controlplane.ServerRuntime, error) {
	if h.serverStore == nil {
		return nil, nil
	}
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		if cached, ok := r.serverRuntimes[stackID]; ok {
			r.mu.Unlock()
			return cached.rows, cached.err
		}
		r.mu.Unlock()
	}
	rows, err := h.serverStore.ListServerRuntimesByTenant(ctx, tenantID, stackID)
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		r.serverRuntimes[stackID] = cachedServerRuntimes{rows: rows, err: err}
		r.mu.Unlock()
	}
	return rows, err
}

func (r *stackOperationReads) listServiceRuntimes(ctx context.Context, h stackOperationsRouteHandlers, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
	if h.serviceStore == nil {
		return nil, nil
	}
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		if cached, ok := r.serviceRuntimes[stackID]; ok {
			r.mu.Unlock()
			return cached.rows, cached.err
		}
		r.mu.Unlock()
	}
	rows, err := h.serviceStore.ListServiceRuntimes(ctx, tenantID, stackID, "")
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		r.serviceRuntimes[stackID] = cachedServiceRuntimes{rows: rows, err: err}
		r.mu.Unlock()
	}
	return rows, err
}

func (r *stackOperationReads) listRegistryServices(ctx context.Context, h stackOperationsRouteHandlers, tenantID, stackID string) ([]controlplane.Service, error) {
	if h.registryStore == nil {
		return nil, nil
	}
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		if cached, ok := r.registryServices[stackID]; ok {
			r.mu.Unlock()
			return cached.rows, cached.err
		}
		r.mu.Unlock()
	}
	rows, err := h.registryStore.ListServicesByStack(ctx, tenantID, stackID)
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		r.registryServices[stackID] = cachedRegistryServices{rows: rows, err: err}
		r.mu.Unlock()
	}
	return rows, err
}

func (r *stackOperationReads) jobs(ctx context.Context, h stackOperationsRouteHandlers, stackID string) []controlplane.Job {
	if r == nil || h.jobStore == nil {
		return nil
	}
	r.mu.Lock()
	if cached, ok := r.jobsByStack[stackID]; ok {
		r.mu.Unlock()
		return cached.rows
	}
	r.mu.Unlock()
	jobs, err := h.jobStore.ListJobsByStack(ctx, r.tenantID, stackID, 20)
	if err != nil {
		jobs = nil
	}
	r.mu.Lock()
	r.jobsByStack[stackID] = cachedStackJobs{rows: jobs}
	r.mu.Unlock()
	return jobs
}
