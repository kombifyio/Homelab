package jobs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// advancedDispatcher mints one capability per operator Advanced operation and
// sends it with each typed command of that operation. Capabilities are scoped
// to the deployment's StackKit stack id and the local Owner of its trust
// binding. StackKits binds a change set to the capability that created it
// (the record stores capabilityId and its digest, and apply or Advanced
// reconcile reject any other capability), so a change-set flow carries one
// capability allowing exactly its create and its apply or reconcile step.
type advancedDispatcher struct {
	cfg      StackKitLifecycleConfig
	sender   StackKitCommandSender
	issuer   AdvancedIssuer
	release  stackkitrelease.Release
	catalog  stackkitrelease.AdvancedOperationsCatalog
	binding  advancedissuer.TrustBinding
	stackID  string
	request  StackKitLifecycleRequest
	commands []*agentpb.StackKitCommand
}

func newAdvancedDispatcher(ctx context.Context, sender StackKitCommandSender, issuer AdvancedIssuer, release stackkitrelease.Release, request StackKitLifecycleRequest) (*advancedDispatcher, error) {
	if sender == nil {
		return nil, fmt.Errorf("typed StackKits dispatcher is not configured")
	}
	if issuer == nil {
		return nil, advancedissuer.ErrUnavailable
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, err
	}
	binding, err := issuer.TrustBindingFor(ctx, request.TenantID, request.StackID)
	if err != nil {
		return nil, fmt.Errorf("managed deployment has no Advanced trust binding; run advanced_trust_import: %w", err)
	}
	if request.WizardExtend != nil && binding.StackID != request.StackKitInstanceID {
		return nil, fmt.Errorf("wizard extension differs from the enrolled Advanced instance")
	}
	stackID := firstNonEmpty(binding.StackID, request.StackKitInstanceID)
	if stackID == "" {
		return nil, fmt.Errorf("managed deployment has no StackKit stack id for its Advanced capability")
	}
	return &advancedDispatcher{
		sender: sender, issuer: issuer, release: release, catalog: catalog,
		binding: binding, stackID: stackID, request: request,
	}, nil
}

// require refuses every step the pinned release's catalog does not list as
// available before the first step is dispatched.
func (d *advancedDispatcher) require(steps ...string) ([]string, error) {
	operations := make([]string, 0, len(steps))
	for _, step := range steps {
		operation, err := stackKitLifecycleAgentOperation(step)
		if err != nil {
			return nil, err
		}
		capabilityOperation := stackkitcommand.AdvancedCatalogOperation(operation)
		entries := []string{capabilityOperation}
		if d.onCloudMember(step) {
			entries = stackkitcommand.MemberRestoreDrillOperations()
		}
		for _, entry := range entries {
			if dispatchErr := d.catalog.Dispatchable(entry); dispatchErr != nil {
				return nil, &AdvancedOperationUnavailableError{Operation: entry, Err: dispatchErr}
			}
		}
		operations = append(operations, capabilityOperation)
	}
	return operations, nil
}

// issue mints the one capability of an operator operation.
func (d *advancedDispatcher) issue(ctx context.Context, operations []string) (advancedissuer.Capability, error) {
	capability, err := d.issuer.Issue(ctx, advancedissuer.Request{
		TenantID: d.request.TenantID, DeploymentID: d.request.StackID, StackID: d.stackID,
		OwnerRef: d.binding.OwnerRef, Operations: operations, TTL: advancedissuer.DefaultTTL,
	})
	if err != nil {
		return advancedissuer.Capability{}, fmt.Errorf("issue Advanced capability for %s: %w", strings.Join(operations, ", "), err)
	}
	return capability, nil
}

