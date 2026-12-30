package stacks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

func (h crudRouteHandlers) destroyStack(e *httpx.Event) error {
	if h.stackStore == nil || h.jobStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack destroy authority is temporarily unavailable", map[string]any{
				"reason_code": "stack_destroy_authority_unavailable",
				"retryable":   true,
			})
	}
	stackID := e.Request.PathValue("id")
	stack, err := h.findOwnedStoreStack(e, stackID)
	if err != nil {
		return err
	}
	if demoProtectedStoreStackRequest(e, stack) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"The protected kombify demo anchor cannot be destroyed", demoRestrictedStackDetails("stack_destroy"))
	}
	destroyInput, bodyErr := readDestroyStackRequest(e.Request)
	if bodyErr != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, bodyErr.Error(), nil)
	}
	copiesWarning, warnErr := h.admitDestroyCopiesWarning(e, stack, destroyInput.copiesWarningVersion)
	if warnErr != nil {
		return warnErr
	}
	// Only the orchestrator can bind server disposition, admission and
	// managed runtime ownership to a job. A warning is no such admission.
	if h.orch == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Cannot start removal while the orchestrator is unavailable", map[string]any{
				"reason_code": "stack_destroy_authority_unavailable",
				"retryable":   true,
			})
	}
	jobID, destroyErr := h.orch.DestroyStackWithOptions(stackID, orchestrator.ProvisionStackOptions{
		RequestContext:    e.Request.Context(),
		TenantID:          stack.TenantID,
		OwnerID:           stack.OwnerSubjectID,
		StackName:         stack.Name,
		OfflineRemoval:    destroyInput.offlineRemoval,
		ServerDisposition: destroyInput.serverDisposition,
		CopiesWarning:     copiesWarning,
	})
	if destroyErr != nil {
		if refusal := tenantguard.ExecutionRefusal(destroyErr); refusal != nil {
			return refusal
		}
		if refused, refusal := offlineRemovalRefusal(e, destroyErr); refused {
			return refusal
		}
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Failed to start destruction", map[string]any{
			"reason": destroyErr.Error(),
		})
	}
	return jobAccepted(e, "Destroy started", jobID)
}

func (h crudRouteHandlers) jobStats(e *httpx.Event) error {
	if _, err := requireStackAuth(e); err != nil {
		return err
	}
	if h.orch == nil {
		return httpx.Success(e, http.StatusOK, map[string]any{
			"available": false,
			"message":   "Orchestrator not connected",
		})
	}
	return httpx.Success(e, http.StatusOK, map[string]any{
		"available": true,
		"stats":     h.orch.GetQueueStats(),
	})
}

func tenantIDFromRequest(e *httpx.Event) string {
	if e == nil || e.Request == nil {
		return ""
	}
	id := identity.FromContext(e.Request.Context())
	if id != nil && strings.TrimSpace(id.OrgID) != "" {
		return strings.TrimSpace(id.OrgID)
	}
	if e.Auth != nil {
		return strings.TrimSpace(e.Auth.GetString("org_id"))
	}
	return ""
}

func (h crudRouteHandlers) findOwnedStoreStack(e *httpx.Event, stackID string) (*controlplane.Stack, error) {
	return findOwnedStack(e, h.stackStore, stackID)
}

// StackReader limits deployment lookups to an exact tenant and stack.
type StackReader interface {
	GetStack(ctx context.Context, tenantID, stackID string) (*controlplane.Stack, error)
}

func findOwnedStack(e *httpx.Event, store StackReader, stackID string) (*controlplane.Stack, error) {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return nil, authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.stacks.read")
	if tenantErr != nil {
		return nil, tenantErr
	}
	stackID = strings.TrimSpace(stackID)
	if stackID == "" {
		return nil, httpx.NewBadRequestError("Stack ID is required", nil)
	}
	if store == nil {
		return nil, httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Stack lookup unavailable", nil)
	}
	stack, err := store.GetStack(e.Request.Context(), tenantID, stackID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil, httpx.NewNotFoundError("Stack not found", nil)
		}
		return nil, httpx.NewInternalServerError("Failed to fetch stack", nil)
	}
	if stack == nil || stack.TenantID != tenantID || stack.ID != stackID || stack.OwnerSubjectID != ownerID || stack.DeletedAt != nil {
		// Indistinguishable from a missing stack (platform-s95wlq).
		return nil, httpx.NewNotFoundError("Stack not found", nil)
	}
	return stack, nil
}

