package stacks

import (
	"errors"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/specv2"
	"net/http"
	"strings"
)

// runWizardJoin appends the run's server to an existing kit deployment: load +
// owner-check the stack, snapshot the server baseline, take the stored
// Architecture v2 spec or materialize the kit seed when the stored document
// is missing or not canonical, project, CLI-validate, and persist through
// one stack-config CAS. User-owned Nodes then mint pairing;
// managed Nodes dispatch through the canonical managed-runtime authority. A
// same-key retry whose earlier attempt already persisted its node reuses that
// node instead of appending a phantom sibling.
func (h wizardRunHandlers) runWizardJoin(e *httpx.Event, run *wizardRunState) error {
	stack, findErr := h.crud.findOwnedStoreStack(e, run.request.Intent.KitAssignment.KitDeploymentID)
	if findErr != nil {
		return findErr
	}
	existingServer := strings.TrimSpace(run.request.Intent.Server.ExistingServerID) != ""
	if existingServer {
		if handled, err := h.admitWizardJoinExistingServer(e, run, stack); handled {
			return err
		}
	}
	managedJoin := wizardRunTransport(run.request) == specv2.TransportKombifyCloud
	if managedJoin && h.cfg.ManagedExpansion == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Managed runtime expansion is unavailable", wizardRunDetails(
				"wizard_managed_expansion_unavailable", true,
				"Managed expansion unavailable",
				"Retry when the native managed-runtime authority is available; no Node was added.",
			))
	}
	if managedJoin && (run.request.Managed == nil || strings.TrimSpace(run.request.Managed.ProviderID) == "") {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Managed provider selection is required", wizardRunDetails(
				"wizard_managed_provider_required", false,
				"Select a managed provider",
				"Choose a managed provider before adding this managed Node.",
			))
	}
	baseline, handled := h.captureWizardJoinServerBaseline(e, run, stack.ID)
	if handled {
		return nil
	}
	run.existingServerIDs = baseline
	base, migrated, baseErr := h.resolveWizardJoinBase(run, stack)
	if baseErr != nil {
		return baseErr
	}

	// Every kind of join changes a home that already runs, so it is refused
	// before the node is saved. A home in its first setup stays free, and so
	// does the retry of a join whose node is already part of the home.
	if HomeRuns(stack) && !joinedNodeSaved(run, stack, base) {
		if refusal := tenantguard.RequireChangePlan(e.Request.Context(), run.tenantID, run.ownerID); refusal != nil {
			return refusal
		}
	}

	projection, persisted, handled := h.resolveJoinProjection(e, run, stack, base)
	if handled {
		return nil
	}
	if existingServer {
		if handled, err := h.resolveWizardJoinExistingServer(e, run, stack, base, projection, persisted); handled {
			return err
		}
	}
	if homelabHandled := h.ensureWizardHomelab(e, run, stack.Name); homelabHandled {
		return nil
	}
	if !persisted {
		if run.key == "" {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
				"Joining a Node requires an Idempotency-Key", wizardRunDetails(
					"wizard_projection_identity_requires_key", false, "Retry this creation attempt",
					"Submit the attempt with its Idempotency-Key; no Node was added."))
		}
		store, ok := h.crud.stackStore.(controlplane.AtomicWizardProjectionStore)
		if !ok {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
				"Atomic Wizard projection persistence is unavailable", nil)
		}
		pending := map[string]any{}
		addWizardProjectionFields(pending, projection, h.cfg.ReleaseVersion)
		pending["unmapped_goals"] = append([]string{}, projection.UnmappedGoals...)
		entry := h.wizardRunLedgerEntry(run, controlplane.WizardRun{
			StackID: stack.ID, NodeID: projection.NodeID, Status: "failed", ErrorReason: "projection_pending",
		}, pending)
		newConfig := map[string]any{}
		for key, value := range stack.Config {
			newConfig[key] = value
		}
		newConfig[stackConfigKeySpecV2] = projection.Spec
		if migrated {
			newConfig[stackConfigKeySpecV1State] = stackConfigSpecV1Archived
		}
		// CAS and the run-to-node identity commit together. Neither a cancelled
		// later request nor a concurrent CAS loser can claim another run's Node.
		committed, _ := stack.Config[stackConfigKeySpecV2].(map[string]any)
		proof, err := managedWikiCommitProof(e, run.tenantID, run.ownerID, stack.ID, committed, projection.Spec, false)
		if err != nil {
			return err
		}
		_, storedRun, updateErr := store.CommitWizardJoinProjection(e.Request.Context(), controlplane.StackConfigCAS{
			ManagedWikiCommit: proof,
			TenantID:          run.tenantID, StackID: stack.ID,
			ExpectedUpdatedAt: stack.UpdatedAt, Config: newConfig,
		}, entry)
		if errors.Is(updateErr, controlplane.ErrManagedWikiInstallNotAdmitted) {
			return managedWikiInstallRefusal(e)
		}
		if refusal := tenantguard.ExecutionRefusal(updateErr); refusal != nil {
			return refusal
		}
		if errors.Is(updateErr, controlplane.ErrConflict) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
				"The StackKit deployment changed while this Node was being added", wizardRunDetails(
					"wizard_join_config_changed", true,
					"Deployment changed",
					"Reload the deployment and retry adding the Node; no pairing token was created.",
				))
		}
		if updateErr != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"Failed to persist the joined node", nil)
		}
		run.runID = storedRun.ID
		run.priorFailed = storedRun
	}
	// Persist goal reconciliation before pairing. A pairing failure records a
	// resumable run after the projected spec already became authoritative; the
	// goal state and its idempotent outbox event must cross that same boundary.
	if intentErr := h.persistWizardHomelabIntent(e.Request.Context(), run, stack.ID, projection); intentErr != nil {
		return h.failWizardIntentProjection(e, run, stack.ID, projection, intentErr)
	}
	if stack.HomelabID == "" {
		// Heal the homelab link on legacy stacks; the composite FK guards
		// cross-tenant writes, so a failure here is logged, not fatal.
		if _, linkErr := h.crud.stackStore.SetStackHomelab(e.Request.Context(), run.tenantID, stack.ID, run.homelab.ID); linkErr != nil {
			logger.Default().Warn("wizard_join_homelab_link_failed", "error", linkErr, "stack_id", stack.ID)
		}
	}
	if managedJoin {
		return h.runWizardManagedJoin(e, run, stack, projection, persisted)
	}
	if existingServer {
		return h.finishWizardJoinExistingServer(e, run, stack, projection, persisted)
	}

	plannedServerID, err := h.crud.persistJoinServerIntent(
		e.Request.Context(),
		run.ownerID,
		run.tenantID,
		stack,
		projection,
		wizardRunTransport(run.request),
		wizardJoinRemoteHost(run, stack),
	)
	if err != nil {
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{
			StackID: stack.ID, NodeID: projection.NodeID,
		}, "join_server_intent_failed")
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"Failed to reserve the joined Node in inventory", wizardRunDetails(
				"wizard_join_server_intent_failed", true,
				"Node inventory unavailable",
				"Retry with the same Idempotency-Key; no pairing token was created.",
			))
	}

	if wizardRunTransport(run.request) == specv2.TransportConnectRemote {
		if err := h.persistWizardRemoteConnectionBinding(e.Request.Context(), run, stack.ID); err != nil {
			h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{
				StackID: stack.ID, NodeID: projection.NodeID,
			}, "remote_connection_persist_failed")
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
				"Could not persist the remote SSH connection", wizardRunDetails(
					"wizard_remote_connection_persist_failed", true,
					"Connection not saved",
					err.Error(),
				))
		}
	}

	minted, handled := h.mintWizardPairing(e, run, stack, stack.Name, projection)
	if handled {
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{
			StackID: stack.ID, NodeID: projection.NodeID,
		}, "pairing_mint_failed")
		return nil
	}
	if wizardRunTransport(run.request) == specv2.TransportConnectRemote {
		h.startWizardRemoteEnrollment(e, run, stack.ID, minted, plannedServerID)
	}
	var guest *WizardGuestProvisionResult
	if wizardRunTransport(run.request) == specv2.TransportHypervisor {
		var failed bool
		guest, failed = h.provisionWizardGuest(e, run, projection, stack.ID, minted, ownerSpecBootstrapAccess{})
		if failed {
			return nil
		}
	}
	data := map[string]any{
		"run_kind":                 run.effectiveKind,
		"requested_run_kind":       run.request.Intent.RunKind,
		"coerced":                  run.coerced(),
		"homelab_id":               run.homelab.ID,
		"kit_assignment_mode":      wizardRunKindJoin,
		"kit_slug":                 wizardRunKitSlug(run.request, projection),
		creationStackIDField:       stack.ID,
		"node_id":                  projection.NodeID,
		creationNameField:          stack.Name,
		wizardRunStateField:        wizardRunStateAwaitingPairing,
		"pairing_job_id":           minted.JobID,
		wizardRunExistingServerIDs: append([]string(nil), run.existingServerIDs...),
		creationOperationsURLField: homelabDashboardURL(),
	}
	if plannedServerID = strings.TrimSpace(plannedServerID); plannedServerID != "" {
		data[wizardRunPlannedServerID] = plannedServerID
	}
	guestJobID := ""
	if guest != nil {
		guestJobID = guest.JobID
		data[creationJobIDField] = guest.JobID
		data["server_id"] = guest.ServerID
		data["operation_id"] = guest.OperationID
		if guest.Appliance != nil {
			data["appliance"] = guest.Appliance
		}
		data[wizardRunStateField] = wizardRunStateProvisioning
	}
	if persisted {
		data["idempotent_replay"] = true
	}
	if run.layoutRecommendationID != "" {
		data[wizardRunLayoutRecommendationKey] = run.layoutRecommendationID
		h.linkLayoutExecution(e, run, firstNonEmptyWizardJob(guestJobID, minted.JobID))
	}
	addWizardProjectionFields(data, projection, h.cfg.ReleaseVersion)

	if err := h.recordWizardRun(e.Request.Context(), run, controlplane.WizardRun{
		StackID: stack.ID, NodeID: projection.NodeID, PairingJobID: minted.JobID, JobID: guestJobID,
	}, data); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wizard outcome could not be recorded; retry with the same Idempotency-Key", nil)
	}

	response := map[string]any{"run_id": run.runID}
	for key, value := range data {
		response[key] = value
	}
	return httpx.Success(e, http.StatusAccepted, response)
}

