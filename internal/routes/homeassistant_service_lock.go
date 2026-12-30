package routes

import (
	"context"
	"database/sql"
	"net/http"
	"slices"

	"github.com/kombifyio/homelab/internal/homeassistant"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// homeAssistantLockReader reads the registry rows that carry the owner's lock,
// and the jobs and action cards that still change such a service.
type homeAssistantLockReader interface {
	ListServiceRuntimes(ctx context.Context, tenantID, stackID, serverID string) ([]controlplane.ServiceRuntime, error)
	ListServerRuntimesByTenant(ctx context.Context, tenantID, stackID string) ([]controlplane.ServerRuntime, error)
	FindUnresolvedServiceJob(ctx context.Context, tenantID, stackID, serviceID, excludeJobID string) (string, error)
	ServiceMutationConflict(ctx context.Context, tenantID, stackID, serverID, serviceKey, excludeCardID string) (actions.MutationConflict, error)
}

// NewHomeAssistantLockReader reads both from the registry database. Without one
// it answers nil, which refuses every change.
func NewHomeAssistantLockReader(db *sql.DB) homeAssistantLockReader {
	if db == nil {
		return nil
	}
	return struct {
		*controlplane.PostgresStore
		*actions.PostgresAuthority
	}{controlplane.NewPostgresStore(db), actions.NewPostgresAuthority(db)}
}

// homeAssistantLockScope is everything a caller knows about one installation.
// Bindings come from the operator's file, not from the registry: an owner
// binding names no service, and the source_service_id of a move is free text
// nobody checked. A name without a row therefore proves nothing, so the address,
// the container and the stack are compared as well.
type homeAssistantLockScope struct {
	TenantID string
	// StackID is the caller's own stack. A lock outside it still refuses, but
	// the answer names neither that service nor who locked it.
	StackID string
	// AnyInStack also covers every Home Assistant of StackID that is not shown to
	// be another container.
	AnyInStack   bool
	ServiceIDs   []string
	Endpoints    []string
	ContainerIDs []string
}

// refuseLockedHomeAssistant refuses a change while the owner's lock is set on
// any service row of this installation, while an earlier change to such a
// service still runs or has an unknown outcome, or while either cannot be read.
// It answers nil when nothing of this belongs to it. A backup changes nothing
// the lock protects and must not ask.
func refuseLockedHomeAssistant(ctx context.Context, store homeAssistantLockReader, scope homeAssistantLockScope) error {
	unreadable := httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read service lock state", nil)
	if store == nil || scope.TenantID == "" {
		return unreadable
	}
	rows, err := store.ListServiceRuntimes(ctx, scope.TenantID, "", "")
	if err != nil {
		return unreadable
	}
	servers, err := store.ListServerRuntimesByTenant(ctx, scope.TenantID, "")
	if err != nil {
		return unreadable
	}
	byID := map[string]*controlplane.ServerRuntime{}
	for i := range servers {
		byID[servers[i].ID] = &servers[i]
		if servers[i].NodeID != "" {
			byID[servers[i].NodeID] = &servers[i]
		}
	}
	refused := false
	var locked []string
	var covered []controlplane.ServiceRuntime
	var lock controlplane.ServiceMutationLock
	for _, row := range projectDeclaredServiceControls(rows, byID) {
		if !scope.covers(row) {
			continue
		}
		covered = append(covered, row)
		sources := serviceGroupLockSources(row)
		if !row.MutationLock.Locked() && len(sources) == 0 {
			continue
		}
		refused = true
		if row.StackID != scope.StackID {
			continue
		}
		if row.MutationLock.Locked() {
			lock = row.MutationLock
			locked = append(locked, row.ID)
		}
		locked = append(locked, sources...)
	}
	if !refused {
		return refuseUnresolvedHomeAssistant(ctx, store, scope, covered)
	}
	details := map[string]any{"reason": "service_locked", "unlock_required_action": serviceActionUnfreeze}
	if len(locked) != 0 {
		slices.Sort(locked)
		details["unlock_service_ids"] = slices.Compact(locked)
	}
	if lock.Locked() {
		details["mutation_lock"] = serviceMutationLockResponse(lock)
	}
	return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, "Service is locked", details)
}

