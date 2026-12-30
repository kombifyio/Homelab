package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/specv2"
)

var oneLinerSimulationPreviewTimeout = 5 * time.Second

const autoDeployGuardWaitStartedAtField = "auto_deploy_guard_wait_started_at"

func isInstallCommandSpec(spec *core.KombinationSpec) bool {
	if spec == nil {
		return false
	}
	return strings.TrimSpace(spec.Metadata[metadataKeyServerProvisionMode]) == serverProvisionModeInstall ||
		strings.TrimSpace(spec.Metadata[metadataKeyServerConnectionMode]) == "agent-oneliner" ||
		strings.EqualFold(strings.TrimSpace(spec.Metadata["server_install_command_required"]), "true")
}

func provisionRunOneLinerSimulationPreview(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, spec *core.KombinationSpec, persisted *provisionArtifacts) error {
	job.setStep(StepSimulationGate)
	q.UpdateProgress(job.ID, 82, "Preparing temporary Simulate demo preview...")
	provisionReleaseOneLinerInstallCommand(job)
	if cfg == nil || cfg.RuntimeActions.SimulationGate == nil {
		recordOneLinerSimulationPreviewUnavailable(job, "not_configured", "Simulate preview is not configured. Configure HOMELAB_SIMULATE_ACTIONS_URL or HOMELAB_KOMBISIM_URL and SERVICE_AUTH_ED25519_PRIVATE_KEY to show the one-hour demo preview.")
		return nil
	}

	req := RuntimeActionRequest{
		Action:        runtimeaction.ActionSimulateUpdate,
		StackID:       job.TargetID,
		StackName:     spec.Name,
		StackKit:      spec.Kit,
		TenantID:      managedRuntimeTenantID(job, spec),
		OwnerID:       managedRuntimeOwnerID(job, spec),
		StackSpecPath: strings.TrimSpace(persisted.stackSpecPath),
		UnifiedPath:   strings.TrimSpace(persisted.intentPath),
		PreviewPolicy: &PreviewPolicy{
			Required:          false,
			Runtime:           "provider-backed",
			Audience:          "owner",
			Visibility:        "private",
			TTLSeconds:        3600,
			PublicBetaPreview: true,
		},
	}
	actionCtx := provisionSimulationPreviewContext(ctx, job, spec)
	previewCtx, cancel := context.WithTimeout(actionCtx, oneLinerSimulationPreviewTimeout)
	defer cancel()
	result, err := runRuntimeAction(previewCtx, cfg.RuntimeActions.SimulationGate, req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(previewCtx.Err(), context.DeadlineExceeded) {
			recordOneLinerSimulationPreviewUnavailable(job, "timeout", "The temporary Simulate preview did not finish within 5 seconds. The install command is still ready to use.")
			return nil
		}
		recordOneLinerSimulationPreviewUnavailable(job, "failed", fmt.Sprintf("Could not create the temporary Simulate preview: %v", err))
		return nil
	}
	proof := runtimeActionProof(runtimeActionSimulateUpdate, result, string(runtimeaction.StatusReady))
	status := runtimeActionProofStatus(proof)
	if !runtimeActionStatusAllowed(status, "passed", string(runtimeaction.StatusReady), string(runtimeaction.StatusVerified)) {
		recordOneLinerSimulationPreviewProof(job, proof, status)
		job.mutateResult(func(result map[string]interface{}) {
			result["simulation_preview_error"] = fmt.Sprintf("Simulate preview returned status %q.", status)
		})
		return nil
	}
	recordOneLinerSimulationPreviewProof(job, proof, status)
	return nil
}

func provisionReleaseOneLinerInstallCommand(job *Job) {
	job.mutateResult(func(result map[string]interface{}) {
		result["server_install_command_released"] = true
		result["install_command_release_state"] = "released"
		result["simulation_preview_ttl_seconds"] = 3600
	})
}

func recordOneLinerSimulationPreviewUnavailable(job *Job, status, message string) {
	provisionReleaseOneLinerInstallCommand(job)
	job.mutateResult(func(result map[string]interface{}) {
		result["simulation_preview_status"] = status
		result["simulation_preview_error"] = message
	})
}

