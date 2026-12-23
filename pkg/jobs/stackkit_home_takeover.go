package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// homeTakeoverReadScope keeps the command ids of the first reading apart from
// those of the managed rollout sequence.
const homeTakeoverReadScope = "-read"

// runHomeTakeoverJob brings one confirmed home under management. The home
// keeps its folder, its identity, its applications and its data: the desired
// setup is the StackSpec the home already has, with the Advanced target every
// managed deployment runs. The rollout sequence is the one of a home Homelab
// installs; the node replaces the intent only when it is still the one read
// here.
func runHomeTakeoverJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	started := time.Now()
	summary := map[string]interface{}{
		"schema_version": "homelab.stackkit-lifecycle-result/v1", "kit_deployment_id": req.StackID,
		stackKitInstanceIDField: req.StackKitInstanceID, "operation": req.Operation, "agent_id": req.AgentID,
		"success": false,
	}
	outputs := map[string]interface{}{}
	finish := func(err error) error {
		if len(outputs) > 0 {
			summary[metadataKeyStackKitOutputs] = outputs
		}
		var operationErr *typedStackKitOperationError
		if errors.As(err, &operationErr) {
			summary[typedStackKitRolloutFailureField] = typedStackKitRolloutFailure(operationErr, operationErr.reasonCode(), release.Receipt().Version, time.Since(started))
		}
		job.replaceResult(summary)
		return err
	}
	if cfg.AdvancedIssuer == nil || cfg.AdmitHomeTakeover == nil || cfg.CommitTakenOverSpec == nil {
		return finish(NewConfigError(advancedissuer.ErrUnavailable))
	}
	if err := cfg.AdmitHomeTakeover(ctx, req, release.Receipt().Version); err != nil {
		return finish(NewPermanentError(err))
	}
	req.AdvancedTrustBundle = cfg.AdvancedIssuer.TrustBundle()
	admitTrust := func(ctx context.Context, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
		binding, err := admitAdvancedTrustImport(ctx, cfg.AdvancedIssuer, req, req.StackKitInstanceID, command, result)
		if err == nil {
			summary["advanced_trust"] = binding
		}
		return err
	}

	job.setStep("stackkit_home_read")
	q.UpdateProgress(job.ID, 15, "Reading the setup of the home on this server")
	base, err := readTakenOverHome(ctx, cfg, job.ID+homeTakeoverReadScope, req, release, admitTrust)
	if err != nil {
		return finish(NewPermanentError(err))
	}
	base.WikiInstallAdmission, err = cfg.CommitTakenOverSpec(ctx, base, base.CandidateSpecJSON)
	if err != nil {
		return finish(NewPermanentError(fmt.Errorf("save the setup of the home: %w", err)))
	}

	job.setStep("stackkit_home_apply")
	q.UpdateProgress(job.ID, 35, "Applying the home's own setup with kombify's StackKits version")
	applied, err := runTypedStackKitApplySequenceWithBudget(ctx, cfg, cfg.Sender, job.ID, base, release, 0, admitTrust)
	copyRegistryOutcomes(summary, applied)
	mergeStackKitOutputs(outputs, applied)
	if err != nil {
		return finish(NewPermanentError(fmt.Errorf("apply the home's setup: %w", err)))
	}
	receipt := release.Receipt()
	summary[StackKitRolloutBindingResultField] = stackKitRolloutBindingFor(base).Map()
	summary[StackKitModeField] = StackKitModeAdvanced
	summary[metadataKeyStackKitCatalogRef] = base.StackKit
	summary["status"] = applied["status"]
	summary[AppliedReleaseResultField] = map[string]interface{}{
		"version": receipt.Version, "archive_sha256": receipt.ArchiveSHA256, "release_index_sha256": receipt.IndexSHA256,
	}
	for _, key := range []string{appliedCommandResultField, DegradedComponentsResultField} {
		if value, exists := applied[key]; exists {
			summary[key] = value
		}
	}

	job.setStep("stackkit_home_verify")
	q.UpdateProgress(job.ID, 85, "Checking the home")
	verified, err := verifyTakenOverHome(ctx, cfg, job.ID, base, release)
	summary["verification"] = verified
	mergeStackKitOutputs(outputs, verified)
	// A home whose core applied while one component is still incomplete is
	// managed; the component is named and can be repaired. Everything else
	// must pass its own check before the home counts as taken over.
	if err != nil && strings.TrimSpace(stringFromInterface(applied["status"])) != string(runtimeaction.StatusCompletedDegraded) {
		return finish(NewPermanentError(fmt.Errorf("check the home: %w", err)))
	}
	summary[metadataKeyStackKitOutputs] = outputs
	// Every governed action on a service names the plan the node applied.
	if plan := AppliedPlanHash(summary); plan != "" {
		summary[AppliedPlanHashResultField] = plan
	}
	summary["success"] = true
	if err := finish(nil); err != nil {
		return err
	}
	q.UpdateProgress(job.ID, 100, "This home is now managed by kombify")
	return nil
}