// refuseUnresolvedHomeAssistant is the concurrency guard of the managed service
// actions for changes that reach the same installation outside of them.
func refuseUnresolvedHomeAssistant(ctx context.Context, store homeAssistantLockReader, scope homeAssistantLockScope, rows []controlplane.ServiceRuntime) error {
	for i := range rows {
		row := &rows[i]
		job, err := store.FindUnresolvedServiceJob(ctx, scope.TenantID, row.StackID, row.ID, "")
		var card actions.MutationConflict
		if err == nil && job == "" {
			card, err = store.ServiceMutationConflict(ctx, scope.TenantID, row.StackID, row.ServerID, serviceActionControlKey(row), "")
		}
		if err != nil {
			return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
		}
		if job == "" && card.CardID == "" {
			continue
		}
		details, message := map[string]any{"reason": serviceActionReasonActive}, "A service action is already active"
		if card.Unresolved {
			details["reason"], message = serviceActionReasonUnresolved, "This server has not reported yet whether an earlier change took effect"
		}
		if row.StackID == scope.StackID {
			if job != "" {
				details["job_id"] = job
			} else {
				details[actionCardIDField] = card.CardID
			}
		}
		return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, message, details)
	}
	return nil
}

func (s homeAssistantLockScope) covers(row controlplane.ServiceRuntime) bool {
	container := jobs.ApplicationContainerIdentity(&row)
	if slices.Contains(s.ServiceIDs, row.ID) || (container != "" && slices.Contains(s.ContainerIDs, container)) {
		return true
	}
	address := stringFromAnyMap(row.Access, "url")
	if slices.ContainsFunc(s.Endpoints, func(endpoint string) bool { return homeassistant.SameEndpoint(address, endpoint) }) {
		return true
	}
	if !s.AnyInStack || row.StackID != s.StackID || !isHomeAssistantRow(row) {
		return false
	}
	// Only two known containers are two installations. Another address is not:
	// the same Home Assistant can be reached under several.
	known := slices.ContainsFunc(s.ContainerIDs, func(id string) bool { return id != "" })
	return container == "" || !known
}

func isHomeAssistantRow(row controlplane.ServiceRuntime) bool {
	if row.Metadata[homeAssistantLinkKey] != nil {
		return true
	}
	var evidence stackkitcommand.ApplicationEvidence
	if decodeRetained(row.Metadata["application_adoption"], &evidence) == nil && evidence.ProfileRef == stackkitcommand.HomeAssistantAdoptionProfile {
		return true
	}
	entry := serviceCatalogEntry(row)
	return entry != nil && entry.ID == homeAssistantAppID
}

// refuseLocked asks for the selected instance and then for the target a restore
// would overwrite, named by its address or its container.
func (c HomeAssistantOperationRoutes) refuseLocked(ctx context.Context, tenant string, selected *homeassistant.OwnerBinding, targetEndpoint, targetContainer string) error {
	var store homeAssistantLockReader
	if c.Enrollments != nil {
		store = NewHomeAssistantLockReader(c.Enrollments.DB)
	}
	source := homeAssistantLockScope{TenantID: tenant, StackID: selected.StackID, AnyInStack: true}
	if core := selected.Instance.Core; core != nil {
		source.Endpoints = []string{core.Endpoint()}
	}
	if recovery := selected.Instance.Recovery; recovery != nil {
		source.ContainerIDs = []string{recovery.ContainerID}
	}
	if err := refuseLockedHomeAssistant(ctx, store, source); err != nil || (targetEndpoint == "" && targetContainer == "") {
		return err
	}
	return refuseLockedHomeAssistant(ctx, store, homeAssistantLockScope{
		TenantID: tenant, StackID: selected.StackID, Endpoints: []string{targetEndpoint}, ContainerIDs: []string{targetContainer},
	})
}
