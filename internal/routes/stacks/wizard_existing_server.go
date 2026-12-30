package stacks

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// WizardExistingServers adapts the existing canonical server assignment
// authority without creating another inventory or deployment executor.
// A request with a SpecNodeID joins the server to that node of an existing
// deployment; the server must be bare or already bound to exactly that node.
type WizardExistingServers interface {
	Resolve(context.Context, WizardExistingServerRequest) error
	Assign(context.Context, WizardExistingServerRequest) error
	// Release undoes an assignment this run made before any rollout.
	Release(context.Context, WizardExistingServerRequest) error
	// SiteKind is "home" or "cloud" as the server's enrollment recorded it,
	// empty when unknown.
	SiteKind(context.Context, WizardExistingServerRequest) (string, error)
	// PublicIPv4 is the server's first globally routable public IPv4 from
	// its runtime record; false when it has none.
	PublicIPv4(context.Context, WizardExistingServerRequest) (netip.Addr, bool, error)
}

type WizardExistingServerRequest struct {
	TenantID string
	OwnerID  string
	StackID  string
	ServerID string
	// SpecNodeID is the StackSpec node a joining server becomes; empty for
	// a first installation.
	SpecNodeID string
}

// WizardMultiNodeJoin is the pinned-release gate for an enrolled server
// joining a deployment: the release must declare multi-node join for the kit.
type WizardMultiNodeJoin interface {
	RequireMultiNodeJoin(kit string) error
}

// wizardJoinBaseSpecKey holds the pre-join StackSpec, and wizardJoinRequestsKey
// the change sets prepared from it, in unfinished ledger entries of an
// existing-server join.
const (
	wizardJoinBaseSpecKey = "join_base_spec"
	wizardJoinRequestsKey = "join_requests"
)