// readTakenOverHome imports this installation's Advanced trust, which returns
// the StackSpec the home runs, and builds the rollout request from it. The
// home must still be the confirmed one: same identity and same kit.
func readTakenOverHome(ctx context.Context, cfg StackKitLifecycleConfig, commandScope string, req StackKitLifecycleRequest, release stackkitrelease.Release, admitTrust advancedTrustAdmission) (StackKitLifecycleRequest, error) {
	read := req
	read.Operation = StackKitLifecycleAdvancedTrustImport
	var command *agentpb.StackKitCommand
	result, commandID, err := dispatchTypedStackKitOperation(ctx, cfg.Sender, commandScope, read, release, func(dispatched *agentpb.StackKitCommand) { command = dispatched })
	if err != nil {
		return req, err
	}
	refuse := func(err error) error {
		return &typedStackKitOperationError{Operation: StackKitLifecycleAdvancedTrustImport, CommandID: commandID, Err: err}
	}
	if err := admitTypedAdvancedTrustImport(ctx, admitTrust, command, result); err != nil {
		return req, refuse(err)
	}
	spec, err := stackkitcommand.CommittedBaselineSpec(result)
	if err != nil {
		return req, refuse(err)
	}
	if len(spec) == 0 {
		return req, refuse(errors.New("the node returned no StackSpec of the home"))
	}
	base, err := takenOverRolloutRequest(req, spec)
	if err != nil {
		return req, refuse(err)
	}
	// The home's last generation was written by the installer, often by an older
	// StackKits version. Generate its unchanged setup here, so the sequence can
	// plan it and learn the exact intent it replaces.
	generate := req
	generate.Operation, generate.AdvancedTrustBundle = StackKitLifecycleGenerate, nil
	if generate, err = NormalizeStackKitLifecycleRequest(generate); err != nil {
		return req, err
	}
	if _, _, err := dispatchTypedStackKitOperation(ctx, cfg.Sender, commandScope, generate, release, nil); err != nil {
		return req, err
	}
	return base, nil
}

// takenOverRolloutRequest is the rollout of the home's own StackSpec. The spec
// names its identity explicitly from here on: a StackSpec without one is known
// by its name, which stays the same value.
func takenOverRolloutRequest(req StackKitLifecycleRequest, spec []byte) (StackKitLifecycleRequest, error) {
	var document map[string]any
	if err := json.Unmarshal(spec, &document); err != nil {
		return req, fmt.Errorf("decode the home's StackSpec: %w", err)
	}
	if err := specv2.RequireCanonicalV2(document); err != nil {
		return req, fmt.Errorf("the home's StackSpec: %w", err)
	}
	if identity := specv2.ResolvedStackKitInstanceID(document); identity != req.StackKitInstanceID {
		return req, errors.New("the folder holds another home than the confirmed one")
	}
	metadata, _ := document["metadata"].(map[string]any)
	kit, _ := document["kit"].(map[string]any)
	if NormalizeStackKitRef(stringFromInterface(kit["slug"])) != NormalizeStackKitRef(req.StackKit) {
		return req, errors.New("the folder holds another StackKit than the confirmed one")
	}
	metadata["stackId"] = req.StackKitInstanceID
	candidate, err := json.Marshal(document)
	if err != nil {
		return req, err
	}
	base := req
	base.Operation = StackKitLifecycleInit
	base.StackKit = stringFromInterface(kit["slug"])
	base.StackName = stringFromInterface(metadata["name"])
	base.CandidateSpecJSON = candidate
	base.inspectCurrentIntent = true
	return base, nil
}

func verifyTakenOverHome(ctx context.Context, cfg StackKitLifecycleConfig, jobID string, base StackKitLifecycleRequest, release stackkitrelease.Release) (map[string]interface{}, error) {
	verify := base
	verify.Operation, verify.OwnerApproved = StackKitLifecycleVerify, false
	verify.CandidateSpecJSON, verify.AdvancedTrustBundle, verify.WikiInstallAdmission = nil, nil, ""
	verify, err := NormalizeStackKitLifecycleRequest(verify)
	if err != nil {
		return nil, err
	}
	_, result, err := sendStackKitLifecycleCommand(ctx, cfg.Sender, jobID+"-verify", verify, release, "")
	if err != nil {
		return nil, err
	}
	normalized, err := normalizeStackKitLifecycleResult(verify, result)
	if err != nil {
		return nil, err
	}
	if !result.Success {
		return normalized, &typedStackKitOperationError{
			Operation: StackKitLifecycleVerify, CommandID: jobID + "-verify", ExitCode: result.ExitCode,
			Failure: typedStackKitFailureFromResult(result),
			Err:     fmt.Errorf("StackKits verify failed with exit code %d", result.ExitCode),
		}
	}
	return normalized, nil
}