// resolveWizardJoinBase returns the stored native-v2 spec when it is
// canonical. Otherwise it materializes the kit's Architecture v2 seed so
// Additional Node can proceed without sending a v1 document (or v2 fields
// such as useCases on v1) through the StackKits migrate adapter.
func (h wizardRunHandlers) resolveWizardJoinBase(run *wizardRunState, stack *controlplane.Stack) (map[string]any, bool, error) {
	stored, _ := stack.Config[stackConfigKeySpecV2].(map[string]any)
	if specv2.RequireCanonicalV2(stored) == nil {
		return stored, false, nil
	}
	legacy := stackSpecMapFromValueOrEmpty(stack.Config["user_config"])
	targetKit := wizardLegacyMigrationTarget(run.request.Intent.KitAssignment.KitSlug, stack.Config, stored)
	if targetKit == "" {
		targetKit = wizardLegacyMigrationTarget(run.request.Intent.KitAssignment.KitSlug, stack.Config, legacy)
	}
	if targetKit == "" {
		targetKit = specv2.KitSlugBasement
	}
	base, err := materializeWizardSeed(h.cfg.Seeds, stack.Name, targetKit, run.request.Intent.Access.Mode, wizardLegacyDomainBase(stored, legacy))
	return base, err == nil, err
}
