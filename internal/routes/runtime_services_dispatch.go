package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// replayServiceAction answers a retry from the stored job receipt. The job id
// is derived from tenant, principal and Idempotency-Key, and the stored
// receipt must match the request fingerprint, so a replay never crosses scopes
// and a different body under the same key stays a conflict. Only a durable
// pending job that this process no longer queues falls through, so the
// validated enqueue path can rebuild a job lost to a restart.
func (h *serviceRuntimeHandlers) replayServiceAction(
	e *httpx.Event,
	tenantID string,
	service *controlplane.ServiceRuntime,
	action string,
	lifecycleRequest jobs.StackKitLifecycleRequest,
) (bool, error) {
	existing, err := h.replayedServiceJob(e, tenantID, lifecycleRequest)
	if err != nil || existing == nil {
		return err != nil, writtenRefusal(err)
	}
	return true, httpx.Success(e, http.StatusAccepted, serviceActionResponse{
		JobID: existing.ID, ServiceID: service.ID, Action: action, Status: serviceActionJobStatus(existing.State),
	})
}

// writtenRefusal ends a handler whose helper already answered the request.
func writtenRefusal(err error) error {
	if errors.Is(err, httpx.ErrResponseWritten) {
		return nil
	}
	return err
}

// replayedServiceJob is the stored job a retry is answered from, nil when the
// request goes on to be enqueued. An error is an already written refusal.
func (h *serviceRuntimeHandlers) replayedServiceJob(e *httpx.Event, tenantID string, lifecycleRequest jobs.StackKitLifecycleRequest) (*controlplane.Job, error) {
	existing, err := h.jobs.GetJob(e.Request.Context(), tenantID, lifecycleRequest.DurableJobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	if !jobs.MatchesStackKitServiceActionReceipt(existing.Result, lifecycleRequest) {
		return nil, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
	}
	if strings.EqualFold(existing.State, "pending") && !h.orch.StackKitLifecycleJobQueued(existing.ID) {
		return nil, nil
	}
	return existing, nil
}

type serviceActionTarget struct {
	server   *controlplane.ServerRuntime
	stackKit string
}

func (h *serviceRuntimeHandlers) validateServiceActionTarget(
	e *httpx.Event,
	tenantID string,
	service *controlplane.ServiceRuntime,
	stack *controlplane.Stack,
	request serviceActionRequest,
) (serviceActionTarget, error) {
	// An update to a named version runs as a job, not as a card.
	if serviceActionUsesCard(request.Action) && !(request.Action == serviceActionUpdate && request.Version != "") && h.channelUnsupported() {
		return serviceActionTarget{}, refuseCommandChannel(e)
	}
	if strings.TrimSpace(stack.StackKitInstanceID) == "" {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service StackKit instance identity is unavailable", nil)
	}
	placement := serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
	if placement.TargetKind != serviceregistry.TargetKindServer {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service runtime target is not server-bound", map[string]any{"target_kind": placement.TargetKind})
	}
	server, err := h.servers.GetServerRuntime(e.Request.Context(), tenantID, service.ServerID)
	if err != nil || server == nil {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service server is unavailable", map[string]any{inventoryReasonCodeField: serviceActionReasonServerOffline})
	}
	if request.ExpectedInventoryRevision <= 0 || request.ExpectedInventoryRevision != server.InventoryRevision || metadataInt64(service.Metadata, "inventory_revision") != server.InventoryRevision {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Inventory revision is stale", map[string]any{inventoryReasonCodeField: serviceActionReasonChanged, "current_inventory_revision": server.InventoryRevision})
	}
	if service.ObservedAt == nil || h.now().UTC().Sub(service.ObservedAt.UTC()) > runtimehealth.FreshHeartbeatWindow {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service observation is stale", map[string]any{inventoryReasonCodeField: serviceActionReasonServerOffline})
	}
	if server.ConnectionState != string(serverregistry.ConnectionConnected) && server.ConnectionState != string(serverregistry.ConnectionDegraded) {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service agent is not connected", map[string]any{inventoryReasonCodeField: serviceActionReasonServerOffline})
	}
	// Validated against the same projection the read model advertises, so the
	// advertised and the enforced capability set cannot drift apart.
	if request.Action == serviceActionUpdate && request.Version != "" {
		// An application update: its policy runs on a fresh fact in
		// applicationUpdate (admitApplicationUpdate).
	} else if applicationReleaseCloseStep(request.Action) != "" {
		// Closing an update's release operation admits itself
		// (applicationReleaseClose); the node binds it to the use case.
	} else if request.Action == serviceActionUpdate {
		if !updateAllowed(*service, h.serviceVersionFor(e.Request.Context(), *service, server, true), server) {
			return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action is not allowed", map[string]any{"reason_code": "service_update_unavailable"})
		}
	} else if request.Action == serviceActionBackup {
		if !backupAllowed(*service, server) {
			return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action is not allowed", map[string]any{"reason_code": "service_backup_unavailable"})
		}
	} else if request.Action == serviceActionOwnApplication {
		// An own-application step admits itself (ownApplicationTarget).
	} else if request.Action == serviceActionApplicationSetup {
		// A household setup admits itself (startApplicationSetup).
	} else if !containsString(serviceRuntimeAllowedActions(service.Capabilities, service.MutationLock.Locked()), request.Action) {
		return serviceActionTarget{}, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action is not allowed", nil)
	}
	stackKit := serviceActionKitName(service.StackKitVersion)
	if stackKit == "" {
		stackKit = firstNonEmptyString(stackString(stack, "stackkit_catalog_ref"), stackString(stack, "stackkit_foundation"), stringFromAnyMap(stack.Config, "stackkit"), stringFromAnyMap(stack.Config, "kit"))
	}
	return serviceActionTarget{server: server, stackKit: stackKit}, nil
}

func (h *serviceRuntimeHandlers) enqueueServiceAction(
	e *httpx.Event,
	tenantID, stackID string,
	service *controlplane.ServiceRuntime,
	action string,
	lifecycleRequest jobs.StackKitLifecycleRequest,
) error {
	key := serviceActionControlKey(service)
	if jobs.HomeAssistantComponent(service) && jobs.IsApplicationConnectorLifecycleOperation(lifecycleRequest.Operation) {
		key = lifecycleRequest.ServiceKey
	}
	jobID, status, err := h.reserveServiceJob(e, tenantID, stackID, serviceJobSubject{id: service.ID, serverID: service.ServerID, controlKey: key, cards: action != serviceActionLogs}, lifecycleRequest)
	if err != nil {
		return writtenRefusal(err)
	}
	return httpx.Success(e, http.StatusAccepted, serviceActionResponse{
		JobID: jobID, ServiceID: service.ID, Action: action, Status: status,
	})
}

// serviceJobSubject is what a service job holds while it runs: the service (or
// the subject of an own application that does not exist yet), its server and
// the key governed action cards know it by. cards reports whether a running
// card holds the job back.
type serviceJobSubject struct {
	id, serverID, controlKey string
	cards                    bool
}

// reserveServiceJob enqueues the job unless other work holds its subject, and
// returns its ID and status. An error is an already written refusal.
func (h *serviceRuntimeHandlers) reserveServiceJob(
	e *httpx.Event,
	tenantID, stackID string,
	subject serviceJobSubject,
	lifecycleRequest jobs.StackKitLifecycleRequest,
) (string, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, getErr := h.jobs.GetJob(e.Request.Context(), tenantID, lifecycleRequest.DurableJobID); getErr == nil {
		if !jobs.MatchesStackKitServiceActionReceipt(existing.Result, lifecycleRequest) {
			return "", "", httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
		}
		if !strings.EqualFold(existing.State, "pending") {
			return existing.ID, serviceActionJobStatus(existing.State), nil
		}
	} else if !errors.Is(getErr, controlplane.ErrNotFound) {
		return "", "", httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	if conflictID, conflictErr := h.activeServiceActionJob(e.Request.Context(), tenantID, stackID, subject.id, lifecycleRequest.DurableJobID); conflictErr != nil {
		return "", "", httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
	} else if conflictID != "" {
		if lifecycleRequest.Operation == jobs.StackKitLifecycleApplicationInspect {
			return h.joinApplicationInspection(e, lifecycleRequest, conflictID)
		}
		if lifecycleRequest.Operation == jobs.StackKitLifecycleApplicationRelease {
			return h.joinApplicationRelease(e, lifecycleRequest, conflictID)
		}
		return "", "", httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive, "job_id": conflictID})
	}
	// A governed mutation of this service or a stack-wide update or backup
	// executing on the action-card path holds the service as well.
	if subject.cards {
		if conflict, cardErr := h.serviceMutationConflict(e.Request.Context(), tenantID, stackID, subject.serverID, subject.controlKey, ""); cardErr != nil {
			return "", "", httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
		} else if conflict.CardID != "" {
			return "", "", mutationConflictError(e, conflict, "A service action is already active")
		}
	}
	jobID, err := h.orch.EnqueueStackKitLifecycle(e.Request.Context(), lifecycleRequest)
	if err != nil {
		if errors.Is(err, controlplane.ErrServiceOperationBusy) {
			// A second worker may have reserved the same read between the
			// conflict check and the durable insert.
			if lifecycleRequest.Operation == jobs.StackKitLifecycleApplicationInspect {
				return h.joinApplicationInspection(e, lifecycleRequest, "")
			}
			if lifecycleRequest.Operation == jobs.StackKitLifecycleApplicationRelease {
				return h.joinApplicationRelease(e, lifecycleRequest, "")
			}
			return "", "", httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive})
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return "", "", refusal
		}
		if errors.Is(err, controlplane.ErrConflict) {
			return "", "", httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
		}
		return "", "", httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to enqueue managed service action", map[string]any{"reason": err.Error()})
	}
	return jobID, "queued", nil
}

