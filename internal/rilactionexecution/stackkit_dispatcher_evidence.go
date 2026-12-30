package rilactionexecution

import (
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// outcome is the closed public result of one primitive.
type outcome struct {
	succeeded bool
	observed  bool
	checks    []rilaction.VerificationCheck
	codes     []string
	recovery  rilaction.RecoveryEvidence
}

// hostPrimitiveName is the closed check and summary name of a host primitive.
func hostPrimitiveName(profile primitives.Profile) string {
	return "host-" + profile.HostObject + "-" + profile.HostAction
}

func closedOutcome(succeeded, observed bool, check, summary, reason string, recovery rilaction.RecoveryEvidence) outcome {
	result := outcome{succeeded: succeeded, observed: observed, recovery: recovery,
		checks: []rilaction.VerificationCheck{{ID: check, Status: checkStatus(succeeded)}}}
	if succeeded {
		result.recovery = rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}
		if summary == "stackkit-verify" || summary == "backup-check" {
			return withCodes(result, []string{summary + "-passed"})
		}
		return withCodes(result, []string{summary + "-succeeded"})
	}
	codes := []string{summary + "-failed"}
	if reason != "" {
		// A typed StackKits reason (for example why a backup check failed)
		// is a closed code; raw output never enters public evidence.
		codes = append(codes, "stackkit-"+strings.ReplaceAll(reason, "_", "-"))
	}
	return withCodes(result, codes)
}

func withCodes(result outcome, codes []string) outcome {
	unique := map[string]bool{}
	result.codes = result.codes[:0:0]
	for _, code := range codes {
		if code != "" && !unique[code] {
			unique[code] = true
			result.codes = append(result.codes, code)
		}
	}
	sort.Strings(result.codes)
	sort.Slice(result.checks, func(i, j int) bool { return result.checks[i].ID < result.checks[j].ID })
	return result
}

func checkStatus(passed bool) string {
	if passed {
		return "passed"
	}
	return "failed"
}

func (d *StackKitDispatcher) failedEvidence(request rilaction.Request, profile primitives.Profile, executedAt time.Time, cause error) (rilaction.Evidence, error) {
	return d.refusedEvidence(request, profile, executedAt, "", cause)
}

// preDispatchRefusal is the closed reason of an action that was not sent
// because consent is missing/superseded, an escalation retry interlock is
// active, or managed restart eligibility was refused.
func preDispatchRefusal(err error) string {
	if reason := consentRefusal(err); reason != "" {
		return reason
	}
	if errors.Is(err, actions.ErrRetryInterlocked) {
		return "retry_interlocked"
	}
	if errors.Is(err, actions.ErrRestartNotEligible) {
		return "restart_not_eligible"
	}
	return ""
}

// consentRefusal is the closed reason of an action that was not sent because
// the household owner's approval it needs is missing or another one by now.
func consentRefusal(err error) string {
	switch {
	case errors.Is(err, actions.ErrConsentMissing), errors.Is(err, jobs.ErrApplicationConsentMissing):
		return "adoption_consent_missing"
	case errors.Is(err, actions.ErrConsentSuperseded), errors.Is(err, agentcontrol.ErrApprovalEnded):
		return "adoption_consent_superseded"
	}
	return ""
}

// refusedEvidence is failedEvidence with the closed reason, when there is one.
func (d *StackKitDispatcher) refusedEvidence(request rilaction.Request, profile primitives.Profile, executedAt time.Time, reason string, cause error) (rilaction.Evidence, error) {
	recovery := rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}
	evidence, err := d.evidence(request, profile, executedAt, closedOutcome(false, false, dispatchCheck(profile), dispatchSummary(profile), reason, recovery))
	if err != nil {
		return rilaction.Evidence{}, err
	}
	return evidence, cause
}

// dispatchCheck and dispatchSummary name the closed check and summary of a
// primitive that failed before its command reached a node.
func dispatchCheck(profile primitives.Profile) string {
	if profile.IsHost() {
		return hostPrimitiveName(profile)
	}
	switch profile.GuardOperation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		return "stackkit-verify"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return "stackkit-upgrade"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		return "backup-run"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:
		return "backup-status"
	default:
		return "service-" + profile.ApplicationAction
	}
}

func dispatchSummary(profile primitives.Profile) string {
	if profile.IsHost() {
		return hostPrimitiveName(profile)
	}
	switch profile.GuardOperation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		return "stackkit-verify"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return "service-update"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		return "backup-run"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:
		return "backup-check"
	default:
		return "service-" + profile.ApplicationAction
	}
}

func verificationKind(profile primitives.Profile) string {
	if profile.IsHost() {
		return "stackkit-" + hostPrimitiveName(profile)
	}
	switch profile.GuardOperation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		return "stackkit-pinned-cli-verify"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return "stackkit-service-update"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		return "stackkit-backup-run"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:
		return "stackkit-backup-check"
	default:
		return "stackkit-service-" + profile.ApplicationAction
	}
}

func executorRef(profile primitives.Profile) string {
	if profile.IsHost() {
		return guardHostExecutorRef
	}
	if profile.GuardOperation == agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY {
		return verifyExecutorRef
	}
	return managedServiceExecutorRef
}

//nolint:goconst // Evidence status literals are the closed public rilaction wire vocabulary.
func (d *StackKitDispatcher) evidence(request rilaction.Request, profile primitives.Profile, executedAt time.Time, result outcome) (rilaction.Evidence, error) {
	requestDigest, err := rilaction.ComputeRequestDigest(request)
	if err != nil {
		return rilaction.Evidence{}, err
	}
	executor := executorRef(profile)
	evidenceID, err := rilaction.ComputeEvidenceID(requestDigest, executor)
	if err != nil {
		return rilaction.Evidence{}, err
	}
	targetRef, err := rilaction.TargetReference(request)
	if err != nil {
		return rilaction.Evidence{}, err
	}
	status, check := "failed", "failed"
	if result.succeeded {
		status, check = "succeeded", "passed"
	}
	evidence := rilaction.Evidence{
		APIVersion: rilaction.EvidenceAPIVersionV1, EvidenceID: evidenceID, EvidenceSinkRef: request.EvidenceSinkRef,
		ActionCardID: request.ActionCardID, ExecutionID: request.ExecutionID, TraceID: request.TraceID,
		TenantID: request.TenantID, StackID: request.StackID, PrimitiveID: request.Primitive.ID,
		PrimitiveContractHash: request.Primitive.ContractHash, ResolvedPlanHash: request.ResolvedPlanHash,
		RequestDigest: requestDigest, ExecutorRef: executor, TargetRef: targetRef, Status: status,
		Verification: rilaction.VerificationEvidence{Kind: verificationKind(profile), Status: check, RuntimeStateObserved: result.observed, Checks: result.checks},
		Recovery:     result.recovery, SummaryCodes: result.codes,
		EvaluatedAt: executedAt.Format(time.RFC3339Nano),
	}
	if !result.succeeded {
		evidence.ProtectedDiagnosticRef = "diagnostic:" + request.ExecutionID
	}
	if err := rilaction.ValidateEvidenceForRequest(request, evidence); err != nil {
		return rilaction.Evidence{}, err
	}
	return evidence, nil
}
