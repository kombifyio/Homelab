package stacks

import (
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/specv2"
	"net/http"
	"strings"
)

// WizardExtendPreviewSeed reads only the caller's deployment. A supplied
// preview base may describe that kit, but cannot select a different deployment
// or supply a missing deployment identity.
func WizardExtendPreviewSeed(e *httpx.Event, store StackReader, seeds specv2.SeedSource, intent specv2.WizardIntent, supplied map[string]any) (map[string]any, error) {
	stack, err := findOwnedStack(e, store, intent.KitAssignment.KitDeploymentID)
	if err != nil {
		return nil, err
	}
	stored, _ := stack.Config[stackConfigKeySpecV2].(map[string]any)
	if len(supplied) == 0 && specv2.RequireCanonicalV2(stored) == nil {
		return stored, nil
	}
	legacy := stackSpecMapFromValueOrEmpty(stack.Config["user_config"])
	kit := wizardDeploymentKit(stack, stored)
	if kit == "" {
		kit = wizardLegacyMigrationTarget("", stack.Config, legacy)
	}
	if kit == "" {
		kit = wizardLegacyMigrationTarget(fieldString(stack.Config, "stackkit_foundation"), stack.Config, stack.Config)
	}
	if !specv2.IsKnownKitSlug(kit) {
		return nil, httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, "This deployment has no known kit to extend", map[string]any{"reason_code": "wizard_extend_requires_v2"})
	}
	if len(supplied) > 0 {
		if specv2.RequireCanonicalV2(supplied) != nil || wizardDeploymentKit(stack, supplied) != kit {
			return nil, httpx.NewBadRequestError("Invalid base StackSpec for this deployment", nil)
		}
		// A caller-supplied base is not proof of a previously admitted Wiki.
		if err := preserveExistingWikiOnly(supplied, stored); err != nil {
			return nil, httpx.NewBadRequestError("Invalid managed Wiki in base StackSpec", nil)
		}
		return supplied, nil
	}
	return materializeWizardSeed(seeds, stack.Name, kit, intent.Access.Mode, wizardLegacyDomainBase(stored, legacy, stack.Config))
}

func materializeWizardSeed(seeds specv2.SeedSource, name, targetKit, access, domain string) (map[string]any, error) {
	if seeds == nil {
		return nil, httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Kit seed templates are not configured", wizardRunDetails(
				"wizard_seed_templates_unavailable", true,
				"Server missing seed templates",
				"The server has no HOMELAB_STACKKIT_SPEC_TEMPLATES configured; wizard runs cannot project a kit spec.",
			))
	}
	seed, seedErr := seeds.Seed(targetKit)
	if seedErr != nil {
		return nil, httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Kit seed unavailable", wizardRunDetails(
				"wizard_seed_unavailable", true,
				"Kit seed unavailable",
				"The requested kit's seed template could not be read: "+seedErr.Error(),
			))
	}
	base := cloneMapForMutation(seed)
	if specv2.RequireCanonicalV2(base) != nil {
		return nil, wizardJoinRequiresV2(targetKit)
	}
	metadata := map[string]any{}
	if existing, ok := base["metadata"].(map[string]any); ok {
		metadata = cloneMapForMutation(existing)
	}
	if name := strings.TrimSpace(name); name != "" {
		metadata["name"] = name
	}
	base["metadata"] = metadata
	// The seed carries the release's template address, never this homelab's:
	// keep the address the legacy stack already owns.
	if err := specv2.ApplySeedDeploymentDomain(base, targetKit, domain,
		(specv2.AccessIntent{Mode: access}).IsLocalOnly()); err != nil {
		return nil, httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict,
			"The homelab has no usable domain", wizardRunDetails(
				"wizard_join_domain_unresolved", false,
				"This homelab has no usable domain",
				"The deployment needs a usable address: "+err.Error(),
			))
	}
	return base, nil
}