// joinApplicationInspection shares only an active read of the same
// installation by the same person. All writes retain exclusive reservation.
func (h *serviceRuntimeHandlers) joinApplicationInspection(e *httpx.Event, req jobs.StackKitLifecycleRequest, id string) (string, string, error) {
	ctx := e.Request.Context()
	store, ok := h.jobs.(controlplane.ServiceOperationJobStore)
	if !ok {
		return "", "", adoptionUnavailable(e, nil)
	}
	var err error
	if id == "" {
		id, err = store.FindUnresolvedServiceJob(ctx, req.TenantID, req.StackID, req.ServiceID, "")
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", "", adoptionUnavailable(e, err)
		}
	}
	if id != "" {
		job, err := store.GetServiceOperationJob(ctx, req.TenantID, req.StackID, req.ServiceID, id)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", "", adoptionUnavailable(e, err)
		}
		if err == nil && job != nil && job.ID == id && activeAdoptionJob(job) &&
			job.Type == string(jobs.JobTypeStackKitLifecycle) && job.Payload["owner_id"] == req.OwnerID &&
			job.Payload["operation"] == req.Operation && job.Payload["service_id"] == req.ServiceID &&
			jobs.MatchesStackKitServiceActionReceipt(job.Result, req) {
			return id, serviceActionJobStatus(job.State), nil
		}
	}
	return "", "", httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive})
}

