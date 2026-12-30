package rilactionexecution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

// outcome derives the closed public result of the primitive from the node's
// typed result, reusing the managed lifecycle result normalizer.
func (d *StackKitDispatcher) outcome(ctx context.Context, request rilaction.Request, profile primitives.Profile, sent dispatch, sendErr error) outcome {
	if sendErr != nil && errors.Is(sendErr, agentcontrol.ErrCommandCancelledBeforeDispatch) {
		sent.enqueued = false
		d.releaseAdoptedRestartNotDispatched(ctx, request, profile, sent)
	}
	ok := sendErr == nil && sent.result != nil && sent.result.Success
	observed := sendErr == nil && sent.result != nil
	if profile.IsHost() {
		return hostOutcome(profile, sent, sendErr)
	}
	reason := ""
	if observed && !ok {
		reason = jobs.StackKitFailureReasonCode(sent.result)
		if sent.command != nil {
			if refusal := jobs.RefusedStoredIntentReason(sent.command.GetOperation(), sent.result); refusal != "" {
				_, _ = jobs.AdmitRefusedHomeStackKitsRelease(ctx, jobs.RefusedHomeStackKitsRequest{
					TenantID: request.TenantID, OwnerID: sent.request.OwnerID, StackID: request.StackID, AgentID: sent.worker,
					JobID: request.ExecutionID, ExecutedVersion: sent.command.GetRelease().GetVersion(), Published: sent.release.Receipt().Version, Reason: refusal,
				})
			}
		}
	}
	switch profile.GuardOperationFor(request.Inputs) {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		if ok {
			if _, err := stackkitcommand.ParseVerifyPlanEvidence(sent.command, sent.result); err != nil {
				ok = false
			}
		}
		return closedOutcome(ok, false, "stackkit-verify", "stackkit-verify", reason, rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"})
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START, agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		return d.serviceOutcome(ctx, request, profile, sent, ok, observed, reason)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL:
		return d.applicationOutcome(ctx, request, profile, sent, ok, observed, reason)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return d.updateOutcome(ctx, request, sent, ok, observed, reason)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:
		return backupStatusOutcome(sent, ok, observed, reason)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		// As on the managed path, a successful run is admitted only with the
		// node's backup run evidence (snapshot anchor bound to the plan).
		if ok && jobs.StackKitBackupRunEvidence(sent.command, sent.result) != nil {
			return closedOutcome(false, true, "backup-run", "backup-run", "", rilaction.RecoveryEvidence{Kind: "manual", Status: "manual-required"})
		}
		return closedOutcome(ok, observed, "backup-run", "backup-run", reason, rilaction.RecoveryEvidence{Kind: "manual", Status: "manual-required"})
	default:
		return closedOutcome(false, false, "primitive-dispatch", "primitive-dispatch", "", rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"})
	}
}

// backupStatusOutcome is the closed result of the backup check, the same for
// every kit: the check passes only when the node's repository is ready and an
// authenticated snapshot receipt exists, and the closed codes name what it
// read (repository, newest snapshot, newest staged restore). A node that has
// no backup to read answers with its typed reason (backup_not_configured,
// backup_source_unavailable), which stays on the failed card as a code; the
// check changed nothing, so there is nothing to recover. No path, repository
// detail or credential enters the evidence.
func backupStatusOutcome(sent dispatch, ok, observed bool, reason string) outcome {
	none := rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}
	if !ok {
		return closedOutcome(false, observed, "backup-status", "backup-check", reason, none)
	}
	status, err := stackkitcommand.ParseBackupStatusEvidence(sent.command, sent.result)
	if err != nil {
		return closedOutcome(false, true, "backup-status", "backup-check", "", none)
	}
	codes := []string{"backup-snapshot-" + status.Snapshot, "backup-restore-" + status.StagedRestore}
	switch status.WarningReason {
	case stackkitcommand.PrivilegedRouteOwnerDecision:
		codes = append(codes, "backup-retained-privileged-route-owner-decision-required")
	case stackkitcommand.BackupApplyUnfinished:
		codes = append(codes, "backup-retained-apply-unfinished")
	case stackkitcommand.BackupOwnApplicationUnsettled:
		codes = append(codes, "backup-own-application-unsettled")
	}
	if !status.RepositoryReady {
		return withCodes(outcome{observed: true, recovery: none, checks: []rilaction.VerificationCheck{{ID: "backup-status", Status: "failed"}}},
			append(codes, "backup-check-failed", "backup-repository-not-ready"))
	}
	codes = append(codes, "backup-repository-ready")
	if status.Snapshot != "recorded" {
		return withCodes(outcome{observed: true, recovery: none, checks: []rilaction.VerificationCheck{{ID: "backup-status", Status: "failed"}}},
			append(codes, "backup-check-failed"))
	}
	return withCodes(outcome{succeeded: true, observed: true, recovery: none, checks: []rilaction.VerificationCheck{{ID: "backup-status", Status: "passed"}}},
		append(codes, "backup-check-passed"))
}

// hostOutcome is the closed result of a host primitive: the Guard's own
// receipt (it reads the state back and answers success only when the verb's
// target state was reached) with the states before and after as closed codes,
// or the Guard's stable refusal or failure code.
// A refusal changed nothing; a failure may have.
func hostOutcome(profile primitives.Profile, sent dispatch, sendErr error) outcome {
	name := hostPrimitiveName(profile)
	failed := rilaction.RecoveryEvidence{Kind: "manual", Status: "manual-required"}
	if sendErr != nil || sent.result == nil {
		return closedOutcome(false, false, name, name, "", failed)
	}
	data, err := jobs.ParseHostOperationResult(sent.command, sent.result)
	if err == nil && data.Receipt != nil {
		return withCodes(outcome{succeeded: true, observed: true, recovery: rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"},
			checks: []rilaction.VerificationCheck{{ID: name, Status: "passed"}, {ID: "guard-readback", Status: "passed"}}}, append(data.Receipt.StateCodes(), name+"-succeeded"))
	}
	var refusal *jobs.HostOperationRefusal
	var failure *jobs.HostOperationFailure
	codes := []string{name + "-failed"}
	switch {
	case errors.As(err, &refusal):
		codes = append(codes, "guard-refused-"+strings.ReplaceAll(refusal.Code, "_", "-"))
	case errors.As(err, &failure):
		codes = append(codes, "guard-failed-"+strings.ReplaceAll(failure.Code, "_", "-"))
	}
	result := outcome{observed: true, recovery: failed, checks: []rilaction.VerificationCheck{{ID: name, Status: "failed"}}}
	if refusal != nil {
		// A refusal changed nothing: there is nothing to recover.
		result.recovery = rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}
	}
	return withCodes(result, codes)
}