func recordOneLinerSimulationPreviewProof(job *Job, proof map[string]interface{}, status string) {
	provisionReleaseOneLinerInstallCommand(job)
	job.mutateResult(func(result map[string]interface{}) {
		runtimeProof, _ := result["runtime_proof"].(map[string]interface{})
		if runtimeProof == nil {
			runtimeProof = map[string]interface{}{}
			result["runtime_proof"] = runtimeProof
		}
		runtimeProof["simulation"] = proof
		result["simulation_preview_status"] = status
		copyRuntimeActionString(result, proof, "simulation_id", "simulation_preview_id")
		copyRuntimeActionString(result, proof, "deployment_id", "simulation_preview_deployment_id")
		copyRuntimeActionString(result, proof, "preview_url", "simulation_preview_url")
		copyRuntimeActionString(result, proof, "expires_at", "simulation_preview_expires_at")
		if nodeIDs, ok := proof["node_ids"]; ok {
			result["simulation_preview_node_ids"] = nodeIDs
		}
		if release, ok := proof["install_command_release"].(map[string]interface{}); ok {
			result["install_command_release"] = release
			if state := resultString(release, "state"); state == "released" {
				result["install_command_release_state"] = state
			}
		}
		result["server_install_command_released"] = true
	})
}

func provisionSimulationPreviewContext(ctx context.Context, job *Job, spec *core.KombinationSpec) context.Context {
	if identity.FromContext(ctx) != nil || job == nil {
		return ctx
	}
	actor := jobActorFromPayload(job.Payload)
	if actor.UserID == "" && actor.TenantID == "" && actor.Email == "" {
		return ctx
	}
	userID := firstNonEmpty(actor.UserID, managedRuntimeOwnerID(job, spec))
	tenantID := firstNonEmpty(actor.TenantID, managedRuntimeTenantID(job, spec))
	return identity.NewContext(ctx, &identity.Identity{
		UserID: userID,
		OrgID:  tenantID,
		Email:  actor.Email,
	})
}

func copyRuntimeActionString(target map[string]interface{}, proof map[string]interface{}, sourceKey, targetKey string) {
	if value := resultString(proof, sourceKey); value != "" {
		target[targetKey] = value
	}
}

