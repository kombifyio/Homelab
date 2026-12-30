// Package jobs provides async job processing for kombifyHomelab.
// This file contains the drift detection job handler for Sprint 6.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/safeconv"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Drift detection step IDs for frontend task tracking.
const (
	StepDriftValidate       = "drift_validate"
	StepDriftInitialize     = "drift_initialize"
	StepDriftCheckStacks    = "drift_check_stacks"
	StepDriftCollectResults = "drift_collect_results"
	StepDriftNotify         = "drift_notify"
)

// DriftStatus represents the drift status of a stack.
type DriftStatus string

const (
	DriftStatusInSync   DriftStatus = "in_sync"
	DriftStatusDrifted  DriftStatus = "drifted"
	DriftStatusFailed   DriftStatus = "failed"
	DriftStatusChecking DriftStatus = "checking"
	DriftStatusUnknown  DriftStatus = "unknown"
)

// ResourceChange represents a single drifted StackKits subject.
type ResourceChange struct {
	Address      string                  `json:"address"`
	ResourceType string                  `json:"resource_type"`
	Name         string                  `json:"name"`
	Action       string                  `json:"action"`
	Before       map[string]interface{}  `json:"before,omitempty"`
	After        map[string]interface{}  `json:"after,omitempty"`
	Changes      map[string]ChangeDetail `json:"changes,omitempty"`
}

// ChangeDetail represents a single field change.
type ChangeDetail struct {
	From interface{} `json:"from"`
	To   interface{} `json:"to"`
}

// DriftCheckResult contains the complete result of a drift detection run.
type DriftCheckResult struct {
	StackID           string           `json:"stack_id"`
	Status            DriftStatus      `json:"status"`
	AffectedCount     int              `json:"affected_count"`
	AffectedResources []ResourceChange `json:"affected_resources"`
	PlanSummary       PlanSummary      `json:"plan_summary"`
	CheckedAt         time.Time        `json:"checked_at"`
	DurationMs        int64            `json:"duration_ms"`
	TriggerType       string           `json:"trigger_type"`
	ErrorMessage      string           `json:"error_message,omitempty"`
	ErrorDetails      string           `json:"error_details,omitempty"`
}

// PlanSummary contains a summary of planned changes.
type PlanSummary struct {
	ToCreate  int `json:"to_create"`
	ToUpdate  int `json:"to_update"`
	ToDelete  int `json:"to_delete"`
	Unchanged int `json:"unchanged"`
}

// DriftServerReader reads the Guard connection observed by the control plane.
type DriftServerReader interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}

// DriftCheckConfig holds configuration for drift detection operations. Drift
// runs on the managed node through the typed StackKits command channel; the
// control plane never executes a local StackKits CLI for a managed deployment.
type DriftCheckConfig struct {
	Sender           StackKitCommandSender
	AdvancedIssuer   AdvancedIssuer
	DetectTimeout    time.Duration
	ReconcileTimeout time.Duration
	releaseResolver  func() (*stackkitrelease.Release, error)
	lifecycle        StackKitLifecycleConfig
	federationLinks  FederationLinkReader
	servers          DriftServerReader
}

// DefaultDriftCheckConfig returns a default configuration.
func DefaultDriftCheckConfig() *DriftCheckConfig {
	return &DriftCheckConfig{DetectTimeout: stackKitReadCommandTimeout, ReconcileTimeout: stackKitWriteCommandTimeout}
}

func normalizeDriftCheckConfig(cfg *DriftCheckConfig) *DriftCheckConfig {
	if cfg == nil {
		return DefaultDriftCheckConfig()
	}
	if cfg.DetectTimeout <= 0 {
		cfg.DetectTimeout = stackKitReadCommandTimeout
	}
	if cfg.ReconcileTimeout <= 0 {
		cfg.ReconcileTimeout = stackKitWriteCommandTimeout
	}
	return cfg
}