func (h wizardRunHandlers) runWizardExistingServer(e *httpx.Event, run *wizardRunState, projection *specv2.Projection, normalized normalizedCreateStackRequest) error {
	if run.key == "" {
		return httpx.BadRequest(e, "Installing on an existing server requires an Idempotency-Key", nil)
	}
	if run.request.Managed != nil || run.request.Remote != nil || run.request.Substrate != nil {
		return httpx.BadRequest(e, "An existing enrolled server cannot request provisioning or reconnection", nil)
	}
	// Owner-bootstrap options are a generic map on the older create contract.
	// Refuse provider fields there too, so this route cannot admit a provider
	// request hidden outside the explicit managed section.
	policy := runtimePolicyConfigFromRequest(normalized)
	if hasManagedRuntimeFields(policy, runtimeFieldsFromConfig(policy)) {
		return httpx.BadRequest(e, "An existing enrolled server cannot request a managed runtime", nil)
	}
	if h.cfg.ExistingServers == nil || h.crud.orch == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Existing-server installation authority is unavailable", nil)
	}
	isModernFound := run.request.Intent.KitAssignment.KitSlug == specv2.KitSlugModern
	stackID := deterministicStackID(run.tenantID, run.ownerID, run.key)
	target := WizardExistingServerRequest{
		TenantID: run.tenantID, OwnerID: run.ownerID,
		StackID:  stackID,
		ServerID: strings.TrimSpace(run.request.Intent.Server.ExistingServerID),
	}
	var cloudTarget *WizardExistingServerRequest
	if isModernFound {
		// admitModernFounding already required the flag and two distinct
		// servers; each must also sit where its role needs it.
		target.SpecNodeID = "home-main"
		cloudTarget = &WizardExistingServerRequest{
			TenantID: run.tenantID, OwnerID: run.ownerID, StackID: stackID,
			ServerID: strings.TrimSpace(run.request.Intent.Server.CloudServerID), SpecNodeID: "cloud-edge",
		}
		if cloudTarget.ServerID == "" || cloudTarget.ServerID == target.ServerID {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
				"Modern Homelab needs one connected server at home and one connected Cloud server", wizardRunDetails(
					"wizard_modern_two_servers_required", false, "Choose a server at home and a Cloud server",
					"Modern Homelab joins one of your servers at home with one of your Cloud servers. Choose both before you continue."))
		}
		for _, role := range []struct {
			request WizardExistingServerRequest
			want    string
			code    string
			title   string
			body    string
		}{
			{target, layout.SiteKindHome, "wizard_modern_home_server_not_home", "Choose a server at home",
				"Modern Homelab keeps your data on a server at home. Choose a server you connected as a server at home."},
			{*cloudTarget, layout.SiteKindCloud, "wizard_modern_cloud_server_not_cloud", "Choose a Cloud server",
				"Modern Homelab reaches the internet through a Cloud server. Choose a server you connected as a Cloud server."},
		} {
			site, err := h.cfg.ExistingServers.SiteKind(e.Request.Context(), role.request)
			if err != nil {
				return writeWizardExistingServerError(e, err)
			}
			if site != role.want {
				return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, role.title, wizardRunDetails(role.code, false, role.title, role.body))
			}
		}
		// The home server dials the Cloud server over the inter-site link,
		// so the Cloud server needs a globally routable public IPv4.
		if _, ok, err := h.cfg.ExistingServers.PublicIPv4(e.Request.Context(), *cloudTarget); err != nil {
			return writeWizardExistingServerError(e, err)
		} else if !ok {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The Cloud server has no public address", wizardRunDetails(
				"modern_cloud_no_public_address", false, "The Cloud server has no public address",
				"Choose a Cloud server with a public IPv4 address."))
		}
	}
	if err := h.cfg.ExistingServers.Resolve(e.Request.Context(), target); err != nil {
		return writeWizardExistingServerError(e, err)
	}
	if cloudTarget != nil {
		if err := h.cfg.ExistingServers.Resolve(e.Request.Context(), *cloudTarget); err != nil {
			return writeWizardExistingServerError(e, err)
		}
	}
	// Capacity is checked per role: the Home server carries the selected
	// workloads; the Cloud server carries the edge alone.
	if handled, err := h.recheckExistingServerAttestedCapacity(e, run, target.ServerID, true); handled {
		return err
	}
	if cloudTarget != nil {
		if handled, err := h.recheckExistingServerAttestedCapacity(e, run, cloudTarget.ServerID, false); handled {
			return err
		}
	}
	if err := h.crud.requireWalletCreateRight(e, run.ownerID); err != nil {
		return err
	}
	if err := h.crud.requireWalletForCreate(e, run.ownerID, normalized); err != nil {
		return err
	}
	if handled := h.ensureWizardHomelab(e, run, run.request.Intent.Name); handled {
		return nil
	}
	normalized.HomelabID = run.homelab.ID
	normalized.StackSpecV2 = projection.Spec
	normalized.UserConfig["stackkit"] = run.request.Intent.KitAssignment.KitSlug
	stack, err := h.crud.persistStackWithRequestHash(e, run.ownerID, run.tenantID, normalized, run.requestHash)
	if err != nil || stack == nil {
		return err
	}
	if err := h.persistWizardHomelabIntent(e.Request.Context(), run, stack.Id, projection); err != nil {
		return h.failWizardIntentProjection(e, run, stack.Id, projection, err)
	}
	if err := h.crud.applyCreateOwnerBootstrap(e, run.ownerID, run.tenantID, stack, normalized); err != nil {
		return err
	}
	access, err := h.crud.issueCreateOwnerSpecAccess(e, stack, run.ownerID, run.tenantID, normalized)
	if err != nil {
		return err
	}
	// Re-read immediately before CAS: another installation may have claimed
	// this host while the pinned CLI validated the requested configuration.
	target.StackID = stack.Id
	if err := h.cfg.ExistingServers.Assign(e.Request.Context(), target); err != nil {
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, "existing_server_assignment_failed")
		return writeWizardExistingServerError(e, err)
	}
	cloudServerID := ""
	if cloudTarget != nil {
		// Admit and bind the Cloud VPS edge Guard agent to cloud-edge before
		// dispatching rollout so runTypedStackKitApply -> modernRolloutSeam()
		// resolves both home-main and cloud-edge deterministically.
		cloudTarget.StackID = stack.Id
		if assignErr := h.cfg.ExistingServers.Assign(e.Request.Context(), *cloudTarget); assignErr != nil {
			// Nothing rolled out yet: the Home server goes back to the owner
			// as a bare server instead of staying bound to a failed stack.
			// The Cloud assignment can fail after it bound the server row;
			// release both, the release is scoped and idempotent.
			reason := "modern_cloud_server_assignment_failed"
			retained, failure := h.releaseWizardServers(e.Request.Context(), assignErr, *cloudTarget, target)
			if retained {
				reason = "modern_cloud_server_assignment_failed_servers_retained"
			}
			h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, reason)
			return writeWizardExistingServerError(e, failure)
		}
		cloudServerID = cloudTarget.ServerID
	}
	jobSpec := createStackJobSpec(normalized)
	jobSpec[stackConfigKeySpecV2] = projection.Spec
	jobID, err := h.crud.orch.ProvisionStackWithOptions(stack.Id, jobSpec, orchestrator.ProvisionStackOptions{
		RequestContext: e.Request.Context(), TenantID: run.tenantID, OwnerID: run.ownerID,
		StackName: stack.Name, IdempotencyKey: "wizard-existing-server:" + run.key,
		ExistingServerID: target.ServerID, AutoDeploy: true, OwnerSpecBootstrap: ownerSpecRuntimeBootstrap(access),
	})
	if err != nil {
		reason := "existing_server_deploy_failed"
		if cloudTarget != nil && h.stackNeverStarted(e.Request.Context(), run.tenantID, stack.Id) {
			// A Modern founding bound two servers; with no rollout queued both
			// go back to the owner as bare servers. A retry with the same key
			// binds them again. A stack that is already provisioning or
			// running keeps its servers.
			var retained bool
			if retained, err = h.releaseWizardServers(e.Request.Context(), err, *cloudTarget, target); retained {
				reason = "existing_server_deploy_failed_servers_retained"
			}
		}
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, reason)
		return writeWizardExistingServerError(e, err)
	}
	return h.finishWizardFound(e, run, wizardFoundOutcome{
		stack: stack, name: stack.Name, serverID: target.ServerID, cloudServerID: cloudServerID, jobID: jobID,
		autoDeploy: true, projection: projection, ownerSpecAccess: access,
	})
}