// dispatch sends one Advanced step with the operator operation's capability
// and admits the typed evidence.
func (d *advancedDispatcher) dispatch(ctx context.Context, commandID, step string, capability advancedissuer.Capability, prepare func(*agentpb.StackKitCommand)) (stackkitcommand.AdvancedOperationResult, map[string]interface{}, error) {
	request := d.request
	request.Operation = step
	command, err := stackKitLifecycleCommand(commandID, request, d.release)
	if err != nil {
		return stackkitcommand.AdvancedOperationResult{}, nil, err
	}
	if prepare != nil {
		prepare(command)
	}
	if stackkitcommand.IsLongAdvancedChange(command.Operation) {
		command.TimeoutSeconds = advancedChangeTimeoutSeconds(ctx, d.request.TenantID, d.request.AgentID)
	}
	if d.onCloudMember(step) {
		if command.HandoffDocument, err = d.approveMemberRestoreDrill(ctx, command, capability.Raw); err != nil {
			return stackkitcommand.AdvancedOperationResult{}, nil, err
		}
	} else {
		command.AdvancedCapability = capability.Raw
	}
	catalogOperation := stackkitcommand.AdvancedCommandOperation(command)
	if dispatchErr := d.catalog.Dispatchable(catalogOperation); dispatchErr != nil {
		return stackkitcommand.AdvancedOperationResult{}, nil, &AdvancedOperationUnavailableError{Operation: catalogOperation, Err: dispatchErr}
	}
	if validateErr := stackkitcommand.ValidateCommand(command); validateErr != nil {
		return stackkitcommand.AdvancedOperationResult{}, nil, fmt.Errorf("build Advanced %s command: %w", catalogOperation, validateErr)
	}
	d.commands = append(d.commands, command)
	result, err := sendStackKitCommandBoundedForTenant(ctx, d.sender, d.request.TenantID, d.request.AgentID, command)
	if err != nil {
		return stackkitcommand.AdvancedOperationResult{}, nil, &typedStackKitOperationError{Operation: step, CommandID: commandID, Err: err}
	}
	normalized, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return stackkitcommand.AdvancedOperationResult{}, nil, err
	}
	normalized["capability_id"] = capability.ID
	if !result.Success {
		if failure := typedStackKitFailureFromResult(result); failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision {
			return stackkitcommand.AdvancedOperationResult{}, normalized, &StackKitLifecycleFailedError{Operation: catalogOperation, Failure: failure}
		}
		if denial, denied := stackkitcommand.ParseOperationDenial(result); denied {
			normalized[advancedDenialField] = map[string]interface{}{
				advancedReasonCodeField: denial.ReasonCode, advancedOperationField: firstNonEmpty(denial.Operation, catalogOperation), advancedDenialDetailKey: denial.Message,
			}
			return stackkitcommand.AdvancedOperationResult{}, normalized, &AdvancedOperationDeniedError{
				Operation: catalogOperation, ReasonCode: denial.ReasonCode, Message: denial.Message,
			}
		}
		if (step == stackKitStepChangeSetCreate || step == stackKitStepRestoreDrill) && stackKitServerBusy(result) {
			return stackkitcommand.AdvancedOperationResult{}, normalized, errStackKitServerBusy
		}
		return stackkitcommand.AdvancedOperationResult{}, normalized, fmt.Errorf("StackKits %s failed with exit code %d: %s", catalogOperation, result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	admitted, err := stackkitcommand.ParseAdvancedOperationResult(command, result)
	if err != nil {
		return stackkitcommand.AdvancedOperationResult{}, normalized, err
	}
	admitted.CommittedBaselineSpecJSON = nil
	if baseline, err := stackkitcommand.CommittedBaselineSpec(result); err == nil {
		admitted.CommittedBaselineSpecJSON = baseline
	}
	if step == stackKitStepRestoreDrill {
		proof, hasProof, proofErr := d.evaluateDispatchRecoveryProof(ctx, admitted, time.Now().UTC())
		if hasProof {
			normalized["recovery_proof"] = proof
		}
		if proofErr != nil {
			return stackkitcommand.AdvancedOperationResult{}, normalized, proofErr
		}
	}
	normalized[advancedResultField] = advancedResultMap(admitted)
	return admitted, normalized, nil
}

const advancedChangeSetVerificationField = "applied_state_verification"

func verifyAdvancedChangeSet(ctx context.Context, dispatcher *advancedDispatcher, jobID string, mutation map[string]interface{}) map[string]interface{} {
	data := mapFromInterface(mapFromInterface(mutation["command_result"])["data"])
	target := mapFromInterface(mapFromInterface(data["transaction"])["target"])
	planHash := stringFromInterface(data["candidatePlanHash"])
	resultHash := stringFromInterface(target["applyResultHash"])
	evidenceHash := stringFromInterface(target["evidenceBundleHash"])
	release := appliedStateRelease(mutation["release"])
	if !boolFromInterface(target["verified"]) || planHash == "" || planHash != stringFromInterface(target["planHash"]) || resultHash == "" || evidenceHash == "" || release.IndexSHA256 == "" || release.ArchiveSHA256 == "" {
		return nil
	}
	request := dispatcher.request
	verify := StackKitLifecycleRequest{
		Operation: StackKitLifecycleVerify, StackKit: request.StackKit, StackID: request.StackID,
		TenantID: request.TenantID, AgentID: request.AgentID, NodeRef: request.NodeRef,
		StackKitInstanceID: request.StackKitInstanceID, WorkingDirectory: request.WorkingDirectory,
		SpecPath: request.SpecPath, WizardExtend: request.WizardExtend,
	}
	command, err := stackKitLifecycleCommand(changeSetVerifyCommandID(jobID), verify, dispatcher.release)
	if err != nil || command.LocalNodeRef == "" {
		return nil
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, dispatcher.sender, request.TenantID, request.AgentID, command)
	if err != nil || stackkitcommand.ValidateResult(result, command) != nil || !result.Success || result.ExitCode != 0 {
		return nil
	}
	normalized, err := normalizeStackKitLifecycleResult(verify, result)
	if err != nil || appliedStateRelease(normalized["release"]) != release || appliedStateVerifyOffline(normalized) {
		return nil
	}
	verifyData := mapFromInterface(mapFromInterface(normalized["command_result"])["data"])
	apply := sanitizedStackKitApplySummary(normalized)
	_, workloadsPresent := apply["appliedWorkloads"].([]interface{})
	if stringFromInterface(verifyData["schemaVersion"]) != "stackkit.verify-result/v1" ||
		stringFromInterface(verifyData["planHash"]) != planHash || stringFromInterface(apply["planHash"]) != planHash ||
		stringFromInterface(apply["resultHash"]) != resultHash || stringFromInterface(apply["evidenceBundleHash"]) != evidenceHash || !workloadsPresent {
		return nil
	}
	return map[string]interface{}{"node_ref": command.LocalNodeRef, "apply": apply}
}