// updateOutcome maps the node's upgrade transaction (the job result's
// jobs.UpgradeOutcomeResultField, when the normalizer reports one) into the
// closed result:
// an update that went back to the previous release recovered by itself; any
// other failure needs a person. The approved upgrade's outcome is recorded as
// the node's StackKits target exactly as the managed upgrade job records it.
func (d *StackKitDispatcher) updateOutcome(ctx context.Context, request rilaction.Request, sent dispatch, ok, observed bool, reason string) outcome {
	failed := rilaction.RecoveryEvidence{Kind: "manual", Status: "manual-required"}
	if !observed {
		return closedOutcome(false, false, "stackkit-upgrade", "service-update", reason, failed)
	}
	codes := []string{}
	result := "failed"
	if ok {
		result = "updated"
	}
	upgradeResult, failedPhase, home := jobs.StackKitUpgradeOutcomeDetail(sent.request, sent.result)
	if upgradeResult != "" {
		result = upgradeResult
	}
	if _, err := jobs.RecordStackKitsTarget(ctx, d.targets, request.ExecutionID, sent.request, sent.result); err != nil {
		codes = append(codes, "stackkit-target-unrecorded")
	}
	switch {
	case ok && result == "updated":
		return withCodes(outcome{succeeded: true, observed: true, recovery: rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"},
			checks: []rilaction.VerificationCheck{{ID: "stackkit-upgrade", Status: "passed"}}}, append(codes, "service-update-succeeded"))
	case result == "returned_to_previous_release":
		return withCodes(outcome{observed: true, recovery: rilaction.RecoveryEvidence{Kind: "manual", Status: "recovered"},
			checks: []rilaction.VerificationCheck{{ID: "previous-release-restored", Status: "passed"}, {ID: "stackkit-upgrade", Status: "failed"}}}, append(codes, "service-update-returned-to-previous-release"))
	default:
		recovery := failed
		if home == controlplane.StackKitsHomeUnchanged || jobs.StackKitRefusedBeforeChange(reason) {
			recovery = rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}
			codes = append(codes, "service-update-home-unchanged")
		} else if home == controlplane.StackKitsHomeUnfinished {
			codes = append(codes, "service-update-home-unfinished")
		}
		if phase := strings.ToLower(strings.TrimSpace(failedPhase)); upgradeFailedPhaseCodePattern.MatchString(phase) {
			codes = append(codes, "service-update-phase-"+strings.ReplaceAll(phase, "_", "-"))
		}
		failure := closedOutcome(false, true, "stackkit-upgrade", "service-update", reason, recovery)
		if result == "rollback_failed" {
			codes = append(codes, "service-update-rollback-failed")
		}
		return withCodes(failure, append(failure.codes, codes...))
	}
}