// admitWizardJoinExistingServer admits an enrolled server joining an existing
// deployment before anything is read or written for the join: the pinned
// release must declare multi-node join for the deployment's kit, and the
// deployment must run its first validated setup, so the new node is rolled
// out through the Advanced change-set lifecycle like any other extension.
func (h wizardRunHandlers) admitWizardJoinExistingServer(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack) (bool, error) {
	if run.key == "" {
		return true, httpx.BadRequest(e, "Joining an existing server requires an Idempotency-Key", nil)
	}
	if run.request.Managed != nil || run.request.Remote != nil || run.request.Substrate != nil {
		return true, httpx.BadRequest(e, "An existing enrolled server cannot request provisioning or reconnection", nil)
	}
	if h.cfg.ExistingServers == nil || h.cfg.MultiNodeJoin == nil || h.crud.orch == nil {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Existing-server join authority is unavailable", nil)
	}
	stored, _ := stack.Config[stackConfigKeySpecV2].(map[string]any)
	// A resumed join already saved its node; a change set that failed since
	// leaves the deployment in error, and the retry still has to finish it.
	resuming := run.priorFailed != nil && run.priorFailed.Result[wizardJoinBaseSpecKey] != nil
	if (!resuming && strings.TrimSpace(stack.Status) != "running") || stored == nil || specv2.RequireCanonicalV2(stored) != nil {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The deployment must finish its first setup before a server joins it", wizardRunDetails(
				"wizard_join_existing_server_requires_running", false, "Finish the first setup",
				"A connected server can join this deployment once its first validated setup runs; nothing was changed."))
	}
	if err := h.cfg.MultiNodeJoin.RequireMultiNodeJoin(wizardDeploymentKit(stack, stored)); err != nil {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The pinned StackKits release does not support adding a server to this deployment", wizardRunDetails(
				"wizard_join_multi_node_unsupported", false, "Not supported yet",
				"This StackKit release cannot take another server into this deployment yet. Set the server up as a new deployment instead; nothing was changed."))
	}
	if locked, err := h.crud.lockedStackServices(e, run.tenantID, stack.ID, jobs.StackKitLifecycleAdvancedChangeSet); err != nil {
		return true, err
	} else if len(locked) > 0 {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Stack contains locked services", map[string]any{"reason": "service_locked", "locked_service_ids": locked})
	}
	if err := h.crud.refuseDuringServerMaintenance(e, run.tenantID, stack.ID, ""); err != nil {
		return true, err
	}
	return false, nil
}

