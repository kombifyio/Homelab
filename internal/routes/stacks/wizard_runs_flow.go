// Wizard-run flow lanes (found / join), shared dispatch, pairing mint, and
// ledger recording. Split from wizard_runs.go to keep each lane readable.
//
// Resume model: every side-effectful partial failure records a failed ledger
// entry, and a same-key retry converges on the earlier outcome — the found
// lane through the deterministic keyed stack id (skip re-dispatch, re-mint
// pairing), the join lane through the recorded node id (skip re-append).
package stacks

import (
	"errors"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
	"net/http"
	"strings"
)

// runWizardFound creates a new kit deployment: seed -> project -> validate
// (fail closed, nothing persisted on rejection) -> create-stack core ->
// dispatch -> pairing (self-host transports) -> ledger.
func (h wizardRunHandlers) runWizardFound(e *httpx.Event, run *wizardRunState) error {
	if handled := h.resolveWizardStackName(e, run); handled {
		return nil
	}
	defer h.releaseUnusedWizardAddress(e, run)
	if handled := h.assignWizardInstallZone(e, run); handled {
		return nil
	}
	if handled := h.assignWizardLocalChildZone(e, run); handled {
		return nil
	}
	projection, handled := h.projectFoundSpec(e, run)
	if handled {
		return nil
	}
	normalized, handled := h.normalizeFoundRequest(e, run)
	if handled {
		return nil
	}
	if run.request.Managed != nil {
		normalized.RunLifetime = run.request.Managed.RunLifetime
	}
	// Top-level stackkit keeps the provision payload on the StackKits
	// handoff shape. The Architecture v2 projection in StackSpecV2 is the
	// document the pinned CLI executes.
	normalized.UserConfig["stackkit"] = run.request.Intent.KitAssignment.KitSlug
	normalized.HomeAddressEmail = run.homeAddressEmail
	normalized.PendingHomeAddress = run.pendingHomeAddress
	if run.addressEnrollment != nil {
		normalized.UserConfig[meenrollment.ConfigKey] = run.addressEnrollment.Map()
	}
	if len(run.capacityFailures) > 0 {
		normalized.UserConfig["initial_capacity_failures"] = run.capacityFailures
		normalized.UserConfig["initial_requested_intent"] = run.request.Intent
	}
	if strings.TrimSpace(run.request.Intent.Server.ExistingServerID) != "" {
		return h.runWizardExistingServer(e, run, projection, normalized)
	}
	if homelabHandled := h.ensureWizardHomelab(e, run, run.request.Intent.Name); homelabHandled {
		return nil
	}
	normalized.HomelabID = run.homelab.ID
	normalized.StackSpecV2 = projection.Spec
	// Bind the package only after the pinned CLI produced the actual workload.
	// The preview uses the same release selection; disagreement fails closed.
	managed := run.request.Managed
	if managed != nil && managed.ProviderID == monthlyruntime.ProviderIONOS && managed.RuntimeOfferingID == "monthly-runtime-standard" && run.ionosMemoryEnabled && run.resumeStack == nil {
		workloads, _ := projection.Spec["workloads"].(map[string]any)
		photos, _ := workloads["photos"].(map[string]any)
		sku := "Basic Cube S"
		if photos != nil && photos["enabled"] != false && photos["alternative"] == "immich" {
			sku = "Memory Cube S"
		}
		intent := run.request.Intent
		fit := unifier.EvaluateServerFit(core.WizardRecommendationRequest{
			KitSlug:             intent.KitAssignment.KitSlug,
			DeploymentLane:      "saas",
			ProviderID:          managed.ProviderID,
			RuntimeOfferingID:   managed.RuntimeOfferingID,
			ServerFit:           &core.WizardServerFitRequest{ProviderID: managed.ProviderID, OfferingID: managed.RuntimeOfferingID, Source: "managed"},
			IONOSMemoryEnabled:  run.ionosMemoryEnabled,
			Goals:               intent.Goals,
			Services:            run.request.Services,
			UseCaseSettings:     intent.UseCaseSettings,
			UseCaseCapabilities: intent.UseCaseCapabilities,
		}, unifier.WizardRecommendationInventory{})
		if fit == nil || fit.Template != sku || fit.Status == unifier.FitStatusDoesNotFit {
			refusalClass := unifier.RefusalClassHardwareFit
			if fit != nil && fit.RefusalClass != "" {
				refusalClass = fit.RefusalClass
			}
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeValidation, "Selected workloads do not match an admitted server package", map[string]any{
				"reason_code":      "server_hardware_incompatible",
				"refusal_class":    refusalClass,
				"choices_retained": true,
				"requested_intent": intent,
				"retryable":        false,
				"server_fit":       fit,
			})
		}
		normalized.ProviderPackage = sku
	}

	if run.resumeStack != nil {
		// A persisted intent predates this attempt; preserve its exact choice
		// across flag changes. Missing historical bindings mean Basic.
		normalized.ProviderPackage, _ = run.resumeStack.Config["admitted_provider_package"].(string)
	}

	if normalized.ProviderPackage == "Memory Cube S" && !run.ionosMemoryEnabled {
		normalized.ProviderReplayOnly = true
	}
	if walletErr := h.crud.requireWalletForCreate(e, run.ownerID, normalized); walletErr != nil {
		return walletErr
	}

	// The wire-request hash keeps a byte-identical retry replayable: the
	// normalized request is mutated by owner-bootstrap resolution (fresh
	// generated recovery material) and would never hash stably.
	stack, err := h.crud.persistStackWithRequestHash(e, run.ownerID, run.tenantID, normalized, run.requestHash)
	if err != nil || stack == nil {
		return err
	}
	if stack.IdempotentReplay {
		existing, getErr := h.crud.stackStore.GetStack(e.Request.Context(), run.tenantID, stack.Id)
		if getErr != nil || existing == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The existing server selection is unavailable", nil)
		}
		normalized.ProviderPackage, _ = existing.Config["admitted_provider_package"].(string)
	}
	if normalized.ProviderPackage == "Memory Cube S" && !run.ionosMemoryEnabled {
		normalized.ProviderReplayOnly = true
	}
	if stack.Name != "" {
		// resolveWizardStackName pre-resolved collisions, so a persist-level
		// auto-rename only fires on a create/create race; adopt it for the
		// row-facing fields and accept the spec's contract id divergence for
		// that race (documented in the bead).
		normalized.Name = stack.Name
	}
	if intentErr := h.persistWizardHomelabIntent(e.Request.Context(), run, stack.Id, projection); intentErr != nil {
		return h.failWizardIntentProjection(e, run, stack.Id, projection, intentErr)
	}
	serverID, preparedLease, admissionHandled, admissionErr := h.crud.admitManagedCreate(e, run.ownerID, run.tenantID, stack, normalized)
	if admissionHandled || admissionErr != nil {
		h.crud.markStackProvisionStartFailed(e.Request.Context(), stack.Id, run.tenantID)
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, "managed_admission_failed")
		return admissionErr
	}
	var serverErr error
	if serverID == "" && wizardRunTransport(run.request) != specv2.TransportHypervisor {
		serverID, serverErr = h.crud.persistCreateServerIntent(e, run.ownerID, run.tenantID, stack, normalized, projection.NodeID)
	}
	if serverErr != nil {
		h.crud.markStackProvisionStartFailed(e.Request.Context(), stack.Id, run.tenantID)
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, "server_intent_failed")
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"Failed to persist server intent", map[string]any{
				creationStackIDField: stack.Id, creationOperationsURLField: homelabDashboardURL(),
			})
	}
	if bootstrapErr := h.crud.applyCreateOwnerBootstrap(e, run.ownerID, run.tenantID, stack, normalized); bootstrapErr != nil {
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, "owner_bootstrap_failed")
		return bootstrapErr
	}
	ownerSpecAccess, accessErr := h.crud.issueCreateOwnerSpecAccess(e, stack, run.ownerID, run.tenantID, normalized)
	if accessErr != nil {
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, "owner_spec_access_failed")
		return accessErr
	}

	jobSpec := createStackJobSpec(normalized)
	jobSpec[stackConfigKeySpecV2] = projection.Spec
	jobID, autoDeploy := "", false
	if wizardRunTransport(run.request) != specv2.TransportHypervisor {
		jobID, autoDeploy, handled = h.dispatchWizardProvision(e, run, stack, jobSpec, ownerSpecAccess, preparedLease)
		if handled {
			return nil
		}
	}
	return h.finishWizardFound(e, run, wizardFoundOutcome{
		stack:           stack,
		name:            normalized.Name,
		serverID:        serverID,
		jobID:           jobID,
		autoDeploy:      autoDeploy,
		projection:      projection,
		ownerSpecAccess: ownerSpecAccess,
	})
}

