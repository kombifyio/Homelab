package jobs

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitServiceActionJobID derives a tenant/owner-scoped durable identity
// without storing the caller's raw Idempotency-Key.
func StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey string) string {
	digest := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(tenantID), strings.TrimSpace(ownerID), strings.TrimSpace(idempotencyKey),
	}, "\x00")))
	return fmt.Sprintf("%s%x", controlplane.ServiceActionReservationIDPrefix, digest[:16])
}

// StackKitServiceActionReceipt is the durable receipt of one service action,
// written when the job is reserved. An application update also names its
// admitted release (`version`, `digest`), so a job that is still running says
// what it installs; request_digest already binds both, so replay matching
// does not compare them.
func StackKitServiceActionReceipt(req StackKitLifecycleRequest) map[string]interface{} {
	if strings.TrimSpace(req.ServiceActionDigest) == "" || strings.TrimSpace(req.ServiceID) == "" {
		return nil
	}
	receipt := map[string]interface{}{
		schemaVersionField:      "homelab.service-action-receipt/v1",
		kitDeploymentIDField:    req.StackID,
		stackKitInstanceIDField: req.StackKitInstanceID,
		requestDigestField:      req.ServiceActionDigest,
		"service_id":            req.ServiceID,
		"service_key":           req.ServiceKey,
		"action":                strings.TrimPrefix(req.Operation, "service_"),
		"log_tail":              req.LogTail,
		"log_cursor":            req.LogCursor,
	}
	if req.Operation == StackKitLifecycleApplicationUpdate {
		receipt[versionField], receipt["digest"] = req.ApplicationVersion, req.ApplicationDigest
		if req.ApplicationComponentRef != "" {
			receipt["component_ref"] = req.ApplicationComponentRef
		}
		if req.ApplicationTestFault != "" {
			receipt["test_fault"] = req.ApplicationTestFault
		}
		if req.ApplicationReleaseStep != "" {
			receipt["release_step"], receipt["release_operation_id"] = req.ApplicationReleaseStep, req.ApplicationOperationID
		}
	}
	if req.PilotSeedID != "" {
		receipt["pilot_seed_id"] = req.PilotSeedID
	}
	return receipt
}

func MatchesStackKitServiceActionReceipt(result map[string]any, req StackKitLifecycleRequest) bool {
	receipt, ok := result["service_action_receipt"].(map[string]any)
	if !ok {
		return false
	}
	want := StackKitServiceActionReceipt(req)
	if actual := strings.TrimSpace(stringFromInterface(receipt[kitDeploymentIDField])); actual != "" && actual != req.StackID {
		return false
	}
	if actual := strings.TrimSpace(stringFromInterface(receipt[stackKitInstanceIDField])); actual != "" && actual != req.StackKitInstanceID {
		return false
	}
	return stringFromInterface(receipt[schemaVersionField]) == stringFromInterface(want[schemaVersionField]) &&
		stringFromInterface(receipt[requestDigestField]) == req.ServiceActionDigest &&
		stringFromInterface(receipt["service_id"]) == req.ServiceID &&
		stringFromInterface(receipt["service_key"]) == req.ServiceKey &&
		stringFromInterface(receipt["action"]) == strings.TrimPrefix(req.Operation, "service_") &&
		// A forced failure is compared on its own, not only through the
		// digest: a replay never adds, drops or changes it.
		stringFromInterface(receipt["test_fault"]) == req.ApplicationTestFault
}

func isStackKitServiceMutation(operation string) bool {
	switch operation {
	case StackKitLifecycleServiceStart, StackKitLifecycleServiceStop, StackKitLifecycleServiceRestart:
		return true
	default:
		return false
	}
}

// recordServiceAction admits the node's evidence of a service start, stop or
// restart, verifies the deployment after a start or restart, and saves the
// state the owner declared with a start or stop.
func (run *stackKitLifecycleRun) recordServiceAction(ctx context.Context) error {
	if !isStackKitServiceMutation(run.req.Operation) {
		return nil
	}
	var evidence *stackkitcommand.ServiceActionEvidence
	if run.req.Operation != StackKitLifecycleServiceRestart {
		parsed, err := stackkitcommand.ParseServiceActionEvidence(run.command, run.result)
		if err != nil {
			return run.failWithResult(err)
		}
		evidence = &parsed
		run.normalized["service_action_evidence"] = parsed
	}
	if run.req.Operation != StackKitLifecycleServiceStop {
		if err := run.verifyServiceState(ctx); err != nil {
			return err
		}
	}
	if evidence == nil {
		return nil
	}
	// Retain the exact successful host effect even if the aggregate CAS
	// refuses a newer intent. Guard remains the observation authority.
	run.job.replaceResult(run.normalized)
	if err := projectDeclaredServiceIntent(ctx, run.cfg, run.job.ID, run.req, run.serviceIntent, *evidence); err != nil {
		return NewPermanentError(err)
	}
	return nil
}

func (run *stackKitLifecycleRun) verifyServiceState(ctx context.Context) error {
	run.job.replaceResult(run.normalized)
	request := run.req
	request.Operation = StackKitLifecycleVerify
	request.OwnerApproved = false
	command, err := stackKitLifecycleCommand(run.job.ID+"-verify", request, run.release)
	if err != nil {
		return NewPermanentError(fmt.Errorf("build post-service verify: %w", err))
	}
	run.job.setStep("stackkit_service_verify")
	run.q.UpdateProgress(run.job.ID, 70, "Verifying StackKits service state")
	result, err := sendStackKitCommandBoundedForTenant(ctx, run.cfg.Sender, request.TenantID, request.AgentID, command)
	if err != nil {
		return NewPermanentError(fmt.Errorf("post-service StackKits effect retained; verify dispatch requires readback: %w", err))
	}
	verification, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return NewPermanentError(fmt.Errorf("normalize post-service StackKits verify: %w", err))
	}
	run.normalized["verification"] = verification
	if !result.Success {
		return run.failWithResult(fmt.Errorf("post-service StackKits verify failed with exit code %d", result.ExitCode))
	}
	return nil
}
