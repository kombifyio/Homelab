package main

import (
	"context"
	"strings"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/jobs"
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
	notice := productnotifications.ApplicationUpdateNotice{
		TenantID: stackKitNotificationString(job, "tenant_id"), OwnerID: stackKitNotificationString(job, "owner_id"),
		JobID: strings.TrimSpace(job.ID), ServiceID: stackKitNotificationString(job, "service_id"),
		UseCase: stackKitNotificationString(job, "use_case"), TargetVersion: stackKitNotificationString(job, "application_version"),
		Result: strings.TrimSpace(result), ReasonCode: strings.TrimSpace(reason),
	}
	for _, event := range notice.Events() {
		if err := n.outbox.Enqueue(ctx, event); err != nil {
			return err
		}
	}
	return nil
}
