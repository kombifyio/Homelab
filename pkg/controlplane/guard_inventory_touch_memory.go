package controlplane

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (s *MemoryStore) TouchGuardInventoryFreshness(
	_ context.Context,
	command GuardInventoryFreshnessTouch,
) (*GuardInventoryFreshnessResult, error) {
	prepared, err := normalizeGuardInventoryFreshnessTouch(command)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	head, ok := s.servers[prepared.ServerID]
	if !ok || head.TenantID != prepared.TenantID {
		return nil, fmt.Errorf("%w: Guard inventory touch requires a canonical server", ErrConflict)
	}
	result, proceed, evalErr := s.evaluateGuardTouchHeadLocked(head, prepared)
	if evalErr != nil || !proceed {
		return result, evalErr
	}
	snapIdx := s.findServerInventorySnapshotLocked(head.ID, head.InventoryRevision)
	if snapIdx < 0 {
		return &GuardInventoryFreshnessResult{FullRefreshRequired: true}, nil
	}
	return s.applyGuardInventoryTouchLocked(head, prepared, snapIdx), nil
}

func (s *MemoryStore) evaluateGuardTouchHeadLocked(
	head ServerRuntime,
	prepared GuardInventoryFreshnessTouch,
) (*GuardInventoryFreshnessResult, bool, error) {
	if guardTouchLifecycleStopped(head.LifecycleState) {
		return &GuardInventoryFreshnessResult{}, false, nil
	}
	if head.SourceAuthority != ServerEventAuthorityGuard || strings.TrimSpace(head.SourceID) != prepared.SourceID {
		return &GuardInventoryFreshnessResult{FullRefreshRequired: true}, false, nil
	}
	if strings.TrimSpace(head.SourceEpoch) != prepared.SourceEpoch {
		epochKey := serverGuardEpochKey(ServerEvent{
			TenantID:    prepared.TenantID,
			ServerID:    prepared.ServerID,
			Generation:  head.Generation,
			Authority:   ServerEventAuthorityGuard,
			SourceID:    prepared.SourceID,
			SourceEpoch: prepared.SourceEpoch,
		})
		if _, seen := s.serverGuardEpochs[epochKey]; seen {
			return nil, false, fmt.Errorf("%w: Guard source epoch was already superseded", ErrConflict)
		}
		return &GuardInventoryFreshnessResult{FullRefreshRequired: true}, false, nil
	}
	if prepared.SourceSequence <= head.SourceSequence {
		return &GuardInventoryFreshnessResult{
			ServerGeneration:  head.Generation,
			InventoryRevision: head.InventoryRevision,
			ObservedAt:        prepared.ObservedAt,
		}, false, nil
	}
	storedDigest, _ := head.Metadata[guardInventoryMaterialDigestKey].(string)
	// Before a binding change cleared both fields, the old digest could
	// survive without any host facts. Only a full report can restore them.
	host, _ := head.Metadata[serverEventHostKey].(map[string]any)
	if len(host) == 0 || head.InventoryRevision <= 0 || strings.ToLower(strings.TrimSpace(storedDigest)) != prepared.MaterialDigest {
		return &GuardInventoryFreshnessResult{FullRefreshRequired: true}, false, nil
	}
	return nil, true, nil
}

func (s *MemoryStore) findServerInventorySnapshotLocked(serverID string, revision int64) int {
	snapshots := s.serverInventory[serverID]
	for i := len(snapshots) - 1; i >= 0; i-- {
		if snapshots[i].Revision == revision {
			return i
		}
	}
	return -1
}

func (s *MemoryStore) applyGuardInventoryTouchLocked(
	head ServerRuntime,
	prepared GuardInventoryFreshnessTouch,
	snapIdx int,
) *GuardInventoryFreshnessResult {
	now := s.now()
	snapshots := s.serverInventory[head.ID]
	snapshots[snapIdx].ObservedAt = prepared.ObservedAt
	s.serverInventory[head.ID] = snapshots

	head.SourceSequence = prepared.SourceSequence
	observed := prepared.ObservedAt
	head.SourceObservedAt = &observed
	if head.LastHeartbeatAt == nil || prepared.ReceiptAt.After(*head.LastHeartbeatAt) {
		receipt := prepared.ReceiptAt
		head.LastHeartbeatAt = &receipt
	}
	head.Metadata = cloneMap(head.Metadata)
	if head.Metadata == nil {
		head.Metadata = map[string]any{}
	}
	head.Metadata["inventory_observed_at"] = prepared.ObservedAt.Format(time.RFC3339Nano)
	head.UpdatedAt = now
	s.servers[head.ID] = head

	wKey := workerKey(prepared.TenantID, prepared.SourceID)
	if worker, exists := s.worker[wKey]; exists {
		if worker.LastSeenAt == nil || prepared.ObservedAt.After(*worker.LastSeenAt) {
			seen := prepared.ObservedAt
			worker.LastSeenAt = &seen
		}
		worker.UpdatedAt = now
		s.worker[wKey] = worker
	}
	if ril, exists := s.rilSrv[head.ID]; exists {
		if ril.LastSeenAt == nil || prepared.ObservedAt.After(*ril.LastSeenAt) {
			seen := prepared.ObservedAt
			ril.LastSeenAt = &seen
		}
		ril.UpdatedAt = now
		s.rilSrv[head.ID] = ril
	}

	return &GuardInventoryFreshnessResult{
		ServerGeneration:  head.Generation,
		InventoryRevision: head.InventoryRevision,
		ObservedAt:        prepared.ObservedAt,
		Applied:           true,
	}
}
