package jobs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// deployArtifacts carries the unified spec and generated rollout artifact paths.
type deployArtifacts struct {
	unifiedSpec    *core.UnifiedSpec
	unifiedPath    string
	tofuDir        string
	stackSpecPath  string
	sourceSpecPath string
	metadata       map[string]string
	platformNodes  []PlatformNode
}

// deployGenerateArtifacts persists Homelab's review proposal, then delegates
// final validation, resolution, and rendering to the pinned StackKits CLI.
//
//nolint:gocyclo // moved unchanged from deploy_handler.go
func deployGenerateArtifacts(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, prep *deployPreparation, _ []core.Worker) (*deployArtifacts, error) {
	job.setStep(StepGenerateUnified)
	q.UpdateProgress(job.ID, 30, "Preparing reviewed StackSpec proposal...")

	// Preserve the StackKit choice recorded in the reviewed requirements proposal.
	if strings.TrimSpace(prep.reqSpec.StackKit) != "" {
		prep.kombSpec.Kit = prep.reqSpec.StackKit
	}

	unifiedSpec, err := buildReviewableStackSpecProposal(prep.kombSpec)
	if err != nil {
		return nil, wrapProvisionCause(
			StepGenerateUnified,
			fmt.Errorf("failed to prepare StackSpec proposal: %w", err),
			"Could not prepare the reviewed configuration for StackKits.",
		)
	}

	job.setStep(StepPersistUnified)
	q.UpdateProgress(job.ID, 45, "Persisting StackSpec review proposal...")

	proposalPath, err := prep.persister.SaveUnifiedSpec(unifiedSpec, prep.persister.GetRequirementsSpecPath())
	if err != nil {
		return nil, wrapProvisionCause(StepPersistUnified, fmt.Errorf("failed to persist StackSpec proposal: %w", err),
			"Could not persist the reviewed StackSpec proposal.")
	}

	tofuDir := prep.persister.GetTofuDir()
	if err := os.MkdirAll(tofuDir, 0755); err != nil { //nolint:gosec,govet // moved unchanged from deploy_handler.go
		return nil, wrapProvisionCause(StepGenerateIaC, fmt.Errorf("failed to create tofu dir: %w", err),
			"Could not prepare workspace directory.")
	}

	job.setStep(StepGenerateIaC)
	q.UpdateProgress(job.ID, 60, "Generating StackKits rollout artifacts...")

	stackSpecPath := prep.stackSpecPath
	if stackSpecPath == "" && prep.persister.StackSpecExists() {
		stackSpecPath = prep.persister.GetStackSpecPath()
	}
	platformNodes := runtimeActionPlatformNodesFromPayload(job.Payload)
	if len(platformNodes) > 0 {
		if hydratedPath, hydratedHash, hydrateErr := hydratePersistedStackSpecPlatformNodes(prep.persister, platformNodes); hydrateErr != nil {
			return nil, wrapProvisionCause(StepGenerateIaC, hydrateErr,
				"Could not update the StackKits handoff spec with supplemental node targets.")
		} else if hydratedPath != "" {
			stackSpecPath = hydratedPath
			job.mutateResult(func(result map[string]interface{}) {
				result["stack_spec_path"] = hydratedPath
				result["stack_spec_sha256"] = hydratedHash
			})
		}
	}
	artifactMetadata := map[string]string{}
	dispatchSpecPath := prep.retrySpecPath
	if dispatchSpecPath == "" {
		// A later Modern change replaces the document the earlier rollout bound
		// to its addresses. It is prepared in its own workspace, like a retry:
		// StackKits refuses to bind over a different document.
		change, changeErr := ModernChangeFromPayload(job.Snapshot().Payload)
		if changeErr != nil {
			return nil, wrapProvisionCause(StepGenerateIaC, changeErr, "Could not read the saved change of this homelab.")
		}
		if change != nil {
			dispatchSpecPath = filepath.Join(filepath.Dir(prep.persister.GetStackSpecPath()), projectedStackSpecFilename)
		}
	}
	sourceSpecPath := stackSpecPath
	if dispatchSpecPath != "" {
		sourceSpecPath = dispatchSpecPath
		// The verified native intent cannot be shadowed by a cached handoff.
		// Apply the same managed target transformation used by node INIT before
		// controller rendering, retaining both snapshots outside that handoff.
		var retryErr error
		stackSpecPath, retryErr = managedRolloutRetryProjectionForStack(ctx, managedRuntimeTenantID(job, prep.kombSpec), job.TargetID, prep.persister, dispatchSpecPath, job.ID)
		if retryErr != nil {
			return nil, wrapProvisionCause(StepGenerateIaC, retryErr, "Could not prepare the exact retry configuration for Advanced Mode.")
		}
		// ADDRESS_BIND persists native intent too. Keep its fixed basename and
		// governed deploy output in this exact dispatch's preparation workspace,
		// leaving earlier controller artifacts untouched on the persistent disk.
		tofuDir = filepath.Join(filepath.Dir(stackSpecPath), "tofu")
	} else if stackSpecPath != "" {
		zoneSpecPath, zoneErr := zoneBoundDispatchSpec(prep.persister, unifiedSpec, stackSpecPath, job.ID)
		if zoneErr != nil {
			return nil, wrapProvisionCause(StepGenerateIaC, zoneErr, "Could not prepare the configuration of this homelab's kombify.me address.")
		}
		if zoneSpecPath != "" {
			stackSpecPath = zoneSpecPath
			tofuDir = filepath.Join(filepath.Dir(stackSpecPath), "tofu")
		}
	}
	artifactResult, err := generateStackKitArtifacts(ctx, cfg, job, unifiedSpec, stackSpecPath, tofuDir, prep.managedTarget,
		managedRuntimeTenantID(job, prep.kombSpec), managedRuntimeOwnerID(job, prep.kombSpec),
		func(message string) { q.UpdateProgress(job.ID, 60, message) })
	if err != nil {
		return nil, wrapProvisionCause(StepGenerateIaC, fmt.Errorf("StackKits artifact generation failed: %w", err),
			"Could not generate StackKits rollout artifacts.")
	}
	for key, value := range artifactResultMetadata(artifactResult) {
		if _, exists := artifactMetadata[key]; !exists {
			artifactMetadata[key] = value
		}
	}
	if resolvedKit := strings.TrimSpace(artifactMetadata["stackkit"]); resolvedKit != "" {
		unifiedSpec.StackKit = resolvedKit
	}
	if artifactResult != nil && strings.TrimSpace(artifactResult.OutputDir) != "" {
		tofuDir = artifactResult.OutputDir
	}
	if artifactResult != nil && strings.TrimSpace(artifactResult.StackSpecPath) != "" {
		stackSpecPath = artifactResult.StackSpecPath
	}
	unifiedPath := strings.TrimSpace(artifactResult.ResolvedPlanPath)
	if unifiedPath == "" {
		if cfg.RuntimeActions.StackKitGenerator == nil {
			return nil, wrapProvisionError(
				StepGenerateIaC,
				"pinned StackKits CLI returned no canonical ResolvedPlan",
				"StackKits did not return its authoritative resolved plan.",
			)
		}
		// Explicitly injected generators exist only as bounded test seams.
		unifiedPath = proposalPath
	}
	artifactMetadata["stack_spec_proposal_path"] = proposalPath
	artifactMetadata["resolved_plan_path"] = unifiedPath

	return &deployArtifacts{
		unifiedSpec:    unifiedSpec,
		unifiedPath:    unifiedPath,
		tofuDir:        tofuDir,
		stackSpecPath:  stackSpecPath,
		sourceSpecPath: sourceSpecPath,
		metadata:       artifactMetadata,
		platformNodes:  platformNodes,
	}, nil
}