// resolveWizardJoinExistingServer checks the server against the node the join
// projected, before the node is persisted: owned by this owner in this tenant,
// unleased, approved, connected through Guard and bare (or already this
// node, on a same-key retry). It also fixes the pre-join StackSpec the change
// set is prepared from.
func (h wizardRunHandlers) resolveWizardJoinExistingServer(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, base map[string]any, projection *specv2.Projection, persisted bool) (bool, error) {
	if strings.TrimSpace(projection.NodeID) == "" {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The join projected no new node", wizardRunDetails(
				"wizard_join_existing_server_no_node", false, "Not supported yet",
				"This StackKit release did not add a node for the server; nothing was changed."))
	}
	if !persisted {
		run.joinBaseSpec = base
	} else if prior, _ := run.priorFailed.Result[wizardJoinBaseSpecKey].(map[string]any); prior != nil {
		run.joinBaseSpec = prior
		if raw, ok := run.priorFailed.Result[wizardJoinRequestsKey]; ok {
			encoded, _ := json.Marshal(raw)
			if err := json.Unmarshal(encoded, &run.joinRequests); err != nil {
				return true, wizardExtendUnavailable(e, "The accepted change of this join is unreadable")
			}
		}
	} else {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The joined server's earlier setup can no longer be resumed", wizardRunDetails(
				"wizard_join_existing_server_resume_unavailable", false, "Start again",
				"The node of this attempt is saved, but its starting point is not. Remove that node and add the server again."))
	}
	if err := h.cfg.ExistingServers.Resolve(e.Request.Context(), h.wizardJoinServerTarget(run, stack, projection)); err != nil {
		return true, writeWizardExistingServerError(e, err)
	}
	joiningServerID := strings.TrimSpace(run.request.Intent.Server.ExistingServerID)
	if err := h.crud.orch.AdmitExistingServerFirstSetup(e.Request.Context(), run.tenantID, run.ownerID, stack.ID, joiningServerID); err != nil {
		var refusal *jobs.FirstSetupRefusal
		if errors.As(err, &refusal) {
			return true, firstSetupJoinRefused(e, stack.ID, refusal)
		}
		return true, writeWizardExistingServerError(e, err)
	}
	if handled, capErr := h.recheckExistingServerAttestedCapacity(e, run, joiningServerID, true); handled || capErr != nil {
		return true, capErr
	}
	if handled, reachErr := h.validateJoinInterNodeReachability(e, run, stack, joiningServerID); handled || reachErr != nil {
		return true, reachErr
	}
	return false, nil
}