// provisionMaybeAutoDeploy chains into DeployHandler only after the canonical
// control plane proves an exact, fresh Guard runtime. The bool result reports
// whether the auto-deploy path owns the caller's return value.
func provisionMaybeAutoDeploy(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue) (bool, error) {
	if !payloadBool(job.Payload, "auto_deploy") {
		return false, nil
	}
	if cfg == nil || cfg.AutoDeployAdmission == nil {
		return true, wrapProvisionCause(StepPrepareRollout, ErrAutoDeployAdmissionUnavailable,
			"The managed server is ready, but the rollout could not confirm its Guard connection on this control plane.")
	}
	snapshot := job.Snapshot()
	request := AutoDeployAdmissionRequest{
		ExistingServerID: stringFromMap(snapshot.Payload, "existing_server_id"),
		StackID:          strings.TrimSpace(snapshot.TargetID),
		TenantID:         firstNonEmpty(stringFromMap(snapshot.Payload, tenantIDField), stringFromMap(snapshot.Result, tenantIDField)),
		OwnerID:          firstNonEmpty(stringFromMap(snapshot.Payload, "owner_id"), stringFromMap(snapshot.Result, "owner_id")),
		LeaseID:          firstNonEmpty(stringFromMap(snapshot.Result, leaseIDField), stringFromMap(snapshot.Payload, leaseIDField)),
		OperationID:      firstNonEmpty(stringFromMap(snapshot.Result, operationIDField), stringFromMap(snapshot.Payload, operationIDField)),
	}
	// An already enrolled host has no provider-ready checkpoint. It still
	// passes the same current canonical admission, once, before deployment.
	var admissionErr error
	if request.ExistingServerID != "" || resumingNativeHostPreparation(snapshot.Result, time.Now().UTC()) {
		admissionErr = cfg.AutoDeployAdmission(ctx, request)
	} else {
		admissionErr = awaitAutoDeployGuardAdmission(ctx, cfg, job, q, request)
	}
	if admissionErr != nil {
		return true, boundNativeHostPreparationDependencyWait(snapshot.Result, time.Now().UTC(), admissionErr)
	}
	// Existing hosts and hypervisor guests both need Guard admission, but
	// only the explicit, Owner-approved identity join may initialize a
	// second local Basement. Finish provisioning without invoking Deploy.
	spec := mapFromInterface(snapshot.Payload["spec"])
	if nested := mapFromInterface(spec[payloadKeyStackSpecV2]); len(nested) > 0 {
		spec = nested
	}
	if specv2.IsLocalChildBasement(spec) {
		clearManagedProvisionWaitCheckpoint(job)
		job.mutateResult(func(result map[string]interface{}) {
			result["auto_deploy"] = false
			result["identity_join_required"] = true
			result["child_zone"] = specv2.StackDomainBase(spec)
			result["runtime_phase"] = string(RuntimePhasePrepared)
			result["auto_deploy_guard_verified_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		})
		q.UpdateProgress(job.ID, 100, "Server ready for the Owner to approve its identity join")
		return true, nil
	}
	if addressErr := ensurePendingHomeAddressResolved(ctx, cfg, job, q, request); addressErr != nil {
		return true, addressErr
	}
	// From here the rollout may cause side effects; the job is no longer a
	// replay of a wait that recovery may resume.
	if err := startRollout(ctx, job, q); err != nil {
		return true, err
	}
	preparedResult := cloneJobResult(job.Snapshot().Result)
	// A completed rollout owns these fields; defaults must never resurrect a
	// cleared observation window or overwrite its fresh ready observation.
	delete(preparedResult, nativeHostPreparationStartedKey)
	delete(preparedResult, "target_bootstrap")
	q.UpdateProgress(job.ID, 90, "Requirements ready - starting rollout...")
	if err := DeployHandler(cfg)(ctx, job, q); err != nil {
		return true, err
	}
	mergeJobResultDefaults(job, preparedResult)
	return true, nil
}

const (
	rolloutStartWriteTimeout = 10 * time.Second
	rolloutStartWriteWindow  = 30 * time.Second
	rolloutStartWritePause   = 500 * time.Millisecond
)

// startRollout ends the provider wait and makes that durable before the rollout
// sends its first command. After a crash the row then goes on as an interrupted
// deploy, which reads those commands, and never as a replay of the wait, which
// would not know of them.
//
// The job changes in one step and never back: a write that failed may still have
// reached the row, and a deploy does not become a provision again. Until the
// write is confirmed the periodic projection leaves the job alone. Without a
// confirmation the job ends and nothing was sent.
func startRollout(ctx context.Context, job *Job, q *Queue) error {
	syncer := q.executionSnapshotSyncer()
	job.mu.Lock()
	job.Type = JobTypeDeploy
	job.Payload = cloneJobMap(job.Payload)
	if job.Payload == nil {
		job.Payload = map[string]interface{}{}
	}
	if _, ok := job.Payload["apply"]; !ok {
		job.Payload["apply"] = true
	}
	job.Result = cloneJobMap(job.Result)
	if job.Result == nil {
		job.Result = map[string]interface{}{}
	}
	delete(job.Result, ManagedProvisionWaitCheckpointResultKey)
	if stringFromMap(job.Result, "auto_deploy_guard_verified_at") == "" {
		job.Result["auto_deploy_guard_verified_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	job.executionClaimPending = syncer != nil
	job.mu.Unlock()
	if syncer == nil {
		// Without a durable row no other process goes on with the job.
		return nil
	}
	snapshot := job.Snapshot()
	snapshot.ExecutionClaimPending = false
	err := writeRolloutStart(ctx, syncer, snapshot)
	fenced := errors.Is(err, ErrExecutionSnapshotFenced)
	if fenced {
		// Detached before the projection sees the job again.
		q.DetachFencedExecution(job.ID, "Durable job execution was claimed by another process")
	}
	job.mu.Lock()
	job.executionClaimPending = false
	job.mu.Unlock()
	if err != nil {
		return NewPermanentError(fmt.Errorf("record the start of the rollout, nothing was sent to the server: %w", err))
	}
	return nil
}

// writeRolloutStart repeats the same write while its outcome is unknown.
func writeRolloutStart(ctx context.Context, syncer ExecutionSnapshotSyncFunc, snapshot JobSnapshot) error {
	window, cancel := context.WithTimeout(ctx, rolloutStartWriteWindow)
	defer cancel()
	for {
		attempt, done := context.WithTimeout(window, rolloutStartWriteTimeout)
		err := syncer(attempt, snapshot)
		done()
		if err == nil || errors.Is(err, ErrExecutionSnapshotFenced) {
			return err
		}
		select {
		case <-window.Done():
			return err
		case <-time.After(rolloutStartWritePause):
		}
	}
}

func setAutoDeployGuardWaitStart(job *Job, startedAt time.Time) {
	if job == nil {
		return
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[autoDeployGuardWaitStartedAtField] = startedAt.UTC().Format(time.RFC3339Nano)
	})
}