func (h crudRouteHandlers) startCreateStackWithOrchestrator(e *httpx.Event, dispatch createStackDispatch) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}
	autoDeploy := shouldStartRolloutAfterCreate(dispatch.spec)
	tenantID := strings.TrimSpace(dispatch.tenantID)
	startCtx, cancel := context.WithTimeout(wikiInstallContext(e, ownerID, tenantID), 30*time.Second)
	defer cancel()
	jobID, err := h.orch.ProvisionStackWithOptions(dispatch.stackID, dispatch.spec, orchestrator.ProvisionStackOptions{
		AutoDeploy:           autoDeploy,
		OwnerSpecBootstrap:   ownerSpecRuntimeBootstrap(dispatch.ownerSpecAccess),
		RequestContext:       startCtx,
		OwnerID:              ownerID,
		StackName:            dispatch.name,
		TenantID:             tenantID,
		PreparedManagedLease: dispatch.preparedLease,
	})
	if err != nil {
		if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
			return managedWikiInstallRefusal(e)
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return refusal
		}
		if createStackIdempotencyKey(e) != "" {
			if handled, replayErr := h.replayCreateJob(e, tenantID, &persistedStack{Id: dispatch.stackID, Name: dispatch.name, IdempotentReplay: true}, dispatch.serverID); handled || replayErr != nil {
				return replayErr
			}
		}
		h.markStackProvisionStartFailed(e.Request.Context(), dispatch.stackID, tenantID)
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Failed to start provisioning", map[string]any{
			"reason": err.Error(),
		})
	}
	message := "Stack created; Unifier started"
	if autoDeploy {
		message = "Stack created; managed runtime preparation started. Rollout waits for fresh Guard verification."
	}
	return h.writeCreateStackAccepted(e, dispatch, map[string]any{
		"kit_deployment_id": dispatch.stackID,
		"server_id":         dispatch.serverID,
		"job_id":            jobID,
		"name":              dispatch.name,
		"state":             "provisioning",
		"message":           message,
		"auto_deploy":       autoDeploy,
		"operations_url":    homelabDashboardURL(),
	})
}

func (h crudRouteHandlers) markStackProvisionStartFailed(ctx context.Context, stackID, tenantID string) {
	if h.stackStore != nil && strings.TrimSpace(tenantID) != "" {
		_, _ = h.stackStore.UpdateStackRuntime(ctx, tenantID, stackID, controlplane.RuntimeUpdate{
			Status: "failed",
		})
	}
}

// shouldStartRolloutAfterCreate returns true when the persisted stack spec
// selects a managed cloud runtime (kombify-cloud / monthly runtime). In that
// case the provision job requests a guarded auto-rollout. The job may chain
// into deploy only after the canonical control plane proves the exact native
// lease and a fresh Guard runtime. Self-hosted and connect-remote flows still
// require explicit "Review + Start" because they need worker registration first.
func shouldStartRolloutAfterCreate(spec map[string]interface{}) bool {
	if spec == nil {
		return false
	}
	fields := runtimeFieldsFromConfig(spec)
	return hasManagedRuntimeFields(spec, fields)
}

func ownerSpecRuntimeBootstrap(access ownerSpecBootstrapAccess) *jobs.OwnerSpecBootstrap {
	if !access.complete() {
		return nil
	}
	return &jobs.OwnerSpecBootstrap{
		Endpoint:  access.Endpoint,
		Token:     access.Token,
		ExpiresAt: access.ExpiresAt.UTC().Format(time.RFC3339),
		Scopes:    []string{ownerSpecReadScope},
	}
}