// finishWizardJoinExistingServer binds the server to the persisted node and
// rolls the change out through the Advanced change-set lifecycle: one
// prepared change set per node the join changes, the joined node included.
// No pairing is minted: the server is already enrolled and connected.
func (h wizardRunHandlers) finishWizardJoinExistingServer(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, projection *specv2.Projection, persisted bool) error {
	ctx := e.Request.Context()
	outcome := controlplane.WizardRun{StackID: stack.ID, NodeID: projection.NodeID}
	target := h.wizardJoinServerTarget(run, stack, projection)
	if err := h.cfg.ExistingServers.Assign(ctx, target); err != nil {
		h.recordWizardRunFailure(ctx, run, outcome, "existing_server_assignment_failed")
		return writeWizardExistingServerError(e, err)
	}
	if run.joinRequests == nil {
		prepareCtx := ctx
		if persisted {
			// The server is already part of the home; finishing its join is
			// part of no plan.
			prepareCtx = middleware.WithStepWithoutPlan(ctx)
		}
		requests, err := h.crud.orch.PrepareWizardExtend(prepareCtx, run.tenantID, run.ownerID, stack.ID, run.runID, run.requestHash, run.joinBaseSpec, projection.Spec)
		if err != nil {
			h.recordWizardRunFailure(ctx, run, outcome, "join_change_set_unavailable")
			var firstSetup *jobs.FirstSetupRefusal
			if errors.As(err, &firstSetup) {
				return firstSetupJoinRefused(e, stack.ID, firstSetup)
			}
			if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
				return refusal
			}
			return wizardExtendUnavailable(e, err.Error())
		}
		// The prepared change sets are recorded before the first dispatch, so
		// a retry replays exactly these jobs.
		run.joinRequests = append([]jobs.StackKitLifecycleRequest{}, requests...)
		if err := h.writeWizardRunLedger(ctx, run, outcome, "failed", "join_change_set_pending", map[string]any{}); err != nil {
			return wizardExtendUnavailable(e, "The accepted change could not be recorded; retry with the same Idempotency-Key")
		}
	}
	jobIDs := make([]string, 0, len(run.joinRequests))
	for _, request := range run.joinRequests {
		jobID, err := h.crud.orch.EnqueueStackKitLifecycle(ctx, request)
		if err != nil {
			h.recordWizardRunFailure(ctx, run, outcome, "join_change_set_dispatch_failed")
			var firstSetup *jobs.FirstSetupRefusal
			if errors.As(err, &firstSetup) {
				return firstSetupJoinRefused(e, stack.ID, firstSetup)
			}
			if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
				return refusal
			}
			return wizardExtendUnavailable(e, "The joined server's change could not be dispatched; retry with the same Idempotency-Key")
		}
		jobIDs = append(jobIDs, jobID)
		h.linkLayoutExecution(e, run, jobID)
	}
	state, primaryJobID := wizardRunStateAccepted, ""
	if len(jobIDs) > 0 {
		state, primaryJobID = wizardRunStateProvisioning, jobIDs[0]
	}
	data := map[string]any{
		"run_kind":                 run.effectiveKind,
		"requested_run_kind":       run.request.Intent.RunKind,
		"coerced":                  run.coerced(),
		"homelab_id":               run.homelab.ID,
		"kit_assignment_mode":      wizardRunKindJoin,
		"kit_slug":                 wizardRunKitSlug(run.request, projection),
		creationStackIDField:       stack.ID,
		"server_id":                target.ServerID,
		"node_id":                  projection.NodeID,
		creationNameField:          stack.Name,
		wizardRunStateField:        state,
		"job_ids":                  jobIDs,
		wizardRunExistingServerIDs: append([]string(nil), run.existingServerIDs...),
		creationOperationsURLField: homelabDashboardURL(),
	}
	if primaryJobID != "" {
		data[creationJobIDField] = primaryJobID
	}
	if persisted {
		data["idempotent_replay"] = true
	}
	if run.layoutRecommendationID != "" {
		data[wizardRunLayoutRecommendationKey] = run.layoutRecommendationID
	}
	addWizardProjectionFields(data, projection, h.cfg.ReleaseVersion)
	outcome.JobID = primaryJobID
	if err := h.recordWizardRun(ctx, run, outcome, data); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wizard outcome could not be recorded; retry with the same Idempotency-Key", nil)
	}
	response := map[string]any{"run_id": run.runID}
	for key, value := range data {
		response[key] = value
	}
	return httpx.Success(e, http.StatusAccepted, response)
}

func (h wizardRunHandlers) wizardJoinServerTarget(run *wizardRunState, stack *controlplane.Stack, projection *specv2.Projection) WizardExistingServerRequest {
	return WizardExistingServerRequest{
		TenantID: run.tenantID, OwnerID: run.ownerID, StackID: stack.ID,
		ServerID:   strings.TrimSpace(run.request.Intent.Server.ExistingServerID),
		SpecNodeID: projection.NodeID,
	}
}

// wizardDeploymentKit is the kit of a deployment: its StackSpec's kit, else
// the kit its legacy configuration names.
func wizardDeploymentKit(stack *controlplane.Stack, spec map[string]any) string {
	if kit, ok := spec["kit"].(map[string]any); ok {
		if slug, _ := kit["slug"].(string); strings.TrimSpace(slug) != "" {
			return strings.TrimSpace(slug)
		}
	}
	return wizardLegacyMigrationTarget("", stack.Config, spec)
}

func writeWizardExistingServerError(e *httpx.Event, err error) error {
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "Existing server not found")
	}
	if errors.Is(err, controlplane.ErrConflict) || errors.Is(err, orchestrator.ErrNoAssignedWorkers) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The selected server must be owned, unassigned, approved and currently connected through Guard", wizardRunDetails(
				"wizard_existing_server_not_admitted", true, "Server not ready", "Refresh the server's Guard connection and select an available server."))
	}
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
		"Existing-server installation could not be admitted; retry with the same Idempotency-Key", wizardRunDetails(
			"wizard_existing_server_unavailable", true, "Installation unavailable", "The server was retained. Retry this installation with the same attempt key."))
}

