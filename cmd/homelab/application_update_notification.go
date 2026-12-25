package main

import (
	"context"
	"strings"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Automatic updates use the durable claim even if a terminal callback runs.
// The job observer alone cannot establish that the policy owner is current.
func (n stackKitLifecycleNotifier) observeApplicationUpdate(ctx context.Context, job jobs.JobSnapshot) error {
	if job.State != jobs.JobStateCompleted && job.State != jobs.JobStateFailed {
		return nil
	}
	if job.Payload["automatic_policy_authorized"] == true || stackKitNotificationString(job, "automatic_policy_claim_id") != "" {
		return nil
	}
	outcome, _ := job.Result[jobs.ApplicationUpdateResultField].(map[string]any)
	result, _ := outcome["result"].(string)
	reason, _ := outcome["reason_code"].(string)
	state, _ := outcome["operation_state"].(string)
	prior, _ := outcome["prior"].(map[string]any)
	priorVersion, _ := prior["version"].(string)
	if result == jobs.ApplicationUpdateRolledBack && stackKitNotificationString(job, "application_release_step") != "" {
		// The owner asked for this return and reads its result on the page.
		return nil
	}
	// The move of the application's database or cache is no update of the
	// application: its versions are the database's, and its own page tells the
	// result. Only a failure is announced, without a version.
	component := outcome["component_ref"] != nil || stackKitNotificationString(job, "application_component_ref") != ""
	if component && (result == jobs.ApplicationUpdateUpdated || result == jobs.ApplicationUpdateRolledBack) {
		return nil
	}
	notice := productnotifications.ApplicationUpdateNotice{
		TenantID: stackKitNotificationString(job, "tenant_id"), OwnerID: stackKitNotificationString(job, "owner_id"),
		JobID: strings.TrimSpace(job.ID), ServiceID: stackKitNotificationString(job, "service_id"),
		UseCase: stackKitNotificationString(job, "use_case"), TargetVersion: stackKitNotificationString(job, "application_version"),
		Result: strings.TrimSpace(result), ReasonCode: strings.TrimSpace(reason), PriorVersion: strings.TrimSpace(priorVersion),
		// The node finalizes a return only after it read the data back equal to
		// its state before the update and the prior version runs.
		DataReturned: result == jobs.ApplicationUpdateRolledBack && state == stackkitcommand.ApplicationReleaseFinalizedState,
	}
	if component {
		notice.PriorVersion, notice.TargetVersion = "", ""
	}
	// The name and the change facts make the line nicer; the notice itself never
	// waits for them.
	name, image, err := n.outbox.ApplicationIdentity(ctx, notice.TenantID, notice.ServiceID)
	if err != nil {
		logger.Get().Warn("application_update_notice_name_unavailable", "job_id", notice.JobID, "error", err.Error())
	}
	notice.Name = name
	if notice.Result == jobs.ApplicationUpdateUpdated {
		notice.Change = n.outbox.ApplicationChange(image, notice.PriorVersion, notice.TargetVersion)
	}
	for _, event := range notice.Events() {
		if err := n.outbox.Enqueue(ctx, event); err != nil {
			return err
		}
	}
	return nil
}
