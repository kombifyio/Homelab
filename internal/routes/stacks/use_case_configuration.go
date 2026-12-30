package stacks

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const useCaseConfigurationCheckpointKey = "configuration_checkpoint"

type useCaseChangeCheckpoint struct {
	Removal          *jobs.WizardUseCaseRemovalBinding `json:"removal,omitempty"`
	BaseDigest       string                            `json:"base_digest"`
	CandidateSpec    map[string]any                    `json:"candidate_spec"`
	PreviousSpecHash string                            `json:"previous_spec_hash"`
	SpecHash         string                            `json:"spec_hash"`
	WorkloadRef      string                            `json:"workload_ref"`
	Requests         []jobs.StackKitLifecycleRequest   `json:"requests"`
	// Modern is the one Modern rollout a change of a Modern Homelab runs as,
	// instead of Requests.
	Modern *jobs.ModernChange `json:"modern,omitempty"`
}

func (h wizardRunHandlers) getUseCaseConfiguration(e *httpx.Event) error {
	stack, err := h.crud.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	spec, ok := stack.Config[stackConfigKeySpecV2].(map[string]any)
	if !ok || specv2.RequireCanonicalV2(spec) != nil {
		return configurationError(e, http.StatusConflict, "configuration_requires_native_spec", "This stack has no canonical native configuration")
	}
	catalog, err := jobs.UseCaseCatalogForStack(e.Request.Context(), stack.TenantID, stack.ID)
	if err != nil {
		return configurationError(e, http.StatusServiceUnavailable, "configuration_catalog_unavailable", "The release configuration catalog is unavailable")
	}
	reason := ""
	if stack.Status != "running" {
		reason = "configuration_busy"
	}
	view := configurationView(catalog, stack.ID, spec, reason)
	var selected string
	var selectedModule string
	for _, group := range view.UseCases {
		for _, workload := range group.Workloads {
			if workload.Eligible || catalog.RetainedRemovalCandidates && workload.RemovalEligible {
				selected = workload.WorkloadRef
				selectedModule = workload.ModuleRef
				break
			}
		}
		if selected != "" {
			break
		}
	}
	if selected == "" {
		return httpx.Success(e, http.StatusOK, view)
	}
	// What is installed is known from the stored spec alone. The native read
	// only adds the current spec hash a change must name, so when it is not
	// available (a new home whose server has not reported yet, no connected
	// runtime) the installed use cases are still answered, none of them open
	// for a change, instead of the whole read answering 503.
	if h.crud.orch == nil {
		return httpx.Success(e, http.StatusOK, configurationView(catalog, stack.ID, spec, "configuration_native_inspection_unavailable"))
	}
	evidence, err := h.crud.orch.InspectUseCaseConfiguration(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID, stack.ID, selected, selectedModule)
	if err != nil {
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return refusal
		}
		if errors.Is(err, jobs.ErrStackKitsUpgradeUnfinished) {
			view = configurationView(catalog, stack.ID, spec, "configuration_busy")
			return httpx.Success(e, http.StatusOK, view)
		}
		logger.Default().Warn("configuration_native_inspect_failed", "stack_id", stack.ID, "workload", selected, "error", err)
		reason := "configuration_native_inspection_unavailable"
		if errors.Is(err, orchestrator.ErrStackKitLifecycleUnavailable) {
			reason = "configuration_runtime_unavailable"
		}
		return httpx.Success(e, http.StatusOK, configurationView(catalog, stack.ID, spec, reason))
	}
	if !sameConfigurationRelease(catalog.Release.Version, evidence.ReleaseVersion) {
		view = configurationView(catalog, stack.ID, evidence.PreviousSpec, "configuration_catalog_release_mismatch")
		return httpx.Success(e, http.StatusOK, view)
	}
	if !specv2.MatchesServer(spec, evidence.PreviousSpec) {
		reason = "configuration_desired_runtime_mismatch"
	}
	view = configurationView(catalog, stack.ID, evidence.PreviousSpec, reason)
	view.ExpectedSpecHash = evidence.PreviousSpecHash
	return httpx.Success(e, http.StatusOK, view)
}