// recheckExistingServerAttestedCapacity revalidates attested Guard inventory
// for an enrolled owned host before assignment/Apply. Unknown or stale facts
// never fabricate a block; a proven hardware/runtime deficit refuses cleanly
// while retaining all user selections.
func (h wizardRunHandlers) recheckExistingServerAttestedCapacity(e *httpx.Event, run *wizardRunState, serverID string, carriesWorkloads bool) (bool, error) {
	if h.crud.runtimeFeatures == nil || h.crud.serverStore == nil || strings.TrimSpace(serverID) == "" {
		return false, nil
	}
	enabled, err := h.crud.runtimeFeatures.IsEnabled(e.Request.Context(), "server_hardware_fit", run.ownerID)
	if err != nil || !enabled {
		return false, nil
	}
	workers, ok := h.existingServerFitWorkers(e.Request.Context(), run, serverID)
	if !ok {
		return false, nil
	}
	intent := run.request.Intent
	fit := unifier.EvaluateServerFit(existingServerFitRequest(run, serverID, carriesWorkloads), unifier.WizardRecommendationInventory{
		State:   "fresh",
		Workers: workers,
	})
	if fit != nil && fit.Status == unifier.FitStatusDoesNotFit {
		refusalClass := fit.RefusalClass
		if refusalClass == "" {
			refusalClass = unifier.RefusalClassHardwareFit
		}
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeValidation, "Selected workloads exceed the selected server capacity", map[string]any{
			detailsKeyReasonCode:      "server_hardware_incompatible",
			detailsKeyRefusalClass:    refusalClass,
			detailsKeyChoicesRetained: true,
			detailsKeyRequestedIntent: intent,
			detailsKeyRetryable:       false,
			"server_fit":              fit,
		})
	}
	return false, nil
}

// existingServerFitWorkers maps the owner's workers with their attested
// facts, naming the selected server on its own worker. ok is false when no
// worker evidence can be read; a capacity check then decides nothing.
func (h wizardRunHandlers) existingServerFitWorkers(ctx context.Context, run *wizardRunState, serverID string) ([]core.Worker, bool) {
	workerStore, ok := h.crud.serverStore.(controlplane.WorkerStore)
	if !ok || workerStore == nil {
		workerStore = h.cfg.Trust.Workers
	}
	if workerStore == nil {
		return nil, false
	}
	records, err := workerStore.ListWorkersByTenant(ctx, run.tenantID)
	if err != nil {
		return nil, false
	}
	server, serverErr := h.crud.serverStore.GetServerRuntime(ctx, run.tenantID, serverID)
	now := time.Now().UTC()
	var workers []core.Worker
	for _, record := range records {
		if strings.TrimSpace(record.OwnerSubjectID) != strings.TrimSpace(run.ownerID) {
			continue
		}
		mappedServerID := ""
		if serverErr == nil && server != nil && strings.TrimSpace(server.WorkerID) == record.ID {
			mappedServerID = server.ID
		}
		workers = append(workers, existingServerWorkerFromRecord(record, mappedServerID, now))
	}
	return workers, true
}

// existingServerFitRequest is the selection a server must carry: everything
// selected for the server that runs the workloads, the kit alone for a Modern
// Cloud server that carries only the edge.
func existingServerFitRequest(run *wizardRunState, serverID string, carriesWorkloads bool) core.WizardRecommendationRequest {
	intent := run.request.Intent
	request := core.WizardRecommendationRequest{
		KitSlug:        intent.KitAssignment.KitSlug,
		DeploymentLane: "self-hosted",
		ServerFit:      &core.WizardServerFitRequest{ServerID: serverID, Source: "guard"},
	}
	if carriesWorkloads {
		request.Goals, request.Services = intent.Goals, run.request.Services
		request.UseCaseSettings, request.UseCaseCapabilities = intent.UseCaseSettings, intent.UseCaseCapabilities
	}
	return request
}