// driftLifecycleRequest reads the managed node binding the orchestrator
// resolved into the drift job and the pinned release.
func driftLifecycleRequest(ctx context.Context, cfg *DriftCheckConfig, job *Job, operation string) (StackKitLifecycleRequest, *stackkitrelease.Release, error) {
	if cfg.Sender == nil {
		return StackKitLifecycleRequest{}, nil, fmt.Errorf("typed StackKits dispatcher is not configured")
	}
	payload := make(map[string]interface{}, len(job.Payload)+2)
	for key, value := range job.Payload {
		payload[key] = value
	}
	payload["operation"] = operation
	payload["owner_approved"] = operation == StackKitLifecycleDriftReconcile
	request, err := stackKitLifecycleRequestFromJob(&Job{TargetID: job.TargetID, Payload: payload})
	if err != nil {
		return StackKitLifecycleRequest{}, nil, fmt.Errorf("drift requires an enrolled StackKits agent bound to the stack: %w", err)
	}
	resolve := cfg.releaseResolver
	if resolve == nil {
		resolve = func() (*stackkitrelease.Release, error) {
			return TargetStackKitReleaseForStack(ctx, request.TenantID, request.StackID)
		}
	}
	release, err := resolve()
	if err == nil && release == nil {
		err = fmt.Errorf("pinned published StackKits release is not configured")
	}
	if err != nil {
		return StackKitLifecycleRequest{}, nil, err
	}
	return request, release, nil
}

// detectManagedStackKitDrift runs DRIFT_DETECT on the managed node.
func detectManagedStackKitDrift(ctx context.Context, cfg *DriftCheckConfig, job *Job) (stackkitcommand.DriftReport, error) {
	request, release, err := driftLifecycleRequest(ctx, cfg, job, StackKitLifecycleDriftDetect)
	if err != nil {
		return stackkitcommand.DriftReport{}, err
	}
	command, err := stackKitLifecycleCommand(job.ID+"-drift_detect", request, *release)
	if err != nil {
		return stackkitcommand.DriftReport{}, err
	}
	command.TimeoutSeconds = safeconv.Int64ToInt32(int64(cfg.DetectTimeout / time.Second))
	// Every Homelab-managed deployment runs Advanced Mode: drift is
	// detected per Terramate stack, never in Standard mode.
	command.DriftMode = agentpb.StackKitDriftMode_STACKKIT_DRIFT_MODE_ADVANCED
	result, err := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, request.TenantID, request.AgentID, command)
	if err != nil {
		return stackkitcommand.DriftReport{}, fmt.Errorf("typed StackKits drift detect dispatch failed: %w", err)
	}
	if result == nil || !result.Success {
		if failure := typedStackKitFailureFromResult(result); storedPlanNeedsRollout(failure.ReasonCode) || failure.ReasonCode == stackKitReasonPrivilegedRouteOwnerDecision {
			return stackkitcommand.DriftReport{}, &StackKitLifecycleFailedError{Operation: StackKitLifecycleDriftDetect, Failure: failure}
		}
		return stackkitcommand.DriftReport{}, fmt.Errorf("StackKits drift detect failed: %s", strings.TrimSpace(result.GetStderr()))
	}
	report, err := stackkitcommand.ParseDriftReport(command, result)
	if err != nil {
		return stackkitcommand.DriftReport{}, err
	}
	if report.GenerationTarget != advancedGenerationTarget {
		return stackkitcommand.DriftReport{}, fmt.Errorf("drift report is from generation target %q, not the Advanced %q target; re-run the rollout so the deployment runs Advanced Mode", report.GenerationTarget, advancedGenerationTarget)
	}
	return report, nil
}

// advancedGenerationTarget is the StackKits generation target of Advanced
// Mode; its drift report carries one entry per Terramate stack.
const advancedGenerationTarget = "terramate"