// serviceOutcome is the closed result of a managed start, stop or restart.
// As on the managed path, a start or restart is verified by StackKits before
// the measured state counts as changed (the verify reads only; it runs outside
// the admitted dispatch lock and carries no proof), and a start or stop
// projects its declared intent after the node's service evidence.
func (d *StackKitDispatcher) serviceOutcome(ctx context.Context, request rilaction.Request, profile primitives.Profile, sent dispatch, ok, observed bool, reason string) outcome {
	action := "service-" + profile.ApplicationAction
	failed := rilaction.RecoveryEvidence{Kind: "manual", Status: "manual-required"}
	if !ok {
		recovery := failed
		if jobs.StackKitRefusedBeforeChange(reason) {
			// A pre-change refusal left the service untouched.
			recovery = rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}
		}
		return closedOutcome(false, observed, action, action, reason, recovery)
	}
	restart := sent.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART
	if restart {
		parse := stackkitcommand.ParseServiceActionEvidence
		if sent.command.RilExecutionProof == nil {
			parse = stackkitcommand.ParseOwnerRestartEvidence
		}
		if _, err := parse(sent.command, sent.result); err != nil {
			return closedOutcome(false, false, action, action, "restart_receipt_invalid", failed)
		}
	}
	checks := []rilaction.VerificationCheck{{ID: action, Status: "passed"}}
	codes := []string{action + "-succeeded"}
	succeeded := true
	if sent.command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP {
		after, verified := d.verifyService(ctx, sent, request.ResolvedPlanHash, "-verify", false)
		if restart {
			before := sent.beforeRestart
			verified = verified && before.Offline && !after.Offline &&
				before.PlanHash == after.PlanHash && before.ApplyResultHash == after.ApplyResultHash &&
				before.EvidenceBundleHash == after.EvidenceBundleHash
		}
		checks = append(checks, rilaction.VerificationCheck{ID: "stackkit-verify", Status: checkStatus(verified)})
		if !verified {
			succeeded = false
			if restart {
				codes = []string{action + "-failed"}
			}
			codes = append(codes, "stackkit-verify-failed")
		}
	}
	if !restart {
		// The successful host effect is retained even when the aggregate
		// refuses a newer intent; Guard stays the observation authority.
		projected := sent.effects.ProjectServiceIntent(ctx, request.ExecutionID, sent.request, sent.intent, sent.command, sent.result) == nil
		checks = append(checks, rilaction.VerificationCheck{ID: "service-intent-projection", Status: checkStatus(projected)})
		if !projected {
			succeeded = false
			codes = append(codes, "service-intent-unprojected")
		}
	}
	result := outcome{succeeded: succeeded, observed: true, checks: checks, recovery: rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}}
	if !succeeded {
		result.recovery = failed
	}
	return withCodes(result, codes)
}

// applicationOutcome is the closed result of an adopted application's power
// action: the node's verified application receipt is projected onto the
// service aggregate under the retained binding's fence, as the managed
// application control job does. For a restart, it additionally runs the
// bounded read-only post-restart functional check and records its closed
// summary codes so AI Platform never closes an incident on a restart receipt
// alone.
func (d *StackKitDispatcher) applicationOutcome(ctx context.Context, request rilaction.Request, profile primitives.Profile, sent dispatch, ok, observed bool, reason string) outcome {
	projected := false
	if ok {
		projected = sent.effects.ProjectApplicationControl(ctx, request.ExecutionID, sent.request, sent.command, sent.result) == nil
	}
	return d.applicationOutcomeWithProjection(ctx, request, profile, sent, ok, observed, projected, reason)
}

func (d *StackKitDispatcher) applicationOutcomeWithProjection(ctx context.Context, request rilaction.Request, profile primitives.Profile, sent dispatch, ok, observed, projected bool, reason string) outcome {
	action := "application-" + profile.ApplicationAction
	restart := profile.ApplicationAction == "restart"
	failed := rilaction.RecoveryEvidence{Kind: "manual", Status: "manual-required"}
	if !ok {
		recovery := failed
		if jobs.StackKitRefusedBeforeChange(reason) {
			// A pre-change refusal left the service untouched.
			recovery = rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"}
		}
		res := closedOutcome(false, observed, action, action, reason, recovery)
		if restart {
			res = withCodes(res, append(res.codes, "functional-check-not-run"))
			// Only record a lost-reply readback lock if a command was actually
			// dispatched to Guard; pre-send refusals have no Guard reply to wait on.
			if !observed && sent.enqueued {
				if lockErr := d.recordAdoptedRestartLostReply(ctx, request, sent, reason); lockErr != nil {
					slog.Warn("adopted_ha_lost_reply_lock_failed", "card_id", request.ActionCardID, "error", loggedCause(lockErr))
				}
				d.dispatchAdoptedEscalation(ctx, request, sent, "restart_unresolved")
			} else if observed && !jobs.StackKitRefusedBeforeChange(reason) {
				d.dispatchAdoptedEscalation(ctx, request, sent, "restart_failed")
			}
		}
		return res
	}
	checks := []rilaction.VerificationCheck{
		{ID: action, Status: "passed"},
		{ID: "application-receipt-projection", Status: checkStatus(projected)},
	}
	codes := []string{action + "-succeeded"}
	if !projected {
		if restart {
			codes = append(codes, "functional-check-not-run")
			d.dispatchAdoptedEscalation(ctx, request, sent, "receipt_unprojected")
		}
		return withCodes(outcome{
			succeeded: false, observed: true, recovery: failed, checks: checks,
		}, append(codes, "application-receipt-unprojected"))
	}
	if restart {
		verdict := d.checkAdoptedApplicationFunctional(ctx, request, sent)
		settled, persistErr := d.recordAdoptedRestartOutcome(ctx, request, sent, verdict)
		if persistErr != nil {
			slog.Warn("adopted_ha_restart_receipt_persist_failed", "card_id", request.ActionCardID, "error", loggedCause(persistErr))
			if verdict.Status == "passed" {
				// Never report passed when the incident closure failed to persist durably.
				verdict = FunctionalCheckVerdict{
					Status:         "unknown",
					Classification: "persistence_failed",
					ReasonCode:     "incident_persistence_failed",
					SummaryCodes:   []string{"functional-check-unknown"},
					CheckedAt:      verdict.CheckedAt,
				}
			}
		} else if verdict.Status == incidents.FunctionalCheckPassed && d.incidents != nil &&
			(settled == nil || settled.EscalationPending || settled.Status != incidents.StatusClosed || settled.FunctionalCheckStatus != incidents.FunctionalCheckPassed) {
			// Never report passed unless durable incident closure actually completed.
			status := incidents.FunctionalCheckPending
			if settled != nil && settled.FunctionalCheckStatus != "" && settled.FunctionalCheckStatus != incidents.FunctionalCheckPassed {
				status = settled.FunctionalCheckStatus
			} else if settled == nil {
				status = incidents.FunctionalCheckUnknown
			}
			summaryCodes := []string{"functional-check-" + strings.ReplaceAll(status, "_", "-")}
			if status == incidents.FunctionalCheckPending {
				summaryCodes = append(summaryCodes, "ha-functional-unproven")
			}
			verdict = FunctionalCheckVerdict{
				Status: status, Classification: "unproven", ReasonCode: incidents.ReasonProofLapsed,
				SummaryCodes: summaryCodes, CheckedAt: verdict.CheckedAt,
			}
		}
		if verdict.Status == incidents.FunctionalCheckFailed {
			d.dispatchAdoptedEscalation(ctx, request, sent, "functional_check_failed")
		}
		codes = append(codes, verdict.SummaryCodes...)
		if verdict.Status == "passed" {
			checks = append(checks, rilaction.VerificationCheck{ID: "home-assistant-functional-check", Status: "passed"})
		}
	}
	return withCodes(outcome{
		succeeded: true, observed: true, recovery: rilaction.RecoveryEvidence{Kind: "none", Status: "not-required"},
		checks: checks,
	}, codes)
}