func (h wizardRunHandlers) configureUseCase(e *httpx.Event) error {
	stack, err := h.crud.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	configuration, ownerApproved, err := readUseCaseConfigurationRequest(e)
	if err != nil {
		return httpx.BadRequest(e, err.Error())
	}
	if len(e.Request.Header.Values("Idempotency-Key")) != 1 {
		return httpx.BadRequest(e, "Exactly one Idempotency-Key is required")
	}
	key := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		return httpx.BadRequest(e, "A bounded Idempotency-Key is required")
	}
	if h.wizardRuns == nil || h.crud.orch == nil {
		return configurationError(e, http.StatusServiceUnavailable, "configuration_dispatch_unavailable", "Configuration dispatch is unavailable")
	}
	raw, _ := json.Marshal(struct {
		Operation, StackID string
		Configuration      stackkitcommand.UseCaseConfiguration
	}{"use_case_configure", stack.ID, configuration})
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	// Existing ledger authority wins before inspecting mutable desired state.
	prior, err := h.wizardRuns.GetWizardRunByKey(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID, key)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return configurationError(e, http.StatusServiceUnavailable, "configuration_ledger_unavailable", "The original configuration acceptance is unavailable")
	}
	if prior != nil {
		if prior.RequestSHA256 != digest || prior.StackID != stack.ID {
			return configurationError(e, http.StatusConflict, "configuration_request_conflict", "This Idempotency-Key identifies another request")
		}
		if prior.Status == "completed" {
			response := cloneConfigurationResult(prior.Result)
			response["run_id"] = prior.ID
			response["idempotent_replay"] = true
			return httpx.Success(e, http.StatusAccepted, response)
		}
	}
	spec, ok := stack.Config[stackConfigKeySpecV2].(map[string]any)
	if !ok || specv2.RequireCanonicalV2(spec) != nil {
		return configurationError(e, http.StatusConflict, "configuration_requires_native_spec", "This stack has no canonical native configuration")
	}
	if locked, err := h.crud.lockedStackServices(e, stack.TenantID, stack.ID, jobs.StackKitLifecycleAdvancedChangeSet); err != nil {
		return err
	} else if len(locked) > 0 {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Stack contains locked services", map[string]any{"reason_code": "service_locked", "locked_service_ids": locked})
	}
	if err := h.crud.refuseDuringServerMaintenance(e, stack.TenantID, stack.ID, ""); err != nil {
		return err
	}
	if refusal := tenantguard.ExecutionRefusal(controlplane.RequireNoOpenChange(stack.Config)); refusal != nil {
		return refusal
	}
	if prior != nil {
		checkpoint, checkpointErr := loadUseCaseConfigurationCheckpoint(*prior, configuration.WorkloadSlug)
		if checkpointErr != nil {
			return configurationError(e, http.StatusConflict, "configuration_checkpoint_invalid", "The original configuration acceptance could not be recovered")
		}
		if checkpoint != nil {
			return h.dispatchUseCaseChange(e, stack, spec, *prior, checkpoint)
		}
	}
	if refusal := tenantguard.RequireChangePlan(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID); refusal != nil {
		return refusal
	}
	if refused, err := h.refuseUnfinishedModernChange(e, stack); refused {
		return err
	}
	if stack.Status != "running" {
		return configurationError(e, http.StatusConflict, "configuration_busy", "The stack is not ready for configuration")
	}
	catalog, err := jobs.UseCaseCatalogForStack(e.Request.Context(), stack.TenantID, stack.ID)
	if err != nil {
		return configurationError(e, http.StatusServiceUnavailable, "configuration_catalog_unavailable", "The release configuration catalog is unavailable")
	}
	selection, found := configurationSelection(configurationView(catalog, stack.ID, spec, ""), configuration.WorkloadSlug)
	if !found {
		return httpx.BadRequest(e, "Select an installed native catalog workload")
	}
	if err := validateCatalogConfiguration(configuration, selection); err != nil {
		var refusal configurationSettingRefusal
		if errors.As(err, &refusal) {
			return httpx.BadRequest(e, refusal.Error(), map[string]any{"reason_code": "configuration_setting_invalid", "setting": refusal.key})
		}
		return httpx.BadRequest(e, err.Error())
	}
	if field, opens := opensSetting(configuration, selection); opens && !ownerApproved {
		return httpx.BadRequest(e, fmt.Sprintf("The setting %q opens %s beyond its safe default. Ask the owner, then send the change again with owner_approved.", field.Key, selection.Alternative),
			map[string]any{"reason_code": "owner_approval_required", "setting": field.Key, "widens": field.Widens})
	}
	// Only the released catalog supplies this transport binding; it is not a
	// client-editable field and does not change the original request digest.
	configuration.ModuleRef = selection.ModuleRef
	run := controlplane.WizardRun{ID: uuid.NewString(), TenantID: stack.TenantID, OwnerSubjectID: stack.OwnerSubjectID, IdempotencyKey: key, RequestSHA256: digest, RunKind: "expansion", RequestedRunKind: "expansion", StackID: stack.ID, Status: "failed", ErrorReason: controlplane.WizardIntentProjectionPending, Intent: map[string]any{"operation": "use_case_configure", "workload_ref": configuration.WorkloadSlug}, Result: map[string]any{}}
	stored, err := h.wizardRuns.ReserveWizardRun(e.Request.Context(), run)
	if err != nil {
		if errors.Is(err, controlplane.ErrConflict) {
			return configurationError(e, http.StatusConflict, "configuration_request_conflict", "This Idempotency-Key identifies another request")
		}
		return configurationError(e, http.StatusServiceUnavailable, "configuration_ledger_unavailable", "The configuration acceptance could not be reserved")
	}
	run = *stored
	if run.Status == "completed" {
		response := cloneConfigurationResult(run.Result)
		response["run_id"] = run.ID
		response["idempotent_replay"] = true
		return httpx.Success(e, http.StatusAccepted, response)
	}
	checkpoint, err := loadUseCaseConfigurationCheckpoint(run, configuration.WorkloadSlug)
	if err != nil {
		return configurationError(e, http.StatusConflict, "configuration_checkpoint_invalid", "The original configuration acceptance could not be recovered")
	}
	if checkpoint == nil {
		evidence, err := h.crud.orch.AuthorUseCaseConfiguration(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID, stack.ID, configuration)
		if err != nil {
			if errors.Is(err, jobs.ErrUseCaseConfigurationBaselineChanged) {
				return configurationError(e, http.StatusConflict, "configuration_baseline_changed", "The installed configuration changed; review it again")
			}
			return nativeConfigurationFailure(e, stack.ID, configuration.WorkloadSlug, "author", err, "configuration_authoring_unavailable", "The pinned native compiler could not author this configuration")
		}
		if !sameConfigurationRelease(catalog.Release.Version, evidence.ReleaseVersion) {
			return configurationError(e, http.StatusServiceUnavailable, "configuration_catalog_release_mismatch", "Configuration descriptors do not match the pinned compiler")
		}
		if !specv2.MatchesServer(spec, evidence.PreviousSpec) {
			return configurationError(e, http.StatusConflict, "configuration_desired_runtime_mismatch", "The desired setup differs from the installed native baseline")
		}
		if err := stackkitcommand.ValidateUseCaseConfigurationModule(evidence, selection.ModuleRef); err != nil {
			return configurationError(e, http.StatusConflict, "configuration_candidate_scope_invalid", "The compiler candidate changed unrelated module intent")
		}
		modern, err := h.crud.orch.IsModernStack(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID, stack.ID)
		if err != nil {
			return configurationError(e, http.StatusServiceUnavailable, "configuration_dispatch_unavailable", "The configuration could not be prepared")
		}
		if modern {
			// A Modern Homelab runs the change as one Modern rollout.
			checkpoint = &useCaseChangeCheckpoint{BaseDigest: wizardExtendSpecDigest(spec), CandidateSpec: evidence.CandidateSpec, PreviousSpecHash: evidence.PreviousSpecHash, SpecHash: evidence.SpecHash, WorkloadRef: configuration.WorkloadSlug,
				Modern: &jobs.ModernChange{RunID: run.ID, RequestDigest: digest, Operation: "use_case_configure", CandidateDigest: wizardExtendSpecDigest(evidence.CandidateSpec)}}
		} else {
			requests, err := h.crud.orch.PrepareWizardExtend(wikiInstallContext(e, stack.OwnerSubjectID, stack.TenantID), stack.TenantID, stack.OwnerSubjectID, stack.ID, run.ID, digest, evidence.PreviousSpec, evidence.CandidateSpec)
			if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
				return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Managed Wiki installation is not enabled", map[string]any{"reason_code": "managed_wiki_install_disabled", "retryable": false})
			}
			if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
				return refusal
			}
			if err != nil || len(requests) == 0 {
				return configurationError(e, http.StatusServiceUnavailable, "configuration_dispatch_unavailable", "The Advanced configuration operation could not be prepared")
			}
			for i := range requests {
				requests[i].WizardExtend.Configuration = &jobs.WizardUseCaseConfigurationBinding{WorkloadRef: configuration.WorkloadSlug, PreviousSpecHash: evidence.PreviousSpecHash, SpecHash: evidence.SpecHash}
			}
			checkpoint = &useCaseChangeCheckpoint{BaseDigest: wizardExtendSpecDigest(spec), CandidateSpec: evidence.CandidateSpec, PreviousSpecHash: evidence.PreviousSpecHash, SpecHash: evidence.SpecHash, WorkloadRef: configuration.WorkloadSlug, Requests: requests}
		}
		checkpointJSON, _ := json.Marshal(checkpoint)
		var value map[string]any
		_ = json.Unmarshal(checkpointJSON, &value)
		run.Result = map[string]any{useCaseConfigurationCheckpointKey: value}
		saved, err := h.wizardRuns.UpsertWizardRun(e.Request.Context(), run)
		if err != nil {
			return configurationError(e, http.StatusServiceUnavailable, "configuration_checkpoint_unavailable", "The accepted configuration could not be recorded; retry with the same Idempotency-Key")
		}
		run = *saved
	}
	return h.dispatchUseCaseChange(e, stack, spec, run, checkpoint)
}