func (h wizardRunHandlers) validateJoinInterNodeReachability(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, joiningServerID string) (bool, error) {
	if h.crud.runtimeFeatures == nil || strings.TrimSpace(joiningServerID) == "" {
		return false, nil
	}
	failReachabilityUnavailable := func() (bool, error) {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Multi-node network reachability could not be verified; retry with the same Idempotency-Key", wizardRunDetails(
				"wizard_join_reachability_unavailable", true, "Reachability check unavailable",
				"The server network reachability could not be verified. Retry this installation with the same attempt key."))
	}
	enabled, err := h.crud.runtimeFeatures.IsEnabled(e.Request.Context(), "server_hardware_fit", run.ownerID)
	if err != nil {
		return failReachabilityUnavailable()
	}
	if !enabled {
		return false, nil
	}
	if h.crud.serverStore == nil {
		return failReachabilityUnavailable()
	}
	workerStore, ok := h.crud.serverStore.(controlplane.WorkerStore)
	if !ok || workerStore == nil {
		workerStore = h.cfg.Trust.Workers
	}
	if workerStore == nil {
		return failReachabilityUnavailable()
	}
	records, err := workerStore.ListWorkersByTenant(e.Request.Context(), run.tenantID)
	if err != nil {
		return failReachabilityUnavailable()
	}
	workersByID := make(map[string]controlplane.Worker, len(records))
	for _, record := range records {
		if strings.TrimSpace(record.OwnerSubjectID) == strings.TrimSpace(run.ownerID) {
			workersByID[record.ID] = record
		}
	}
	joiningServer, err := h.crud.serverStore.GetServerRuntime(e.Request.Context(), run.tenantID, joiningServerID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
				"The selected server lacks a reachable site address for multi-node networking", wizardRunDetails(
					"node_address_unreachable", false, "Reachable address required",
					"Reconnect this server with a valid non-loopback IP address before joining the deployment."))
		}
		return failReachabilityUnavailable()
	}
	if joiningServer == nil {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The selected server lacks a reachable site address for multi-node networking", wizardRunDetails(
				"node_address_unreachable", false, "Reachable address required",
				"Reconnect this server with a valid non-loopback IP address before joining the deployment."))
	}
	if joiningServer.ConnectionState != "connected" && joiningServer.ConnectionState != "degraded" {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The selected server is not connected for multi-node networking", wizardRunDetails(
				"node_address_unreachable", false, "Connected server required",
				"Reconnect this server through Guard before joining the deployment."))
	}
	worker, found := workersByID[strings.TrimSpace(joiningServer.WorkerID)]
	if !found || !validExistingSiteAddress(worker.IP) {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The selected server lacks a reachable site address for multi-node networking", wizardRunDetails(
				"node_address_unreachable", false, "Reachable address required",
				"Reconnect this server with a valid non-loopback IP address before joining the deployment."))
	}
	servers, listErr := h.crud.serverStore.ListServerRuntimesByTenant(e.Request.Context(), run.tenantID, stack.ID)
	if listErr != nil {
		return failReachabilityUnavailable()
	}
	for _, srv := range servers {
		if srv.TenantID != run.tenantID || srv.OwnerSubjectID != run.ownerID ||
			srv.DesiredState == "decommissioned" || srv.DecommissionedAt != nil {
			continue
		}
		if srv.ConnectionState != "connected" && srv.ConnectionState != "degraded" {
			return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
				"An existing deployment node is not connected for multi-node networking", wizardRunDetails(
					"node_address_unreachable", false, "Connected nodes required",
					"Ensure every node in the deployment is connected through Guard before joining another server."))
		}
		existingWorker, found := workersByID[strings.TrimSpace(srv.WorkerID)]
		if !found || !validExistingSiteAddress(existingWorker.IP) {
			return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
				"An existing deployment node lacks a reachable site address for multi-node networking", wizardRunDetails(
					"node_address_unreachable", false, "Reachable address required",
					"Ensure every connected node in the deployment has a valid non-loopback IP address."))
		}
	}
	return false, nil
}

var existingSiteFederationLinkPrefix = netip.MustParsePrefix("198.18.0.0/15")

func validExistingSiteAddress(raw string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	return addr.IsGlobalUnicast() && !addr.IsLoopback() && !existingSiteFederationLinkPrefix.Contains(addr)
}