func (d *StackKitDispatcher) checkAdoptedApplicationFunctional(ctx context.Context, request rilaction.Request, sent dispatch) FunctionalCheckVerdict {
	now := d.nowUTC()
	if d.functionalChecker == nil {
		return FunctionalCheckVerdict{
			Status:         "not_run",
			Classification: "not_configured",
			ReasonCode:     "read_only_connection_unavailable",
			SummaryCodes:   []string{"functional-check-not-run", "ha-functional-not-configured"},
			CheckedAt:      now,
		}
	}
	target := AdoptedApplicationTarget{
		TenantID:    request.TenantID,
		OwnerID:     sent.request.OwnerID,
		StackID:     request.StackID,
		ServerID:    request.Target.SiteRef,
		ServiceID:   sent.request.ServiceID,
		ServiceKey:  primitives.InputValue(request.Inputs, primitives.InputRuntimeInstanceRef),
		ContainerID: primitives.InputValue(request.Inputs, primitives.InputApplicationRef),
		WorkerID:    request.Target.RuntimeInstanceRef,
	}
	verdict := d.functionalChecker.CheckAdoptedApplication(ctx, target)
	status := normalizeFunctionalCheckStatus(verdict.Status)
	if status == incidents.FunctionalCheckPassed && !verdict.CheckedAt.IsZero() && verdict.CheckedAt.Before(now) {
		return FunctionalCheckVerdict{
			Status:         incidents.FunctionalCheckPending,
			Classification: "unproven",
			ReasonCode:     "stale_functional_check",
			SummaryCodes:   []string{"functional-check-pending", "ha-functional-unproven"},
			CheckedAt:      now,
		}
	}
	verdict.Status = status
	if verdict.CheckedAt.IsZero() {
		verdict.CheckedAt = now
	}
	if len(verdict.SummaryCodes) == 0 {
		verdict.SummaryCodes = []string{"functional-check-" + strings.ReplaceAll(status, "_", "-")}
		if cls := sanitizeContractToken(verdict.Classification); cls != "" && cls != "passed" {
			verdict.SummaryCodes = append(verdict.SummaryCodes, "ha-functional-"+cls)
		}
	}
	return verdict
}

func (d *StackKitDispatcher) nowUTC() time.Time {
	if d != nil && d.now != nil {
		return d.now().UTC()
	}
	return time.Now().UTC()
}

func validateDispatcherAdoptedIncident(
	inc *incidents.Incident,
	request rilaction.Request,
	sent dispatch,
	owner string,
	byServiceFallback bool,
) (bool, error) {
	if inc == nil {
		return false, nil
	}
	wantOwner := strings.TrimSpace(owner)
	sentOwner := strings.TrimSpace(sent.request.OwnerID)
	if wantOwner != "" && sentOwner != "" && wantOwner != sentOwner {
		return false, incidents.ErrInstallationMismatch
	}
	if wantOwner == "" {
		wantOwner = sentOwner
	}
	return incidents.ValidateLookupTarget(inc, incidents.LookupTarget{
		TenantID:          request.TenantID,
		OwnerSubjectID:    wantOwner,
		ServerID:          request.Target.SiteRef,
		ServiceID:         sent.request.ServiceID,
		ServiceControlKey: primitives.InputValue(request.Inputs, primitives.InputRuntimeInstanceRef),
		ContainerID:       primitives.InputValue(request.Inputs, primitives.InputApplicationRef),
		ByServiceFallback: byServiceFallback,
	})
}

func (d *StackKitDispatcher) lookupAdoptedIncident(ctx context.Context, request rilaction.Request, sent dispatch) (*incidents.Incident, error) {
	return d.lookupAdoptedIncidentWithOwner(ctx, request, sent, sent.request.OwnerID)
}