// joinApplicationRelease joins an already-active release only when it belongs
// to the same owner, container, adoption grant, plan digest, adoption job and
// intent revision. A release for a prior adoption never matches a re-adoption.
func (h *serviceRuntimeHandlers) joinApplicationRelease(e *httpx.Event, req jobs.StackKitLifecycleRequest, id string) (string, string, error) {
	ctx := e.Request.Context()
	if req.Application == nil || req.Application.ContainerID == "" ||
		req.Application.ExpectedAdoptionGrant == "" || req.Application.ExpectedPlanDigest == "" {
		return "", "", httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive})
	}
	store, ok := h.jobs.(controlplane.ServiceOperationJobStore)
	if !ok {
		return "", "", adoptionUnavailable(e, nil)
	}
	var err error
	if id == "" {
		id, err = store.FindUnresolvedServiceJob(ctx, req.TenantID, req.StackID, req.ServiceID, "")
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", "", adoptionUnavailable(e, err)
		}
	}
	if id != "" {
		job, err := store.GetServiceOperationJob(ctx, req.TenantID, req.StackID, req.ServiceID, id)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", "", adoptionUnavailable(e, err)
		}
		if err == nil && job != nil && job.ID == id && activeAdoptionJob(job) &&
			job.Type == string(jobs.JobTypeStackKitLifecycle) && job.Payload["owner_id"] == req.OwnerID &&
			job.Payload["operation"] == jobs.StackKitLifecycleApplicationRelease && job.Payload["service_id"] == req.ServiceID {
			var active jobs.ApplicationLifecycleBinding
			if decodeRetained(job.Payload["application_binding"], &active) == nil &&
				active.ContainerID == req.Application.ContainerID &&
				active.ExpectedAdoptionGrant == req.Application.ExpectedAdoptionGrant &&
				active.ExpectedPlanDigest == req.Application.ExpectedPlanDigest &&
				active.ExpectedConsentDigest == req.Application.ExpectedConsentDigest &&
				active.ExpectedAdoptionJobID == req.Application.ExpectedAdoptionJobID &&
				active.ExpectedIntentRevision == req.Application.ExpectedIntentRevision {
				return id, serviceActionJobStatus(job.State), nil
			}
		}
	}
	return "", "", httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive})
}