func existingServerWorkerFromRecord(record controlplane.Worker, serverID string, now time.Time) core.Worker {
	tags := make(map[string]string, len(record.Tags)+1)
	for key, value := range record.Tags {
		if text, ok := value.(string); ok && strings.TrimSpace(key) != "" {
			tags[strings.TrimSpace(key)] = strings.TrimSpace(text)
		}
	}
	if ip := strings.TrimSpace(record.IP); ip != "" {
		tags["ip"] = ip
	}
	worker := core.Worker{
		ID:       record.ID,
		ServerID: serverID,
		Name:     record.Hostname,
		Status:   record.Status,
		StackID:  strings.TrimSpace(record.StackID),
		Capabilities: core.WorkerCapabilities{
			CPU:            record.CPUCores,
			RAM:            record.RAMMB,
			Disk:           record.DiskGB,
			Arch:           record.Arch,
			OS:             record.OS,
			DockerVersion:  record.DockerVersion,
			HasNVMe:        record.HasNVME,
			HasHWTranscode: record.HasHWTranscode,
		},
		Tags: tags,
	}
	host, _ := record.Resources["host"].(map[string]any)
	if gpu := strings.TrimSpace(record.GPU); gpu != "" {
		worker.Capabilities.GPU = &core.GPUInfo{Model: gpu}
	}
	if rawHW, ok := host["hardware"]; ok && rawHW != nil {
		if encoded, err := json.Marshal(rawHW); err == nil {
			var hw httpguard.HostHardware
			if json.Unmarshal(encoded, &hw) == nil {
				if clean := hw.Sanitized(); clean != nil {
					worker.Capabilities.AMD64MicroarchitectureLevel = clean.AMD64Level
					if clean.GPU != nil {
						info := core.GPUInfo{Vendor: clean.GPU.Vendor, DriverMajor: clean.GPU.DriverMajor}
						if worker.Capabilities.GPU != nil {
							info.Model = worker.Capabilities.GPU.Model
						}
						worker.Capabilities.GPU = &info
					}
				}
			}
		}
	}
	if rawVols, ok := host["volumes"].([]any); ok && len(rawVols) > 0 {
		if encoded, err := json.Marshal(rawVols); err == nil {
			var parsed []httpguard.HostVolume
			if json.Unmarshal(encoded, &parsed) == nil {
				for _, vol := range httpguard.SanitizeHostVolumes(parsed) {
					worker.Capabilities.Volumes = append(worker.Capabilities.Volumes, core.StorageVolume{
						MountPoint: vol.MountPoint,
						SizeGB:     vol.SizeGB,
						FreeGB:     vol.FreeGB,
						Filesystem: vol.Filesystem,
						Label:      vol.Label,
						External:   vol.External,
					})
				}
			}
		}
	}
	if record.LastSeenAt != nil && now.Sub(record.LastSeenAt.UTC()) <= 10*time.Minute {
		if sample, ok := controlplane.HostMetricSample(host); ok {
			axes := 0
			if sample.CPU != nil && worker.Capabilities.CPU > 0 {
				worker.Usage.CPU = int(math.Ceil(*sample.CPU / 100 * float64(worker.Capabilities.CPU)))
				axes++
			}
			if sample.Memory != nil && worker.Capabilities.RAM > 0 {
				worker.Usage.RAM = int(math.Ceil(*sample.Memory / 100 * float64(worker.Capabilities.RAM)))
				axes++
			}
			if sample.Disk != nil && worker.Capabilities.Disk > 0 {
				worker.Usage.Disk = int(math.Ceil(*sample.Disk / 100 * float64(worker.Capabilities.Disk)))
				axes++
			}
			// A partial reading leaves an axis unknown, not idle.
			worker.UsageObserved = axes == 3
		}
	}
	return worker
}

// Keys of a capacity refusal's details, beside detailsKeyReasonCode and
// detailsKeyRetryable.
const (
	detailsKeyRefusalClass    = "refusal_class"
	detailsKeyChoicesRetained = "choices_retained"
	detailsKeyRequestedIntent = "requested_intent"
)

// releaseWizardServers returns servers this run bound to the owner as bare
// servers. It reports whether any of them stayed bound, joining each release
// error to the failure that caused the release.
func (h wizardRunHandlers) releaseWizardServers(ctx context.Context, failure error, servers ...WizardExistingServerRequest) (bool, error) {
	retained := false
	for _, bound := range servers {
		if releaseErr := h.cfg.ExistingServers.Release(ctx, bound); releaseErr != nil {
			retained = true
			failure = errors.Join(failure, releaseErr)
		}
	}
	return retained, failure
}

// stackNeverStarted reports that the stack is readable and neither
// provisioning nor running; anything else keeps its server bindings.
func (h wizardRunHandlers) stackNeverStarted(ctx context.Context, tenantID, stackID string) bool {
	current, err := h.crud.stackStore.GetStack(ctx, tenantID, stackID)
	if err != nil || current == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(current.Status)) {
	case wizardRunStateProvisioning, "running":
		return false
	}
	return true
}