func (d *StackKitDispatcher) lookupAdoptedIncidentWithOwner(ctx context.Context, request rilaction.Request, sent dispatch, owner string) (*incidents.Incident, error) {
	if d == nil || d.incidents == nil {
		return nil, nil
	}
	inc, err := d.incidents.FindByActionCard(ctx, request.TenantID, request.ActionCardID)
	if err == nil && inc != nil {
		ok, matchErr := validateDispatcherAdoptedIncident(inc, request, sent, owner, false)
		if matchErr != nil {
			return nil, matchErr
		}
		if ok {
			return inc, nil
		}
	}
	if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
		return nil, err
	}
	return d.lookupAdoptedIncidentByTarget(ctx, request, sent, owner)
}

func (d *StackKitDispatcher) lookupAdoptedIncidentByTarget(ctx context.Context, request rilaction.Request, sent dispatch, owner string) (*incidents.Incident, error) {
	containerID := strings.TrimSpace(primitives.InputValue(request.Inputs, primitives.InputApplicationRef))
	serviceID := strings.TrimSpace(sent.request.ServiceID)
	if key := incidents.AdoptedHAIncidentKey(request.Target.SiteRef, serviceID, containerID); key != "" {
		inc, err := d.incidents.Get(ctx, request.TenantID, key)
		if err == nil && inc != nil {
			ok, matchErr := validateDispatcherAdoptedIncident(inc, request, sent, owner, false)
			if matchErr != nil {
				return nil, matchErr
			}
			if ok {
				return inc, nil
			}
		}
		if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
			return nil, err
		}
	}
	refs := []struct {
		ref               string
		byServiceFallback bool
	}{
		{ref: containerID, byServiceFallback: false},
		{ref: serviceID, byServiceFallback: true},
	}
	for _, entry := range refs {
		if entry.ref == "" {
			continue
		}
		inc, err := d.incidents.FindByServerService(ctx, request.TenantID, request.Target.SiteRef, entry.ref)
		if err == nil && inc != nil {
			ok, matchErr := validateDispatcherAdoptedIncident(inc, request, sent, owner, entry.byServiceFallback)
			if matchErr != nil {
				return nil, matchErr
			}
			if ok {
				return inc, nil
			}
		}
		if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
			return nil, err
		}
	}
	return nil, nil
}

const (
	adoptedDispatcherGatewayTimeout    = 3 * time.Second
	adoptedDispatcherEscalationTimeout = 5 * time.Second
)

func adoptedDispatcherEvidenceSinkRef(incidentKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(incidentKey)))
	return "evidence:service-action/adopted-ha-" + hex.EncodeToString(sum[:16])
}

func safeDispatcherEscalationSummary(reason string) string {
	switch reason {
	case "functional_check_failed":
		return "Adopted Home Assistant post-restart functional check failed; human intervention required."
	case "restart_failed":
		return "Adopted Home Assistant restart failed; human intervention required."
	case "restart_unresolved":
		return "Adopted Home Assistant restart outcome unresolved; human intervention required."
	case "receipt_unprojected":
		return "Adopted Home Assistant restart receipt could not be projected; human intervention required."
	case "incident_recurrence":
		return "Adopted Home Assistant incident recurred after prior recovery; human intervention required."
	default:
		return "Adopted Home Assistant incident requires human intervention."
	}
}

func (d *StackKitDispatcher) ensurePendingEscalationRecovered(
	ctx context.Context,
	inc *incidents.Incident,
	request rilaction.Request,
	owner, serviceID, controlKey, containerID string,
) error {
	if inc == nil || !inc.Active() {
		return nil
	}
	needsRecovery := inc.EscalationPending || (inc.RecurrenceCount > 0 && strings.TrimSpace(inc.EscalationID) == "")
	if !needsRecovery {
		return nil
	}
	if !d.requireGatewayAdoptedEligibility && d.adoptedEscalator == nil {
		return nil
	}
	if d.adoptedEscalator == nil {
		return fmt.Errorf("%w: gateway adopted-HA escalation authority unavailable", actions.ErrAdmissionUnavailable)
	}
	reason := strings.TrimSpace(inc.EscalationReason)
	if reason == "" && inc.RecurrenceCount > 0 {
		reason = "incident_recurrence"
	}
	escOwner := strings.TrimSpace(inc.OwnerSubjectID)
	if escOwner == "" {
		escOwner = strings.TrimSpace(owner)
	}
	escTenant := strings.TrimSpace(inc.TenantID)
	if escTenant == "" {
		escTenant = strings.TrimSpace(request.TenantID)
	}
	escServiceID := strings.TrimSpace(inc.ServiceID)
	if escServiceID == "" {
		escServiceID = strings.TrimSpace(serviceID)
	}
	escContainer := strings.TrimSpace(inc.ContainerID)
	if escContainer == "" {
		escContainer = containerID
	}
	req := guardreach.RILIncidentEscalationOpenRequest{
		IncidentKey:       strings.TrimSpace(inc.IncidentKey),
		EpisodeID:         strings.TrimSpace(inc.EpisodeID),
		ServerID:          strings.TrimSpace(inc.ServerID),
		ServiceID:         escServiceID,
		ServiceControlKey: incidents.CanonicalEscalationServiceControlKey(inc, controlKey),
		ContainerID:       escContainer,
		ActionCardID:      incidents.CanonicalEscalationActionCardID(inc, ""),
		Summary:           safeDispatcherEscalationSummary(reason),
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoptedDispatcherEscalationTimeout)
	defer cancel()
	res, err := d.adoptedEscalator.OpenRILIncidentEscalation(callCtx, escOwner, escTenant, req)
	if err != nil {
		return fmt.Errorf("%w: pending adopted-HA escalation dispatch failed: %w", actions.ErrAdmissionUnavailable, err)
	}
	if d.incidents != nil {
		_, _ = d.incidents.RecordEscalationDispatched(callCtx, escTenant, req.IncidentKey, incidents.EscalationDispatchedUpdate{
			EpisodeID:         req.EpisodeID,
			EscalationID:      res.Escalation.EscalationID,
			ActionCardID:      req.ActionCardID,
			ServiceControlKey: req.ServiceControlKey,
			DispatchedAt:      d.nowUTC(),
		})
	}
	if res.Escalation.RetryInterlocked {
		return actions.ErrRetryInterlocked
	}
	return nil
}