// ownerSpecBootstrapAccessForStoreDeploy mints owner-spec bootstrap access for
// a canonical control-plane stack whose config carries a seeded owner bootstrap.
func (h crudRouteHandlers) ownerSpecBootstrapAccessForStoreDeploy(ctx context.Context, stack *controlplane.Stack) (ownerSpecBootstrapAccess, error) {
	if stack == nil {
		return ownerSpecBootstrapAccess{}, nil
	}
	bootstrap, ok := ownerBootstrapFromRequest(normalizedCreateStackRequest{UserConfig: stack.Config})
	if !ok || !ownerSourceSeedsPocketID(bootstrap.Source) {
		return ownerSpecBootstrapAccess{}, nil
	}
	ownerID := strings.TrimSpace(stack.OwnerSubjectID)
	if ownerID == "" {
		return ownerSpecBootstrapAccess{}, fmt.Errorf("stack owner id is required for owner spec bootstrap")
	}
	tenantID := strings.TrimSpace(stack.TenantID)
	if tenantID == "" {
		return ownerSpecBootstrapAccess{}, fmt.Errorf("stack tenant id is required for owner spec bootstrap")
	}
	return h.issueOwnerSpecBootstrapAccessForTenant(ctx, tenantID, stack.ID, ownerID, time.Now().UTC())
}

func (h crudRouteHandlers) startCreateStackQueued(e *httpx.Event, dispatch createStackDispatch) error {
	if h.jobStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack job authority is temporarily unavailable", map[string]any{
				detailsKeyReasonCode: "stack_job_authority_unavailable",
				detailsKeyRetryable:  true,
			})
	}
	jobID, err := h.createQueuedJob(e, queuedJobParams{
		tenantID:    dispatch.tenantID,
		jobType:     "provision",
		stackID:     dispatch.stackID,
		currentStep: "Queued (no orchestrator available)",
		stackStatus: "provisioning",
	})
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create job", nil)
	}
	return h.writeCreateStackAccepted(e, dispatch, map[string]any{
		"kit_deployment_id": dispatch.stackID,
		"server_id":         dispatch.serverID,
		"job_id":            jobID,
		"name":              dispatch.name,
		"state":             "provisioning",
		"message":           "Stack created; job queued (orchestrator not connected)",
		"operations_url":    homelabDashboardURL(),
	})
}

func (h crudRouteHandlers) writeCreateStackAccepted(e *httpx.Event, dispatch createStackDispatch, response map[string]any) error {
	if dispatch.importValidation != nil {
		response["candidate_validation"] = dispatch.importValidation
	}
	return httpx.Success(e, http.StatusAccepted, addOwnerSpecResponseFields(e.Request.Context(), response, dispatch.ownerSpecAccess))
}

func (h crudRouteHandlers) createQueuedJob(e *httpx.Event, params queuedJobParams) (string, error) {
	if h.jobStore == nil {
		return "", fmt.Errorf("canonical job store is required")
	}
	tenantID := strings.TrimSpace(params.tenantID)
	if tenantID == "" {
		return "", fmt.Errorf("tenant context is required")
	}
	job, err := h.jobStore.UpsertJob(e.Request.Context(), controlplane.UpsertJobRequest{
		ID:       uuid.NewString(),
		TenantID: tenantID,
		StackID:  params.stackID,
		Type:     params.jobType,
		State:    "pending",
		Step:     params.currentStep,
		Message:  params.currentStep,
	})
	if err != nil {
		return "", err
	}
	if h.stackStore != nil {
		_, _ = h.stackStore.UpdateStackRuntime(e.Request.Context(), tenantID, params.stackID, controlplane.RuntimeUpdate{
			Status: params.stackStatus,
		})
	}
	return job.ID, nil
}