// rejectServiceOffPinnedServer refuses a request pinned to expectedServerID
// when the service is not placed on exactly that server. An empty pin admits
// the owner-wide request unchanged.
func rejectServiceOffPinnedServer(e *httpx.Event, service *controlplane.ServiceRuntime, expectedServerID string) error {
	if expectedServerID == "" {
		return nil
	}
	placement := serviceregistry.NormalizePlacement(service.ServerID, service.Placement)
	if placement.TargetKind != serviceregistry.TargetKindServer || service.ServerID != expectedServerID {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service placement changed", map[string]any{"reason_code": "service_server_changed"})
	}
	return nil
}

func serviceActionDigest(expectedServerID string, parts []string) string {
	if expectedServerID != "" {
		parts = append(parts, expectedServerID)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:])
}

type ownerApprovedUnlockKey struct{}

// withOwnerApprovedUnlock marks the one call that carries the owner's signed
// answer to lifting this lock (inventoryMCPApprovedUnlockPath).
func withOwnerApprovedUnlock(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerApprovedUnlockKey{}, true)
}

// applyMutationLock asserts or clears the owner guardrail. It is executed
// entirely in the control plane: no job is enqueued and no agent is contacted,
// because the lock does not change what runs on the node - it changes what this
// control plane is willing to do to it. That is also why it deliberately skips
// the connection, freshness and inventory-revision preconditions of the
// agent-executed actions: an owner must be able to freeze a service whose agent
// is unreachable.
//
// Idempotency needs no separate ledger here. The aggregate write boundary is
// change-only, so a repeated freeze writes nothing and reports the same state;
// the required Idempotency-Key is kept for contract symmetry with the
// agent-executed actions.
func (h *serviceRuntimeHandlers) applyMutationLock(
	e *httpx.Event,
	tenantID, ownerID string,
	service *controlplane.ServiceRuntime,
	action, expectedServerID string,
) error {
	writer, ok := h.store.(controlplane.ServiceMutationLockStore)
	if !ok {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service lock control is unavailable", nil)
	}
	state := serviceregistry.MutationLocked
	reasonCode := "owner_locked"
	actor := ownerID
	if action == serviceActionUnfreeze {
		state, reasonCode, actor = serviceregistry.MutationUnlocked, "owner_unlocked", ""
	}
	if _, err := writer.SetServiceMutationLock(e.Request.Context(), tenantID, service.ID, expectedServerID,
		controlplane.ServiceMutationLock{State: state, ReasonCode: reasonCode, Actor: actor},
		reasonCode,
	); err != nil {
		if errors.Is(err, controlplane.ErrConflict) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service lock was concurrently changed", nil)
		}
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "Service not found")
		}
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to apply the service lock", nil)
	}
	return httpx.Success(e, http.StatusOK, serviceActionResponse{
		ServiceID: service.ID, Action: action, Status: "completed",
	})
}

func serviceActionJobStatus(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "pending", "waiting":
		return "queued"
	case "running", "completed", "failed", "cancelled", "canceled":
		return strings.ToLower(strings.TrimSpace(state))
	default:
		return "queued"
	}
}

func (h *serviceRuntimeHandlers) activeServiceActionJob(ctx context.Context, tenantID, stackID, serviceID, excludeJobID string) (string, error) {
	serviceJobs, ok := h.jobs.(controlplane.ServiceOperationJobStore)
	if !ok {
		return "", errors.New("complete service operation store is unavailable")
	}
	return serviceJobs.FindUnresolvedServiceJob(ctx, tenantID, stackID, serviceID, excludeJobID)
}

func metadataInt64(values map[string]any, key string) int64 {
	switch value := values[key].(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	case json.Number:
		parsed, _ := value.Int64()
		return parsed
	case string:
		parsed, _ := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return parsed
	}
	return 0
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// serviceActionKitName extracts the kit name from a service's StackKit
// identity. The inventory records either "kit@version" or only the bare
// version ("5.1.0"); a bare version names no kit, and handing it to the local
// execution binding made every action on a cloud-kit service fail with "no
// local execution binding is known for StackKit \"5.1.0\"".
func serviceActionKitName(identity string) string {
	name, _, _ := strings.Cut(strings.TrimSpace(identity), "@")
	name = strings.TrimSpace(name)
	if name == "" || (name[0] >= '0' && name[0] <= '9') {
		return ""
	}
	return name
}
