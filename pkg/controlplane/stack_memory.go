package controlplane

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/backupstore"
)

func (s *MemoryStore) CreateStack(_ context.Context, req CreateStackRequest) (*Stack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.stacks[req.ID]; exists {
		return nil, ErrConflict
	}
	if existing := s.activeStackByNameLocked(req.TenantID, req.OwnerSubjectID, req.Name); existing != nil {
		return nil, ErrConflict
	}
	stackKitInstanceID := strings.TrimSpace(req.StackKitInstanceID)
	if stackKitInstanceID != "" && strings.TrimSpace(req.HomelabID) != "" {
		if existing := s.activeStackByStackKitInstanceLocked(req.TenantID, req.HomelabID, stackKitInstanceID, ""); existing != nil {
			return nil, ErrStackKitInstanceConflict
		}
	}

	config, err := retainCommittedStackSpecs(Stack{ID: req.ID, TenantID: req.TenantID, OwnerSubjectID: req.OwnerSubjectID}, req.Config, nil, nil, req.ManagedWikiCommit)
	if err != nil {
		return nil, err
	}
	now := s.now()
	stack := Stack{
		ID:                 req.ID,
		TenantID:           req.TenantID,
		InstanceID:         req.InstanceID,
		OwnerSubjectID:     req.OwnerSubjectID,
		HomelabID:          strings.TrimSpace(req.HomelabID),
		StackKitInstanceID: stackKitInstanceID,
		Name:               req.Name,
		Description:        req.Description,
		Mode:               firstNonEmpty(req.Mode, "easy"),
		Status:             firstNonEmpty(req.Status, "draft"),
		Config:             config,
		Services:           cloneSliceOfMaps(req.Services),
		RuntimeSummary:     map[string]any{},
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s.stacks[stack.ID] = stack
	return cloneStack(stack), nil
}

func (s *MemoryStore) GetStack(_ context.Context, tenantID, stackID string) (*Stack, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stack, ok := s.stacks[stackID]
	if !ok || stack.TenantID != tenantID || stack.DeletedAt != nil {
		return nil, ErrNotFound
	}
	return cloneStack(stack), nil
}

// GetStackIncludingDeleted returns one exact tenant-scoped stack for durable
// receipt authorization. Product inventory must continue to use GetStack so
// archived stacks remain invisible there.
func (s *MemoryStore) GetStackIncludingDeleted(_ context.Context, tenantID, stackID string) (*Stack, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stack, ok := s.stacks[stackID]
	if !ok || stack.TenantID != tenantID {
		return nil, ErrNotFound
	}
	return cloneStack(stack), nil
}

func (s *MemoryStore) GetActiveStackByName(_ context.Context, tenantID, ownerSubjectID, name string) (*Stack, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stack := s.activeStackByNameLocked(tenantID, ownerSubjectID, name)
	if stack == nil {
		return nil, ErrNotFound
	}
	return cloneStack(*stack), nil
}

func (s *MemoryStore) ListStacksByTenant(_ context.Context, tenantID string) ([]Stack, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]Stack, 0)
	for _, stack := range s.stacks {
		if stack.TenantID == tenantID && stack.DeletedAt == nil {
			out = append(out, *cloneStack(stack))
		}
	}
	return out, nil
}

func (s *MemoryStore) ListOwnerHomelabSpecs(_ context.Context, tenantID, ownerSubjectID, homelabID string) ([]OwnerStackSpec, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]OwnerStackSpec, 0)
	for _, stack := range s.stacks {
		if stack.TenantID == tenantID && stack.OwnerSubjectID == ownerSubjectID && stack.DeletedAt == nil && (stack.HomelabID == homelabID || stack.HomelabID == "") {
			out = append(out, OwnerStackSpec{HomelabID: stack.HomelabID, Spec: cloneMap(stack.Config)["stack_spec_v2"]})
		}
	}
	return out, nil
}