// resolveWizardStackName pre-resolves duplicate-name collisions BEFORE the
// projection so the spec's contract id and the stack row share one name (a
// persist-level auto-rename would otherwise diverge them). Resume runs pin
// the name to the already-persisted keyed stack instead.
func (h wizardRunHandlers) resolveWizardStackName(e *httpx.Event, run *wizardRunState) bool {
	if run.resumeStack != nil {
		run.request.Intent.Name = run.resumeStack.Name
		return false
	}
	ctx := e.Request.Context()
	base := strings.TrimSpace(run.request.Intent.Name)
	for attempt := 0; attempt < maxStackNameAutoFixAttempts; attempt++ {
		candidate := stackNameCandidate(base, attempt)
		_, err := h.crud.stackStore.GetActiveStackByName(ctx, run.tenantID, run.ownerID, candidate)
		if err == nil {
			continue
		}
		if !errorsIsNotFound(err) {
			_ = httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
				"Failed to resolve the deployment name", nil)
			return true
		}
		run.request.Intent.Name = candidate
		return false
	}
	run.request.Intent.Name = uniqueStackNameFallback(base)
	return false
}

func errorsIsNotFound(err error) bool {
	return errors.Is(err, controlplane.ErrNotFound)
}

// wizardFoundOutcome bundles the persisted/dispatched facts of a found run so
// finishWizardFound stays below the package's 4-argument threshold.
type wizardFoundOutcome struct {
	stack           *persistedStack
	name            string
	serverID        string
	cloudServerID   string
	jobID           string
	autoDeploy      bool
	projection      *specv2.Projection
	ownerSpecAccess ownerSpecBootstrapAccess
}