// zoneBoundDispatchSpec gives a rollout whose setup already names the home's
// own <zone>.kombify.me address its own preparation workspace, like a retry,
// and returns the path of the exact document StackKits executes there. The
// generator keeps such a document as the bound one without binding it again,
// and never overwrites a different one: in the stack's shared directory, the
// document of an earlier rollout refused every changed setup. Per dispatch,
// only a replay of the same job meets its own document, which still has to
// match. "" means the setup names no such address and keeps the shared directory.
func zoneBoundDispatchSpec(persister *unifier.SpecPersister, proposal *core.UnifiedSpec, stackSpecPath, dispatchID string) (string, error) {
	canonical, err := canonicalStackSpecFor(stackSpecPath, firstNonEmpty(strings.TrimSpace(proposal.StackKit), DefaultBasementKitRef), proposal.Name)
	if err != nil {
		return "", err
	}
	managed, err := stackSpecNeedsManagedAddress(canonical.Path)
	if err != nil || !managed {
		return "", err
	}
	raw, err := os.ReadFile(canonical.Path) // #nosec G304 -- the canonical document lives in the stack's own persisted directory.
	if err != nil {
		return "", fmt.Errorf("read the setup with its own address: %w", err)
	}
	document, err := decodeStackSpecDocument(raw)
	if err != nil {
		return "", err
	}
	domain := stringFromInterface(mapFromInterface(mapFromInterface(document["network"])["domain"])["base"])
	if !strings.HasSuffix(domain, "."+addressModeKombifyMeDomain) {
		return "", nil
	}
	return persister.SaveStackSpecSnapshotForDispatch(raw, dispatchID)
}