func (s *MemoryStore) OwnerHomelabRemoved(_ context.Context, tenantID, ownerSubjectID, homelabID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	removed := false
	for _, stack := range s.stacks {
		if stack.TenantID != tenantID || stack.OwnerSubjectID != ownerSubjectID || (stack.HomelabID != homelabID && stack.HomelabID != "") {
			continue
		}
		if stack.DeletedAt == nil {
			return false, nil
		}
		removed = removed || stack.HomelabID == homelabID
	}
	return removed, nil
}

func (s *MemoryStore) SoftDeleteStack(ctx context.Context, tenantID, stackID string) error {
	return s.archiveStack(ctx, tenantID, stackID, nil)
}

// ConfirmDestroyedStack is reserved for a completed teardown. A reset,
// orphan cleanup or other soft delete is never proof of a home end.
func (s *MemoryStore) ConfirmDestroyedStack(ctx context.Context, tenantID, stackID string, end backupstore.HomeEnd) error {
	if strings.TrimSpace(end.OwnerID) == "" || strings.TrimSpace(end.JobID) == "" {
		return ErrConflict
	}
	return s.archiveStack(ctx, tenantID, stackID, &end)
}

func (s *MemoryStore) archiveStack(_ context.Context, tenantID, stackID string, end *backupstore.HomeEnd) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	stack, ok := s.stacks[stackID]
	if !ok || stack.TenantID != tenantID || stack.DeletedAt != nil {
		return ErrNotFound
	}
	if end != nil && stack.OwnerSubjectID != end.OwnerID {
		return ErrConflict
	}
	now := s.now()
	stack.DeletedAt = &now
	stack.UpdatedAt = now
	stack.Status = "stopped"
	s.stacks[stackID] = stack
	s.purgeDeletedStackContentLocked(tenantID, stackID)
	s.releaseDeletedStackBindingsLocked(tenantID, stackID)
	return nil
}

func (s *MemoryStore) purgeDeletedStackContentLocked(tenantID, stackID string) {
	stack := s.stacks[stackID]
	stack.RuntimeSummary = map[string]any{}
	stack.Config = cloneMap(stack.Config)
	delete(stack.Config, "user_config")
	delete(stack.Config, "user_config_raw")
	delete(stack.Config, "stack_spec_v2")
	delete(stack.Config, "import_candidate_inventory")
	delete(stack.Config, "import_candidate_validation")
	delete(stack.Config, "import_candidate_successor_sha256")
	delete(stack.Config, pendingSettlementKey)
	delete(stack.Config, homeReachChangeKey)
	delete(stack.Config, rolledBackSetupKey)
	s.stacks[stackID] = stack
	for id, job := range s.jobs {
		if job.TenantID == tenantID && job.StackID == stackID {
			job.Payload = cloneMap(job.Payload)
			delete(job.Payload, "spec")
			delete(job.Payload, "stack_spec_v2")
			delete(job.Payload, "import_candidate_validation")
			s.jobs[id] = job
		}
	}
}

func (s *MemoryStore) releaseDeletedStackBindingsLocked(tenantID, stackID string) {
	for id, server := range s.servers {
		if server.TenantID == tenantID && server.StackID == stackID {
			server.StackID = ""
			server.Revision++
			server.UpdatedAt = s.now()
			server.Metadata = cloneMap(server.Metadata)
			delete(server.Metadata, "spec_node_id")
			s.servers[id] = server
		}
	}
	for id, worker := range s.worker {
		if worker.TenantID == tenantID && worker.StackID == stackID {
			worker.StackID = ""
			worker.UpdatedAt = s.now()
			s.worker[id] = worker
		}
	}
	for id, node := range s.nodes {
		if node.TenantID == tenantID && node.StackID == stackID {
			node.StackID = ""
			node.UpdatedAt = s.now()
			s.nodes[id] = node
		}
	}
}

func (s *MemoryStore) UpdateStackRuntime(_ context.Context, tenantID, stackID string, runtime RuntimeUpdate) (*Stack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stack, ok := s.stacks[stackID]
	if !ok || stack.TenantID != tenantID || stack.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if runtime.Status != "" {
		stack.Status = runtime.Status
	}
	stack.RuntimeSummary = cloneMap(runtimeSummaryForStorage(tenantID, stackID, runtime.RuntimeSummary))
	stack.DriftStatus = runtime.DriftStatus
	stack.DriftCheckedAt = cloneTime(runtime.DriftCheckedAt)
	stack.UpdatedAt = s.now()
	s.stacks[stackID] = stack
	return cloneStack(stack), nil
}