func stackSpecFromRequestOrStore(body io.Reader, stack *controlplane.Stack) (map[string]interface{}, string) {
	spec, msg := stackSpecFromRequest(body)
	if msg != "" || spec != nil {
		return spec, msg
	}
	if stack == nil || stack.Config == nil {
		return nil, "No spec provided and no config stored in stack"
	}
	if userConfig, ok := stackSpecMapFromValue(stack.Config["user_config"]); ok {
		// Native-v2 stacks keep their projected spec as a config sibling of
		// user_config; a re-provision must carry it into the job payload or
		// the rollout degrades to the template projection.
		if specV2, ok := stackSpecMapFromValue(stack.Config[stackConfigKeySpecV2]); ok {
			if _, exists := userConfig[stackConfigKeySpecV2]; !exists {
				withSpec := make(map[string]interface{}, len(userConfig)+1)
				for key, value := range userConfig {
					withSpec[key] = value
				}
				withSpec[stackConfigKeySpecV2] = specV2
				return withSpec, ""
			}
		}
		return userConfig, ""
	}
	if config, ok := stackSpecMapFromValue(stack.Config); ok {
		return config, ""
	}
	return nil, "Invalid config stored in stack"
}

func stackSpecFromRequest(body io.Reader) (map[string]interface{}, string) {
	var spec map[string]interface{}
	data, err := io.ReadAll(body)
	if err == nil && len(data) > 0 {
		if jsonErr := json.Unmarshal(data, &spec); jsonErr != nil {
			return nil, "Invalid JSON in request body"
		}
	}
	if spec != nil {
		// Only the wizard-run facade (after fail-closed projection + pinned
		// CLI validation) and the stored config may carry the v2 projection;
		// a request body must not smuggle one past that admission.
		delete(spec, stackConfigKeySpecV2)
	}
	return spec, ""
}

func stackSpecMapFromValue(value any) (map[string]interface{}, bool) {
	if value == nil {
		return nil, false
	}
	if configMap, ok := value.(map[string]interface{}); ok {
		return configMap, true
	}
	configBytes, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var spec map[string]interface{}
	if err := json.Unmarshal(configBytes, &spec); err != nil {
		return nil, false
	}
	return spec, true
}

func rejectActiveStoreStack(e *httpx.Event, stack *controlplane.Stack) error {
	if stack == nil {
		return httpx.NewNotFoundError("Stack not found", nil)
	}
	status := strings.TrimSpace(stack.Status)
	if status == "running" || status == "provisioning" {
		return httpx.NewBadRequestError("Stack is already running or provisioning", nil)
	}
	return nil
}

// rejectActiveStoreStackDeploy keeps generic provision fencing intact while
// allowing a user-owned server to start a fresh StackKit rollout after the
// newest deploy/provision attempt failed. The newest durable job is the
// authority; an older historical failure never reopens a running stack.
func (h crudRouteHandlers) rejectActiveStoreStackDeploy(e *httpx.Event, stack *controlplane.Stack) error {
	if stack == nil {
		return httpx.NewNotFoundError("Stack not found", nil)
	}
	status := strings.TrimSpace(stack.Status)
	if status != "running" {
		return rejectActiveStoreStack(e, stack)
	}
	if h.jobStore != nil {
		jobs, err := h.jobStore.ListJobsByStack(e.Request.Context(), stack.TenantID, stack.ID, 1)
		if err == nil && latestJobAllowsFreshRollout(jobs) {
			return nil
		}
	}
	return httpx.NewBadRequestError("Stack is already running or provisioning", nil)
}

func latestJobAllowsFreshRollout(jobs []controlplane.Job) bool {
	if len(jobs) == 0 || strings.TrimSpace(strings.ToLower(jobs[0].State)) != "failed" {
		return false
	}
	switch strings.TrimSpace(strings.ToLower(jobs[0].Type)) {
	case "deploy", "provision":
		return true
	default:
		return false
	}
}

func jobAccepted(e *httpx.Event, message, jobID string) error {
	return httpx.Success(e, http.StatusAccepted, map[string]any{
		"success": true,
		"message": message,
		"job_id":  jobID,
	})
}