// readUseCaseConfigurationRequest also returns whether the caller says that the
// owner approved the change.
func readUseCaseConfigurationRequest(e *httpx.Event) (stackkitcommand.UseCaseConfiguration, bool, error) {
	var body struct {
		ExpectedSpecHash   string                     `json:"expected_spec_hash"`
		ComputeProfile     string                     `json:"compute_profile,omitempty"`
		StorageProfile     string                     `json:"storage_profile,omitempty"`
		AcceleratorProfile string                     `json:"accelerator_profile,omitempty"`
		Settings           map[string]json.RawMessage `json:"settings,omitempty"`
		SecretRefs         map[string]string          `json:"secret_refs,omitempty"`
		OwnerApproved      bool                       `json:"owner_approved,omitempty"`
	}
	raw, err := io.ReadAll(io.LimitReader(e.Request.Body, stackkitcommand.MaxUseCaseConfigurationBytes+1))
	if err != nil || len(raw) > stackkitcommand.MaxUseCaseConfigurationBytes {
		return stackkitcommand.UseCaseConfiguration{}, false, fmt.Errorf("configuration body is not bounded")
	}
	if err := decodeStrictJSONBody(bytes.NewReader(raw), &body); err != nil {
		return stackkitcommand.UseCaseConfiguration{}, false, fmt.Errorf("invalid configuration body")
	}
	c := stackkitcommand.UseCaseConfiguration{WorkloadSlug: e.Request.PathValue("workload"), ExpectedSpecHash: body.ExpectedSpecHash, ComputeProfile: body.ComputeProfile, StorageProfile: body.StorageProfile, AcceleratorProfile: body.AcceleratorProfile, Settings: body.Settings, SecretRefs: body.SecretRefs}
	encoded, _ := json.Marshal(c)
	c, err = stackkitcommand.DecodeUseCaseConfiguration(encoded)
	if err != nil {
		return c, false, err
	}
	if c.ExpectedSpecHash == "" || c.ReadOnly() {
		return c, false, fmt.Errorf("configuration requires the native expected spec hash and a selected change")
	}
	return c, body.OwnerApproved, nil
}
func sameConfigurationRelease(catalog, pin string) bool {
	return strings.TrimPrefix(catalog, "v") == strings.TrimPrefix(pin, "v")
}