func (d *StackKitDispatcher) checkAdoptedRestartEligibility(
	ctx context.Context,
	request rilaction.Request,
	profile primitives.Profile,
	sent dispatch,
	owner string,
) error {
	containerID := strings.TrimSpace(primitives.InputValue(request.Inputs, primitives.InputApplicationRef))
	if d == nil || profile.ApplicationAction != "restart" || containerID == "" {
		return nil
	}
	if !d.requireGatewayAdoptedEligibility && d.adoptedEligibility == nil && d.adoptedEscalator == nil {
		return nil
	}
	controlKey := strings.TrimSpace(primitives.InputValue(request.Inputs, primitives.InputRuntimeInstanceRef))
	var inc *incidents.Incident
	if d.incidents != nil {
		var incErr error
		inc, incErr = d.lookupAdoptedIncidentWithOwner(ctx, request, sent, owner)
		if incErr != nil {
			return fmt.Errorf("%w: adopted incident lookup failed: %w", actions.ErrAdmissionUnavailable, incErr)
		}
		if err := d.ensurePendingEscalationRecovered(ctx, inc, request, owner, sent.request.ServiceID, controlKey, containerID); err != nil {
			return err
		}
	}
	if !d.requireGatewayAdoptedEligibility && d.adoptedEligibility == nil {
		return nil
	}
	if d.adoptedEligibility == nil {
		return fmt.Errorf("%w: gateway adopted-HA eligibility authority unavailable", actions.ErrAdmissionUnavailable)
	}
	target := guardreach.AdoptedRestartEligibilityTarget{
		ServerID:          strings.TrimSpace(request.Target.SiteRef),
		ServiceID:         strings.TrimSpace(sent.request.ServiceID),
		ServiceControlKey: controlKey,
		ContainerID:       containerID,
	}
	if sink := strings.TrimSpace(request.EvidenceSinkRef); strings.HasPrefix(sink, "evidence:service-action/adopted-ha-") {
		target.EvidenceSinkRef = sink
	}
	if inc != nil {
		if sid := strings.TrimSpace(inc.ServiceID); sid != "" {
			target.ServiceID = sid
		}
		if key := strings.TrimSpace(inc.IncidentKey); key != "" {
			target.IncidentKey = key
			if target.EvidenceSinkRef == "" {
				target.EvidenceSinkRef = adoptedDispatcherEvidenceSinkRef(key)
			}
		}
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > adoptedDispatcherGatewayTimeout {
		callCtx, cancel = context.WithTimeout(ctx, adoptedDispatcherGatewayTimeout)
		defer cancel()
	}
	eligible, err := d.adoptedEligibility.AdoptedRestartEligible(callCtx, owner, request.TenantID, target)
	if err != nil {
		var denial *guardreach.GatewayError
		if errors.As(err, &denial) {
			if denial.Status == http.StatusConflict {
				if denial.ReasonCode == "ril_escalation_ack_required" {
					return actions.ErrRetryInterlocked
				}
				return actions.ErrCardConflict
			}
			if denial.Status == http.StatusForbidden && denial.ReasonCode == "ril_recovery_owner_denied" {
				return actions.ErrExecutionAdmission
			}
		}
		return fmt.Errorf("%w: gateway adopted-HA eligibility check failed: %w", actions.ErrAdmissionUnavailable, err)
	}
	if !eligible {
		return actions.ErrRestartNotEligible
	}
	return nil
}

func (d *StackKitDispatcher) dispatchAdoptedEscalation(ctx context.Context, request rilaction.Request, sent dispatch, reason string) {
	if d == nil || (!d.requireGatewayAdoptedEligibility && d.adoptedEscalator == nil) {
		return
	}
	containerID := strings.TrimSpace(primitives.InputValue(request.Inputs, primitives.InputApplicationRef))
	if containerID == "" {
		return
	}
	// Detach BEFORE incident lookup so a caller cancellation (e.g. lost reply)
	// never aborts the incident read, durable pending mark, or Gateway dispatch.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoptedDispatcherEscalationTimeout)
	defer cancel()

	inc, err := d.lookupAdoptedIncident(callCtx, request, sent)
	if err != nil || inc == nil {
		return
	}
	owner := strings.TrimSpace(inc.OwnerSubjectID)
	if owner == "" {
		owner = strings.TrimSpace(sent.request.OwnerID)
	}
	tenant := strings.TrimSpace(inc.TenantID)
	if tenant == "" {
		tenant = strings.TrimSpace(request.TenantID)
	}
	serviceID := strings.TrimSpace(inc.ServiceID)
	if serviceID == "" {
		serviceID = strings.TrimSpace(sent.request.ServiceID)
	}
	incContainer := strings.TrimSpace(inc.ContainerID)
	if incContainer == "" {
		incContainer = containerID
	}
	controlKey := incidents.CanonicalEscalationServiceControlKey(inc, primitives.InputValue(request.Inputs, primitives.InputRuntimeInstanceRef))
	actionCardID := incidents.CanonicalEscalationActionCardID(inc, request.ActionCardID)
	now := d.nowUTC()

	if d.incidents != nil && inc.Active() {
		if updated, markErr := d.incidents.MarkEscalationPending(callCtx, tenant, strings.TrimSpace(inc.IncidentKey), incidents.EscalationPendingUpdate{
			EpisodeID:         strings.TrimSpace(inc.EpisodeID),
			Reason:            reason,
			ActionCardID:      actionCardID,
			ServiceControlKey: controlKey,
			ObservedAt:        now,
		}); markErr == nil && updated != nil {
			inc = updated
			controlKey = incidents.CanonicalEscalationServiceControlKey(inc, controlKey)
			actionCardID = incidents.CanonicalEscalationActionCardID(inc, actionCardID)
		} else if markErr != nil {
			slog.Warn("adopted_ha_escalation_pending_persist_failed",
				"incident_key", inc.IncidentKey,
				"episode_id", inc.EpisodeID,
				"reason", reason,
				"error", loggedCause(markErr))
		}
	}
	if d.adoptedEscalator == nil {
		return
	}
	req := guardreach.RILIncidentEscalationOpenRequest{
		IncidentKey:       strings.TrimSpace(inc.IncidentKey),
		EpisodeID:         strings.TrimSpace(inc.EpisodeID),
		ServerID:          strings.TrimSpace(inc.ServerID),
		ServiceID:         serviceID,
		ServiceControlKey: controlKey,
		ContainerID:       incContainer,
		ActionCardID:      actionCardID,
		Summary:           safeDispatcherEscalationSummary(reason),
	}
	res, escErr := d.adoptedEscalator.OpenRILIncidentEscalation(callCtx, owner, tenant, req)
	if escErr != nil {
		slog.Warn("adopted_ha_escalation_dispatch_failed",
			"incident_key", req.IncidentKey,
			"episode_id", req.EpisodeID,
			"reason", reason,
			"error", loggedCause(escErr))
		return
	}
	if d.incidents != nil {
		if _, recErr := d.incidents.RecordEscalationDispatched(callCtx, tenant, req.IncidentKey, incidents.EscalationDispatchedUpdate{
			EpisodeID:         req.EpisodeID,
			EscalationID:      res.Escalation.EscalationID,
			ActionCardID:      req.ActionCardID,
			ServiceControlKey: req.ServiceControlKey,
			DispatchedAt:      d.nowUTC(),
		}); recErr != nil {
			slog.Warn("adopted_ha_escalation_dispatched_persist_failed",
				"incident_key", req.IncidentKey,
				"episode_id", req.EpisodeID,
				"error", loggedCause(recErr))
		}
	}
}

func (d *StackKitDispatcher) recordAdoptedRestartStarted(ctx context.Context, request rilaction.Request, profile primitives.Profile, sent dispatch, startedAt time.Time) error {
	if d == nil || d.incidents == nil || profile.ApplicationAction != "restart" ||
		primitives.InputValue(request.Inputs, primitives.InputApplicationRef) == "" {
		return nil
	}
	// No admission before this one sees a case that ends while the decision is
	// made, and the request is only dated after it. So the card itself is
	// compared here, last of all: an active case is then taken under its lock,
	// which refuses when it ended in between.
	if d.authority == nil {
		return fmt.Errorf("adopted restart preparation unavailable")
	}
	preparedAt, err := d.authority.CardPreparedAt(ctx, request)
	if err != nil || preparedAt.IsZero() {
		return fmt.Errorf("adopted restart preparation unavailable: %w", errors.Join(err, actions.ErrExecutionAdmission))
	}
	inc, err := d.lookupAdoptedIncident(ctx, request, sent)
	if err != nil {
		return fmt.Errorf("adopted incident lookup failed: %w", err)
	}
	if incidents.RestartObsolete(inc, request.ActionCardID, preparedAt) {
		return fmt.Errorf("adopted incident ended before this restart began: %w", incidents.ErrIncidentClosed)
	}
	if inc == nil || !inc.Active() {
		return nil
	}
	if allowErr := incidents.CheckInterventionAllowed(inc, request.ActionCardID); allowErr != nil {
		return fmt.Errorf("adopted incident lock refused restart: %w", allowErr)
	}
	_, err = d.incidents.MarkExecutionStarted(ctx, request.TenantID, inc.IncidentKey, incidents.CardExecutionRef{
		EpisodeID: inc.EpisodeID, CardID: request.ActionCardID, ExecutionID: request.ExecutionID,
	}, startedAt.UTC())
	if err != nil {
		return fmt.Errorf("adopted incident start persistence failed: %w", err)
	}
	return nil
}

func (d *StackKitDispatcher) releaseAdoptedRestartNotDispatched(ctx context.Context, request rilaction.Request, profile primitives.Profile, sent dispatch) {
	if d == nil || d.incidents == nil || profile.ApplicationAction != "restart" ||
		primitives.InputValue(request.Inputs, primitives.InputApplicationRef) == "" {
		return
	}
	// Detach from caller cancellation with a bounded timeout so an already-canceled
	// request still releases the undispatched card/execution binding durably.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	inc, err := d.lookupAdoptedIncident(cleanupCtx, request, sent)
	if err != nil || inc == nil || !inc.Active() || inc.ActionCardID != request.ActionCardID {
		return
	}
	now := d.nowUTC()
	if inc.RestartStartedAt != nil && now.Before(*inc.RestartStartedAt) {
		now = inc.RestartStartedAt.UTC()
	}
	if _, settleErr := d.incidents.SettleReadback(cleanupCtx, request.TenantID, inc.IncidentKey, incidents.ReadbackOutcome{
		EpisodeID:     inc.EpisodeID,
		GuardState:    incidents.ReadbackStateNotApplied,
		SettledCardID: request.ActionCardID,
		ExecutionID:   request.ExecutionID,
		Summary:       "command_cancelled_before_dispatch",
	}, now); settleErr != nil {
		slog.Warn("adopted_ha_pre_dispatch_release_failed", "card_id", request.ActionCardID, "error", loggedCause(settleErr))
	}
}

func (d *StackKitDispatcher) recordAdoptedRestartLostReply(ctx context.Context, request rilaction.Request, sent dispatch, reason string) error {
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoptedDispatcherEscalationTimeout)
	defer cancel()
	inc, err := d.lookupAdoptedIncident(callCtx, request, sent)
	if err != nil {
		return err
	}
	if inc == nil || !inc.Active() {
		return nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "service_action_unresolved"
	}
	_, err = d.incidents.RecordLostReply(callCtx, request.TenantID, inc.IncidentKey, incidents.CardExecutionRef{
		EpisodeID: inc.EpisodeID, CardID: request.ActionCardID, ExecutionID: request.ExecutionID,
	}, reason, d.nowUTC())
	return err
}