// wizardLegacyDomainBase reads the address a legacy stack already owns, in the
// order the rollout handoff reads it (pkg/jobs stackSpecDomainBase).
func wizardLegacyDomainBase(documents ...map[string]any) string {
	for _, document := range documents {
		network, _ := document["network"].(map[string]any)
		domain, _ := network["domain"].(map[string]any)
		metadata, _ := document["metadata"].(map[string]any)
		for _, candidate := range []any{document["domain"], network["domain"], domain["base"], metadata["domain"]} {
			if value, ok := candidate.(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

func stackSpecMapFromValueOrEmpty(value any) map[string]any {
	if spec, ok := stackSpecMapFromValue(value); ok {
		return spec
	}
	return map[string]any{}
}

func wizardLegacyMigrationTarget(explicit string, config, legacy map[string]any) string {
	for _, candidate := range []string{
		explicit,
		fieldString(config, "stackkit_catalog_ref"),
		fieldString(legacy, "stackkit"),
		fieldString(legacy, "kit"),
	} {
		candidate = normalizeRuntimeStackKitRef(candidate, "")
		if specv2.IsKnownKitSlug(candidate) {
			return candidate
		}
	}
	return ""
}

func wizardJoinRequiresV2(targetKit string) error {
	details := wizardRunDetails(
		"wizard_join_requires_v2", false,
		"This homelab is not Architecture v2",
		"Add-server only joins a native Architecture v2 kit deployment. Found a new kit for this server instead of migrating a v1 stack-spec.",
	)
	if targetKit != "" {
		details["target_kit"] = targetKit
	}
	return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict,
		"Join requires an Architecture v2 StackSpec", details)
}

func (h wizardRunHandlers) runWizardManagedJoin(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, projection *specv2.Projection, persisted bool) error {
	managed := run.request.Managed
	result, expansionErr := h.cfg.ManagedExpansion.Execute(e, WizardManagedRuntimeExpansionRequest{
		StackID:           stack.ID,
		IdempotencyKey:    run.key,
		RuntimeSlotKey:    projection.NodeID,
		NodeRole:          wizardManagedNodeRole(run.request),
		RuntimeOfferingID: managed.RuntimeOfferingID,
		ProviderID:        managed.ProviderID,
		ProviderRegion:    managed.ProviderRegion,
		IONOSDatacenter:   managed.IONOSDatacenter,
		StackKit:          wizardRunKitSlug(run.request, projection),
		Services:          append([]string(nil), run.request.Services...),
	})
	if expansionErr != nil || result == nil || strings.TrimSpace(result.JobID) == "" {
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{
			StackID: stack.ID, NodeID: projection.NodeID,
		}, "managed_expansion_failed")
		if expansionErr != nil {
			return expansionErr
		}
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Managed runtime expansion returned no durable job", wizardRunDetails(
				"wizard_managed_expansion_unavailable", true,
				"Managed expansion unavailable",
				"Retry with the same Idempotency-Key; the persisted Node projection will be reused.",
			))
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
		wizardRunStateField:        wizardRunStateProvisioning,
		creationJobIDField:         result.JobID,
		"runtime_slot_key":         result.RuntimeSlotKey,
		"runtime_slot_id":          result.RuntimeSlotID,
		"lease_id":                 result.LeaseID,
		"runtime_server_id":        result.RuntimeServerID,
		"resource_generation_id":   result.ResourceGenerationID,
		"operation_id":             result.OperationID,
		"provider_id":              result.ProviderID,
		"provider_region":          result.ProviderRegion,
		"ionos_datacenter":         result.IONOSDatacenter,
		"runtime_offering_id":      result.RuntimeOfferingID,
		"enrollment_status":        result.EnrollmentStatus,
		"runtime_phase":            result.RuntimePhase,
		creationMessageField:       result.Message,
		wizardRunExistingServerIDs: append([]string(nil), run.existingServerIDs...),
		creationOperationsURLField: homelabDashboardURL(),
	}
	if persisted || result.IdempotentReplay {
		data["idempotent_replay"] = true
	}
	if len(result.Warnings) > 0 {
		data["warnings"] = append([]string(nil), result.Warnings...)
	}
	addWizardProjectionFields(data, projection, h.cfg.ReleaseVersion)

	if err := h.recordWizardRun(e.Request.Context(), run, controlplane.WizardRun{
		StackID: stack.ID, NodeID: projection.NodeID, JobID: result.JobID,
	}, data); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Wizard outcome could not be recorded; retry with the same Idempotency-Key", nil)
	}

	response := map[string]any{"run_id": run.runID}
	for key, value := range data {
		response[key] = value
	}
	return httpx.Success(e, http.StatusAccepted, response)
}

func wizardManagedNodeRole(request wizardRunRequest) string {
	for _, role := range request.Intent.Server.Roles {
		if role = strings.TrimSpace(role); role != "" {
			return role
		}
	}
	return "worker"
}