// DriftCheckHandler creates a job handler for StackKits drift detection.
func DriftCheckHandler(cfg *DriftCheckConfig) JobHandler {
	cfg = normalizeDriftCheckConfig(cfg)

	return func(ctx context.Context, job *Job, q *Queue) error {
		startTime := time.Now()

		job.setStep(StepDriftValidate)
		q.UpdateProgress(job.ID, 5, "Validating stack for drift check...")

		stackID := job.TargetID
		if stackID == "" {
			return wrapDriftError(StepDriftValidate, "missing stack_id",
				"The drift check request did not include a stack ID.")
		}

		triggerType := "manual"
		if tt, ok := job.Payload["trigger_type"].(string); ok && tt != "" {
			triggerType = tt
		}

		q.UpdateProgress(job.ID, 10, "Stack validated")

		job.setStep(StepDriftInitialize)
		q.UpdateProgress(job.ID, 20, "Preparing StackKits drift detect...")

		job.setStep(StepDriftCheckStacks)
		q.UpdateProgress(job.ID, 30, "Running StackKits drift detect...")

		report, err := detectManagedStackKitDrift(ctx, cfg, job)

		result := &DriftCheckResult{
			StackID:     stackID,
			CheckedAt:   time.Now(),
			TriggerType: triggerType,
			DurationMs:  time.Since(startTime).Milliseconds(),
		}

		if err != nil {
			result.Status = DriftStatusFailed
			result.ErrorMessage, result.ErrorDetails = driftDetectFailure(ctx, err, cfg.DetectTimeout)
			q.UpdateProgress(job.ID, 50, fmt.Sprintf("Drift check failed: %s", result.ErrorMessage))
		} else if report.Status == "drifted" {
			result.Status = DriftStatusDrifted
			result.AffectedResources = resourceChangesFromDriftReport(report)
			result.AffectedCount = len(result.AffectedResources)
			result.PlanSummary = summarizeDriftSubjects(report)
			q.UpdateProgress(job.ID, 60, "Analyzing drift results...")
		} else if report.Status == "unknown" {
			result.Status = DriftStatusUnknown
			result.AffectedResources = resourceChangesFromDriftReport(report)
			result.AffectedCount = len(result.AffectedResources)
			result.PlanSummary = summarizeDriftSubjects(report)
		} else {
			result.Status = DriftStatusInSync
			result.PlanSummary = summarizeDriftSubjects(report)
			q.UpdateProgress(job.ID, 60, "Analyzing drift results...")
		}

		job.setStep(StepDriftCollectResults)
		q.UpdateProgress(job.ID, 70, "Collecting detailed results...")
		q.UpdateProgress(job.ID, 85, "Results collected")

		job.setStep(StepDriftNotify)
		q.UpdateProgress(job.ID, 90, "Finalizing drift check...")

		result.DurationMs = time.Since(startTime).Milliseconds()
		resultJSON, _ := json.Marshal(result)
		job.replaceResult(map[string]interface{}{
			"drift_result": json.RawMessage(resultJSON),
			"status":       string(result.Status),
			"stack_id":     stackID,
			"checked_at":   result.CheckedAt,
			"duration_ms":  result.DurationMs,
			"drift_report": driftReportMap(report),
		})
		switch result.Status {
		case DriftStatusDrifted:
			q.recordJobOutcome(job, outcome.Decision{
				Status: outcome.StatusDegraded, ReasonCode: "runtime_drift_detected",
				Capability: "homelab.runtime.drift", Retryable: false,
				UserGuidance: &outcome.Guidance{
					Title: "Infrastructure drift was detected",
					Body:  "The observed StackKit state differs from the resolved plan. Review the affected subjects before starting reconciliation.",
					NextSteps: []outcome.Step{{
						ID: "review-drift", Label: "Review the affected subjects and reconciliation plan", Kind: "handoff",
					}},
				},
				SupportContext: map[string]any{"stack_id": stackID, "affected_count": result.AffectedCount},
			})
		case DriftStatusInSync:
			q.recordJobOutcome(job, jobAvailableOutcome(job))
		}

		var statusMsg string
		switch result.Status {
		case DriftStatusInSync:
			statusMsg = "Infrastructure is in sync - no drift detected"
		case DriftStatusDrifted:
			statusMsg = fmt.Sprintf("Drift detected: %d subject(s) changed", result.AffectedCount)
		case DriftStatusFailed:
			statusMsg = fmt.Sprintf("Drift check failed: %s", result.ErrorMessage)
		default:
			statusMsg = "Drift check completed"
		}

		q.UpdateProgress(job.ID, 100, statusMsg)

		if result.Status == DriftStatusFailed {
			// A saved Plan the node's CLI refuses fails every later check the
			// same way: report the typed refusal with its rollout guidance
			// instead of a transient error.
			var refused *StackKitLifecycleFailedError
			if errors.As(err, &refused) {
				return NewPermanentError(refused)
			}
			failure := wrapDriftError(StepDriftCheckStacks, result.ErrorMessage, result.ErrorDetails)
			if serverNeverAsked(err) {
				// The server is off or not connected: the home shows the failed
				// check, but it is no fault of Homelab (expected_server_state.go).
				return &expectedServerStateError{Err: failure}
			}
			observeDriftLinkFailure(ctx, cfg, job, result.ErrorDetails)
			return failure
		}
		return nil
	}
}

// driftDetectFailure names a failed drift detect for the owner and for the
// error report. A detect that ran out of time says whether the server never
// took the command (off or not connected) or took it and gave no answer, and
// keeps the original cause, which the generic timeout text used to hide.
func driftDetectFailure(ctx context.Context, err error, timeout time.Duration) (message, details string) {
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "Drift check failed", err.Error()
	}
	if serverNeverAsked(err) {
		return "Drift check could not reach the server",
			fmt.Sprintf("The server did not take the drift check within %v; it is switched off or not connected: %v", timeout, err)
	}
	return "Drift check timed out",
		fmt.Sprintf("Operation exceeded %v timeout: %v", timeout, err)
}