func (s *MemoryStore) CompareAndSwapStackConfig(_ context.Context, command StackConfigCAS) (*Stack, error) {
	prepared, err := normalizeStackConfigCAS(command)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.compareAndSwapStackConfigLocked(prepared)
}

func (s *MemoryStore) compareAndSwapStackConfigLocked(prepared StackConfigCAS) (*Stack, error) {
	stack, ok := s.stacks[prepared.StackID]
	if !ok || stack.TenantID != prepared.TenantID || stack.DeletedAt != nil {
		return nil, ErrConflict
	}
	if !stack.UpdatedAt.Equal(prepared.ExpectedUpdatedAt) {
		return nil, ErrConflict
	}
	if prepared.RequireNoJobs {
		for _, job := range s.jobs {
			if job.TenantID == prepared.TenantID && job.StackID == prepared.StackID {
				return nil, ErrConflict
			}
		}
	}
	config, err := settlePendingStackSpec(stack.Config, prepared)
	if err != nil {
		return nil, err
	}
	config, err = keepHomeReachChange(stack.Config, config, prepared.HomeReach)
	if err != nil {
		return nil, err
	}
	config, err = keepRolledBackSetup(stack.Config, config, prepared.RolledBackSetup)
	if err != nil {
		return nil, err
	}
	config, err = retainCommittedStackSpecs(stack, config, prepared.CommittedSpecTarget, prepared.CommittedSpecCanonical, prepared.ManagedWikiCommit)
	if err != nil {
		return nil, err
	}
	stack.Config = config
	stack.UpdatedAt = s.now()
	if !stack.UpdatedAt.After(prepared.ExpectedUpdatedAt) {
		stack.UpdatedAt = prepared.ExpectedUpdatedAt.Add(time.Nanosecond)
	}
	s.stacks[stack.ID] = stack
	return cloneStack(stack), nil
}

func (s *MemoryStore) SetStackHomelab(_ context.Context, tenantID, stackID, homelabID string) (*Stack, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, fmt.Errorf("controlplane: tenant id required")
	}
	homelabID = strings.TrimSpace(homelabID)
	if homelabID == "" {
		return nil, fmt.Errorf("controlplane: homelab id required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stack, ok := s.stacks[stackID]
	if !ok || stack.TenantID != tenantID || stack.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if stack.StackKitInstanceID != "" {
		if existing := s.activeStackByStackKitInstanceLocked(tenantID, homelabID, stack.StackKitInstanceID, stack.ID); existing != nil {
			return nil, ErrStackKitInstanceConflict
		}
	}
	stack.HomelabID = homelabID
	stack.UpdatedAt = s.now()
	s.stacks[stackID] = stack
	return cloneStack(stack), nil
}

func (s *MemoryStore) activeStackByNameLocked(tenantID, ownerSubjectID, name string) *Stack {
	needle := strings.ToLower(strings.TrimSpace(name))
	for _, stack := range s.stacks {
		if stack.DeletedAt == nil &&
			stack.TenantID == tenantID &&
			stack.OwnerSubjectID == ownerSubjectID &&
			strings.ToLower(strings.TrimSpace(stack.Name)) == needle {
			found := stack
			return &found
		}
	}
	return nil
}

func (s *MemoryStore) activeStackByStackKitInstanceLocked(tenantID, homelabID, stackKitInstanceID, excludingStackID string) *Stack {
	homelabID = strings.TrimSpace(homelabID)
	stackKitInstanceID = strings.TrimSpace(stackKitInstanceID)
	for _, stack := range s.stacks {
		if stack.DeletedAt == nil && stack.ID != excludingStackID && stack.TenantID == tenantID &&
			stack.HomelabID == homelabID && stack.StackKitInstanceID == stackKitInstanceID {
			found := stack
			return &found
		}
	}
	return nil
}

var _ StackStore = (*MemoryStore)(nil)