func generateStackKitArtifacts(ctx context.Context, cfg *ProvisionConfig, job *Job, proposal *core.UnifiedSpec, stackSpecPath, outputDir string, runtimeTarget *ManagedRuntimeTarget, tenantID, ownerID string, progress func(string)) (*StackKitArtifactGenerateResult, error) {
	if strings.TrimSpace(stackSpecPath) == "" {
		return nil, fmt.Errorf("StackKits CLI artifact generation requires persisted %s", unifier.StackSpecFilename)
	}
	generator := cfg.RuntimeActions.StackKitGenerator
	if generator == nil {
		release, err := PinnedStackKitReleaseForStack(ctx, tenantID, job.TargetID)
		if err != nil {
			return nil, err
		}
		if release == nil {
			return nil, fmt.Errorf(
				"productive StackKits generation requires %s and %s",
				stackKitReleasePinEnv,
				stackKitReleaseCacheEnv,
			)
		}
		generator = NewPinnedStackKitCLIGenerator(*release)
	}
	result, err := generator.GenerateStackKitArtifacts(ctx, StackKitArtifactGenerateRequest{
		StackID:       job.TargetID,
		TenantID:      tenantID,
		OwnerID:       ownerID,
		StackName:     proposal.Name,
		StackKit:      proposal.StackKit,
		WorkDir:       filepath.Dir(stackSpecPath),
		StackSpecPath: stackSpecPath,
		OutputDir:     outputDir,
		RuntimeTarget: cloneManagedRuntimeTarget(runtimeTarget),
		Progress:      progress,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("StackKits artifact generator returned no result")
	}
	return result, nil
}

func artifactResultMetadata(result *StackKitArtifactGenerateResult) map[string]string {
	if result == nil || len(result.Metadata) == 0 {
		return nil
	}
	out := make(map[string]string, len(result.Metadata))
	for key, value := range result.Metadata {
		if strings.TrimSpace(key) == "" {
			continue
		}
		out[key] = value
	}
	return out
}

func copyDeployArtifactMetadataToResult(result map[string]interface{}, metadata map[string]string) {
	if result == nil || len(metadata) == 0 {
		return
	}
	for _, key := range []string{
		metadataKeyAddressMode,
		metadataKeyRequestedAddressMode,
		metadataKeyKombifyMeAddressStatus,
		metadataKeyKombifyMeAddressWarn,
		metadataKeyKombifyMeAddressPrefix,
		metadataKeyKombifyMeAddressLayout,
		metadataKeyKombifyMeAddressZone,
	} {
		if value := strings.TrimSpace(metadata[key]); value != "" {
			result[key] = value
		}
	}
}