// finishWizardFound mints the pairing handoff (self-host transports),
// persists the homelab intent, records the ledger entry, and writes the 202.
func (h wizardRunHandlers) finishWizardFound(e *httpx.Event, run *wizardRunState, outcome wizardFoundOutcome) error {
	pairingJobID := ""
	operationID := ""
	var appliance *jobs.CustomerGuestBinding
	if wizardRunTransport(run.request) != specv2.TransportKombifyCloud && strings.TrimSpace(run.request.Intent.Server.ExistingServerID) == "" {
		if wizardRunTransport(run.request) == specv2.TransportConnectRemote {
			if err := h.persistWizardRemoteConnectionBinding(e.Request.Context(), run, outcome.stack.Id); err != nil {
				h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{
					StackID: outcome.stack.Id, NodeID: outcome.projection.NodeID, JobID: outcome.jobID,
				}, "remote_connection_persist_failed")
				return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
					"Could not persist the remote SSH connection", wizardRunDetails(
						"wizard_remote_connection_persist_failed", true,
						"Connection not saved",
						err.Error(),
					))
			}
		}
		minted, pairingHandled := h.mintWizardPairing(e, run, &controlplane.Stack{ID: outcome.stack.Id, TenantID: run.tenantID}, outcome.stack.Name, outcome.projection)
		if pairingHandled {
			h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{
				StackID: outcome.stack.Id, NodeID: outcome.projection.NodeID, JobID: outcome.jobID,
			}, "pairing_mint_failed")
			return nil
		}
		pairingJobID = minted.JobID
		if wizardRunTransport(run.request) == specv2.TransportConnectRemote {
			h.startWizardRemoteEnrollment(e, run, outcome.stack.Id, minted, outcome.serverID)
		}
		if wizardRunTransport(run.request) == specv2.TransportHypervisor {
			guest, failed := h.provisionWizardGuest(e, run, outcome.projection, outcome.stack.Id, minted, outcome.ownerSpecAccess)
			if failed {
				return nil
			}
			outcome.jobID = guest.JobID
			outcome.serverID = guest.ServerID
			operationID = guest.OperationID
			appliance = guest.Appliance
		}
	}

	data := map[string]any{
		"run_kind":                 run.effectiveKind,
		"requested_run_kind":       run.request.Intent.RunKind,
		"coerced":                  run.coerced(),
		"homelab_id":               run.homelab.ID,
		"kit_assignment_mode":      wizardRunKindFound,
		"kit_slug":                 run.request.Intent.KitAssignment.KitSlug,
		creationStackIDField:       outcome.stack.Id,
		"server_id":                outcome.serverID,
		"node_id":                  outcome.projection.NodeID,
		creationNameField:          outcome.name,
		creationJobIDField:         outcome.jobID,
		wizardRunStateField:        wizardRunStateProvisioning,
		"auto_deploy":              outcome.autoDeploy,
		creationOperationsURLField: homelabDashboardURL(),
	}
	if specv2.IsLocalChildBasement(outcome.projection.Spec) {
		data["auto_deploy"] = false
		data["identity_join_required"] = true
		data["child_zone"] = specv2.StackDomainBase(outcome.projection.Spec)
	}
	if pairingJobID != "" {
		data["pairing_job_id"] = pairingJobID
	}
	if strings.TrimSpace(outcome.cloudServerID) != "" {
		data["cloud_server_id"] = strings.TrimSpace(outcome.cloudServerID)
	}
	if wizardRunTransport(run.request) == specv2.TransportConnectRemote {
		if plannedID := strings.TrimSpace(outcome.serverID); plannedID != "" {
			data[wizardRunPlannedServerID] = plannedID
		}
	}
	if operationID != "" {
		data["operation_id"] = operationID
	}
	if appliance != nil {
		data["appliance"] = appliance
	}
	if outcome.stack.IdempotentReplay {
		data["idempotent_replay"] = true
	}
	addWizardProjectionFields(data, outcome.projection, h.cfg.ReleaseVersion)

	if err := h.recordWizardRun(e.Request.Context(), run, controlplane.WizardRun{
		StackID: outcome.stack.Id, NodeID: outcome.projection.NodeID, JobID: outcome.jobID, PairingJobID: pairingJobID,
	}, data); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wizard outcome could not be recorded; retry with the same Idempotency-Key", nil)
	}

	response := map[string]any{"run_id": run.runID}
	for key, value := range data {
		response[key] = value
	}
	return httpx.Success(e, http.StatusAccepted, addOwnerSpecResponseFields(e.Request.Context(), response, outcome.ownerSpecAccess))
}