func (d *StackKitDispatcher) recordAdoptedRestartOutcome(ctx context.Context, request rilaction.Request, sent dispatch, verdict FunctionalCheckVerdict) (*incidents.Incident, error) {
	inc, err := d.lookupAdoptedIncident(ctx, request, sent)
	if err != nil {
		return nil, err
	}
	if inc == nil || !inc.Active() {
		return nil, nil
	}
	at := verdict.CheckedAt
	if at.IsZero() {
		at = d.nowUTC()
	}
	return d.incidents.RecordRestartReceipt(ctx, request.TenantID, inc.IncidentKey, incidents.FunctionalCheckUpdate{
		EpisodeID: inc.EpisodeID, CardID: request.ActionCardID, ExecutionID: request.ExecutionID,
		Status: verdict.Status, Summary: verdict.ReasonCode, CheckedAt: at.UTC(), Proof: verdict.Proof,
	})
}

func normalizeFunctionalCheckStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "not_run", "pending", "running", "passed", "failed", "unknown":
		return strings.ToLower(strings.TrimSpace(status))
	default:
		return "unknown"
	}
}

func sanitizeContractToken(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	return strings.Trim(b.String(), "-")
}

func (d *StackKitDispatcher) verifyService(ctx context.Context, sent dispatch, planHash, suffix string, beforeRestart bool) (stackkitcommand.VerifyPlanEvidence, bool) {
	var empty stackkitcommand.VerifyPlanEvidence
	verifyRequest := sent.request
	verifyRequest.Operation = jobs.StackKitLifecycleVerify
	verifyRequest.OwnerApproved = false
	verifyRequest.ServiceID, verifyRequest.DurableJobID, verifyRequest.ServiceActionDigest = "", "", ""
	restart := sent.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART
	if restart {
		if planHash == "" {
			return empty, false
		}
		verifyRequest.ServiceKey = ""
		verifyRequest.Offline = beforeRestart
	}
	command, err := jobs.StackKitLifecycleCommand(sent.command.CommandId+suffix, verifyRequest, sent.release)
	if err != nil {
		return empty, false
	}
	if restart {
		command.ExpectedPlanHash = planHash
		if deadline, ok := ctx.Deadline(); ok && beforeRestart {
			// A check nobody waits for any more must not hold the home.
			command.TimeoutSeconds = min(command.TimeoutSeconds, int32(time.Until(deadline)/time.Second)+1)
		}
		if err := stackkitcommand.ValidateCommand(command); err != nil {
			return empty, false
		}
	}
	result, err := jobs.SendStackKitCommandBoundedForTenant(ctx, d.sender, verifyRequest.TenantID, sent.worker, command)
	if err != nil || stackkitcommand.ValidateResult(result, command) != nil || !result.Success {
		return empty, false
	}
	if !restart {
		return empty, true
	}
	if !proto.Equal(command.Release, sent.command.Release) {
		return empty, false
	}
	evidence, err := stackkitcommand.ParseVerifyPlanEvidence(command, result)
	return evidence, err == nil
}