// nativeConfigurationFailure logs the cause a node-side configuration read or
// authoring returned and answers with its typed class. A missing connected
// runtime binding is named; any other cause keeps the generic reason, and the
// raw error stays in the server log, never in the response.
func nativeConfigurationFailure(e *httpx.Event, stackID, workload, stage string, err error, reason, message string) error {
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	logger.Default().Warn("configuration_native_"+stage+"_failed", "stack_id", stackID, "workload", workload, "error", err)
	if errors.Is(err, orchestrator.ErrStackKitLifecycleUnavailable) {
		return configurationError(e, http.StatusServiceUnavailable, "configuration_runtime_unavailable", "No connected runtime of this stack serves the node of the selected application")
	}
	return configurationError(e, http.StatusServiceUnavailable, reason, message)
}

// refuseUnfinishedModernChange answers 409 when the last change of a Modern
// Homelab failed and its retry has not finished it yet; nil otherwise. Other
// kits and a Modern Homelab whose first setup failed are not affected.
func (h wizardRunHandlers) refuseUnfinishedModernChange(e *httpx.Event, stack *controlplane.Stack) (bool, error) {
	// Also on a running stack: a StackKits update may mark it running again
	// while the change is still unfinished.
	if h.crud.orch == nil || stack == nil {
		return false, nil
	}
	unfinished, err := h.crud.orch.ModernChangeUnfinished(e.Request.Context(), stack.TenantID, stack.OwnerSubjectID, stack.ID)
	if err != nil {
		return true, configurationError(e, http.StatusServiceUnavailable, "modern_change_state_unavailable", "The state of the last change could not be read")
	}
	if !unfinished {
		return false, nil
	}
	return true, configurationError(e, http.StatusConflict, modernChangeUnfinishedReason, modernChangeUnfinishedMessage)
}

const (
	modernChangeUnfinishedReason  = "modern_change_unfinished"
	modernChangeUnfinishedMessage = "The last change of this homelab must be finished first. Retry it, then make this change."
)

func configurationError(e *httpx.Event, status int, reason, message string) error {
	code := ksapi.ErrCodeUnavailable
	if status == http.StatusConflict {
		code = ksapi.ErrCodeConflict
	}
	return httpx.Error(e, status, code, message, map[string]any{"reason_code": reason})
}
func cloneConfigurationResult(source map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range source {
		out[key] = value
	}
	return out
}