// DriftResolveHandler reconciles drift of a managed deployment in Advanced
// Mode only: Core creates a change set for the workspace StackSpec and
// dispatches drift.reconcile.advanced through the managed node's Agent, each
// with its own capability. Standard reconcile is never dispatched.
func DriftResolveHandler(cfg *DriftCheckConfig) JobHandler {
	cfg = normalizeDriftCheckConfig(cfg)

	return func(ctx context.Context, job *Job, q *Queue) error {
		startTime := time.Now()

		job.setStep(StepDriftValidate)
		q.UpdateProgress(job.ID, 10, "Validating stack for drift resolution...")

		stackID := job.TargetID
		if stackID == "" {
			return wrapDriftError(StepDriftValidate, "missing stack_id",
				"The drift resolution request did not include a stack ID.")
		}

		job.setStep(StepDriftInitialize)
		q.UpdateProgress(job.ID, 20, "Preparing StackKits Advanced drift reconcile...")
		request, release, err := driftLifecycleRequest(ctx, cfg, job, StackKitLifecycleDriftReconcile)
		if err != nil {
			return NewConfigError(err)
		}

		job.setStep(StepDriftCheckStacks)
		q.UpdateProgress(job.ID, 50, "Reconciling drift through a StackKits change set...")
		lifecycle := cfg.lifecycle
		lifecycle.Sender, lifecycle.AdvancedIssuer = cfg.Sender, cfg.AdvancedIssuer
		summary, err := runAdvancedStackKitLifecycle(ctx, lifecycle, *release, job.ID, request)
		if summary != nil {
			summary["stack_id"] = stackID
			summary["duration_ms"] = time.Since(startTime).Milliseconds()
			job.replaceResult(summary)
		}
		if err != nil {
			return NewPermanentError(fmt.Errorf("StackKits Advanced drift reconcile failed: %w", err))
		}

		q.recordJobOutcome(job, jobAvailableOutcome(job))
		q.UpdateProgress(job.ID, 100, "Infrastructure synchronized successfully")
		return nil
	}
}

// RegisterDriftHandlers registers the drift detection job handlers on a queue.
func RegisterDriftHandlers(q *Queue, cfg *DriftCheckConfig) {
	cfg = normalizeDriftCheckConfig(cfg)
	q.RegisterHandler(JobTypeDriftCheck, DriftCheckHandler(cfg))
	q.RegisterHandler(JobTypeDriftResolve, DriftResolveHandler(cfg))
}

func wrapDriftError(step, message, details string) error {
	return &JobError{
		Original:  fmt.Errorf("%s: %s%s", step, message, driftErrorCause(details)),
		Category:  ErrorCategoryTransient,
		Retryable: true,
		Context: map[string]interface{}{
			"step":    step,
			"message": message,
			"details": details,
		},
	}
}

// driftErrorCause appends the first line of the failure details to the error
// text so the Sentry title names the cause instead of a generic message.
func driftErrorCause(details string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(details), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	if len(line) > 160 {
		line = line[:160]
	}
	return " (" + line + ")"
}

func resourceChangesFromDriftReport(report stackkitcommand.DriftReport) []ResourceChange {
	changes := make([]ResourceChange, 0, len(report.Subjects)+len(report.Stacks))
	for _, stack := range report.Stacks {
		if stack.Status == "converged" {
			continue
		}
		changes = append(changes, ResourceChange{
			Address: stack.StackID, ResourceType: "stackkit.stack", Name: firstNonEmpty(stack.ModuleRef, stack.StackID), Action: "update",
			Changes: map[string]ChangeDetail{"status": {From: "converged", To: stack.Status}},
		})
	}
	for _, subject := range report.Subjects {
		if subject.Status != "drifted" {
			continue
		}
		changes = append(changes, ResourceChange{
			Address:      subject.Subject,
			ResourceType: "stackkit.subject",
			Name:         subject.Subject,
			Action:       "update",
			Changes: map[string]ChangeDetail{
				"status": {From: "in-sync", To: firstNonEmpty(subject.Code, subject.Status)},
			},
		})
	}
	return changes
}

func summarizeDriftSubjects(report stackkitcommand.DriftReport) PlanSummary {
	summary := PlanSummary{}
	for _, stack := range report.Stacks {
		if stack.Status == "converged" {
			summary.Unchanged++
			continue
		}
		summary.ToUpdate++
	}
	for _, subject := range report.Subjects {
		if subject.Status == "drifted" {
			summary.ToUpdate++
			continue
		}
		summary.Unchanged++
	}
	return summary
}
