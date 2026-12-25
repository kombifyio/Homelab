package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
)

const stackKitLifecycleNotificationTopic = "jobs.completed"

type stackKitLifecycleNotificationOutbox interface {
	Enqueue(context.Context, productnotifications.ProductEvent) error
	ApplicationIdentity(ctx context.Context, tenantID, serviceID string) (name, image string, err error)
	ApplicationChange(image, from, to string) appreleases.Change
}

// stackKitLifecycleNotifier projects only the canonical terminal job snapshot.
// Delivery, device selection, suppression, and preferences remain owned by the
// central Notifications service and the existing Homelab outbox.
type stackKitLifecycleNotifier struct {
	outbox stackKitLifecycleNotificationOutbox
	// releaseChanges summarizes the released notes between two StackKits
	// releases for the use cases of the job's home.
	releaseChanges func(ctx context.Context, tenantID, ownerID, stackID, from, to string) (changes []string, security bool, changelogURL string)
}

func (n stackKitLifecycleNotifier) ObserveTerminalJob(ctx context.Context, job jobs.JobSnapshot) error {
	if n.outbox == nil {
		return nil
	}
	if job.Type == jobs.JobTypeStackKitLifecycle && strings.EqualFold(stackKitNotificationString(job, "operation"), jobs.StackKitLifecycleApplicationUpdate) {
		return n.observeApplicationUpdate(ctx, job)
	}
	eventKey, operation, state, relevant := stackKitLifecycleNotificationIdentity(job)
	if !relevant {
		return nil
	}
	tenantID := stackKitNotificationString(job, "tenant_id")
	ownerID := stackKitNotificationString(job, "owner_id")
	stackKitID := firstStackKitNotificationString(job, "stackkit_id", "stackkit", "stackkit_catalog_ref", "catalog_ref")
	nodeID := stackKitNotificationNodeID(job)
	kitDeploymentID := strings.TrimSpace(job.TargetID)
	if tenantID == "" || ownerID == "" || stackKitID == "" || kitDeploymentID == "" || nodeID == "" {
		logger.Get().Warn("stackkit_lifecycle_notification_context_incomplete",
			"job_id", job.ID, "tenant_id", tenantID, "kit_deployment_id", kitDeploymentID,
			"has_owner", ownerID != "", "has_stackkit_id", stackKitID != "", "has_node_id", nodeID != "")
		return nil
	}
	completedAt := time.Now().UTC()
	if job.CompletedAt != nil {
		completedAt = job.CompletedAt.UTC()
	}
	if job.Type == jobs.JobTypeStackKitLifecycle && strings.EqualFold(stackKitNotificationString(job, "operation"), jobs.StackKitLifecycleUpgrade) {
		return n.observeReleaseUpdate(ctx, job, productnotifications.ReleaseUpdateNotice{
			TenantID: tenantID, OwnerID: ownerID, JobID: strings.TrimSpace(job.ID), StackID: kitDeploymentID,
			StackKitID: stackKitID, NodeID: nodeID, State: state, CompletedAt: completedAt,
		})
	}
	deepLink := "/dashboard"
	subject, body := stackKitLifecycleNotificationCopy(stackKitID, operation, state)
	payload := map[string]any{
		"subject": subject, "body": body, "link_url": deepLink,
		"stackkit_id": stackKitID, "kit_deployment_id": kitDeploymentID,
		"node_id":    nodeID,
		"stack_name": strings.TrimSpace(job.TargetName), "job_id": strings.TrimSpace(job.ID),
		"operation": operation, "state": state,
		"occurred_at": completedAt.Format(time.RFC3339Nano),
	}
	priority := "normal"
	if state == string(jobs.JobStateFailed) {
		priority = "high"
	}
	for _, channel := range []string{"in_app", "push"} {
		if err := n.outbox.Enqueue(ctx, productnotifications.ProductEvent{
			Topic: stackKitLifecycleNotificationTopic, Channel: channel,
			Auth0UserID: ownerID, TenantID: tenantID,
			IdempotencyKey: fmt.Sprintf("homelab:stackkit:%s:%s:%s", job.ID, eventKey, channel),
			Payload:        payload, SourceApp: notificationSourceApp, EventKey: eventKey,
			SubjectRef: "stackkit:" + stackKitID, DeepLink: deepLink,
			GroupKey: "kit_deployment:" + kitDeploymentID, Priority: priority,
		}); err != nil {
			return err
		}
	}
	return nil
}

// observeReleaseUpdate says how the update of the home's software ended, only
// as far as the node's result proves it.
func (n stackKitLifecycleNotifier) observeReleaseUpdate(ctx context.Context, job jobs.JobSnapshot, notice productnotifications.ReleaseUpdateNotice) error {
	if target, _ := job.Result[jobs.StackKitsTargetResultField].(map[string]any); target["outcome"] == "already_current" || job.Payload["dry_run"] == true {
		return nil // Nothing ran: an earlier update had already finished.
	}
	outcome, _ := job.Result[jobs.UpgradeOutcomeResultField].(map[string]any)
	from, _ := outcome["previous_release"].(string)
	to, _ := outcome["target_release"].(string)
	if to == "" {
		to = stackKitNotificationString(job, "target_release")
	}
	notice.Home = jobs.UpgradeHomeState(job)
	notice.From, notice.To = strings.TrimPrefix(from, "v"), strings.TrimPrefix(to, "v")
	if notice.Home == controlplane.StackKitsHomeUpdated && n.releaseChanges != nil {
		notice.Changes, notice.Security, notice.ChangelogURL = n.releaseChanges(ctx, notice.TenantID, notice.OwnerID, notice.StackID, from, to)
	}
	for _, event := range notice.Events() {
		if err := n.outbox.Enqueue(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

func stackKitLifecycleNotificationIdentity(job jobs.JobSnapshot) (eventKey, operation, state string, relevant bool) {
	switch job.State {
	case jobs.JobStateCompleted, jobs.JobStateFailed:
		state = string(job.State)
	default:
		return "", "", "", false
	}
	switch job.Type {
	case jobs.JobTypeDeploy:
		operation = "install"
	case jobs.JobTypeStackKitLifecycle:
		switch strings.ToLower(stackKitNotificationString(job, "operation")) {
		case jobs.StackKitLifecycleApply, jobs.StackKitLifecycleUpgrade:
			operation = "update"
		default:
			return "", "", "", false
		}
	default:
		return "", "", "", false
	}
	return "stackkit." + operation + "." + state, operation, state, true
}

func stackKitLifecycleNotificationCopy(stackKitID, operation, state string) (string, string) {
	if operation == "install" && state == string(jobs.JobStateCompleted) {
		return "StackKit installed", fmt.Sprintf("StackKit %s was installed successfully.", stackKitID)
	}
	if operation == "install" {
		return "StackKit installation failed", fmt.Sprintf("StackKit %s could not be installed.", stackKitID)
	}
	if state == string(jobs.JobStateCompleted) {
		return "StackKit updated", fmt.Sprintf("StackKit %s was updated successfully.", stackKitID)
	}
	return "StackKit update failed", fmt.Sprintf("StackKit %s could not be updated.", stackKitID)
}

func firstStackKitNotificationString(job jobs.JobSnapshot, keys ...string) string {
	for _, key := range keys {
		if value := stackKitNotificationString(job, key); value != "" {
			return value
		}
	}
	return ""
}

func stackKitNotificationString(job jobs.JobSnapshot, key string) string {
	for _, source := range []map[string]any{job.Payload, job.Result} {
		if value, ok := source[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func stackKitNotificationNodeID(job jobs.JobSnapshot) string {
	if value := firstStackKitNotificationString(job, "node_id", "server_id", "runtime_server_id"); value != "" {
		return value
	}
	workers, _ := job.Payload["workers"].([]any)
	for _, raw := range workers {
		worker, _ := raw.(map[string]any)
		for _, key := range []string{"node_id", "server_id"} {
			if value, ok := worker[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	if workers, ok := job.Payload["workers"].([]map[string]any); ok {
		for _, worker := range workers {
			for _, key := range []string{"node_id", "server_id"} {
				if value, ok := worker[key].(string); ok && strings.TrimSpace(value) != "" {
					return strings.TrimSpace(value)
				}
			}
		}
	}
	return ""
}
