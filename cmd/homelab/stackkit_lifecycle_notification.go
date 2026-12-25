package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/homerestore"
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
	// restoring says what this failed job means for the restore that brings the
	// home back from its backup, if there is one.
	restoring func(ctx context.Context, tenantID, stackID, jobID string) (homerestore.Stop, error)
}

func (n stackKitLifecycleNotifier) ObserveTerminalJob(ctx context.Context, job jobs.JobSnapshot) error {
	if jobs.HomeChangeNotReturned(job) {
		return n.ObserveHomeChangeNotReturned(ctx, job)
	}
	return n.observe(ctx, job, false)
}

// ObserveHomeChangeNotReturned tells that a repair or a change set stopped
// partway and that the home did not arrive back, whichever way the server said
// so: in the answer of the job or when it settled the command that was cut off.
func (n stackKitLifecycleNotifier) ObserveHomeChangeNotReturned(ctx context.Context, job jobs.JobSnapshot) error {
	if n.outbox == nil {
		return nil
	}
	notice := productnotifications.HomeChangeNotice{
		TenantID: stackKitNotificationString(job, "tenant_id"), OwnerID: stackKitNotificationString(job, "owner_id"),
		JobID: strings.TrimSpace(job.ID), StackID: strings.TrimSpace(job.TargetID), NodeID: stackKitNotificationNodeID(job),
		At: time.Now(),
	}
	events := notice.Events()
	if len(events) == 0 {
		logger.Get().Warn("home_change_notification_context_incomplete", "job_id", job.ID, "tenant_id", notice.TenantID,
			"kit_deployment_id", notice.StackID, "has_owner", notice.OwnerID != "")
	}
	for _, event := range events {
		if err := n.outbox.Enqueue(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

// ObserveLateHomeReturn tells how an update ended whose server could say so only
// after the job had ended.
func (n stackKitLifecycleNotifier) ObserveLateHomeReturn(ctx context.Context, job jobs.JobSnapshot) error {
	return n.observe(ctx, job, true)
}

func (n stackKitLifecycleNotifier) observe(ctx context.Context, job jobs.JobSnapshot, late bool) error {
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
			StackKitID: stackKitID, NodeID: nodeID, State: state, CompletedAt: completedAt, Late: late,
		})
	}
	deepLink := "/dashboard"
	name := strings.TrimSpace(job.TargetName)
	if name == "" {
		name = firstStackKitNotificationString(job, "stack_name")
	}
	if name == "" {
		name = stackKitID
	}
	subject, body, message := productnotifications.StackKitLifecycleNotice(name, operation, state)
	// A set-up that fails while the home is being brought back is that restore
	// stopping, not a first installation.
	stoppedRestore := ""
	if operation == "install" && state == string(jobs.JobStateFailed) && n.restoring != nil {
		stop, err := n.restoring(ctx, tenantID, kitDeploymentID, job.ID)
		if err != nil {
			logger.Get().Warn("stackkit_lifecycle_notification_restore_unknown", "job_id", job.ID, "error", err)
		}
		if stop.Restore != "" {
			if !stop.Stopped {
				return nil // Homelab tries again by itself.
			}
			stoppedRestore = stop.Restore
			subject, body, message = productnotifications.HomeRestoreStopped(stop.Continues)
			deepLink = "/dashboard?restore=" + url.QueryEscape(kitDeploymentID)
		}
	}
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
		key := fmt.Sprintf("homelab:stackkit:%s:%s:%s", job.ID, eventKey, channel)
		if stoppedRestore != "" {
			// One line for a restore that stopped, however often its set-up fails.
			key = fmt.Sprintf("homelab:home-restore-stopped:%s:%s", stoppedRestore, channel)
		}
		if err := n.outbox.Enqueue(ctx, productnotifications.ProductEvent{
			Topic: stackKitLifecycleNotificationTopic, Channel: channel,
			Auth0UserID: ownerID, TenantID: tenantID,
			IdempotencyKey: key,
			Payload:        payload, SourceApp: notificationSourceApp, EventKey: eventKey,
			SubjectRef: "stackkit:" + stackKitID, DeepLink: deepLink,
			GroupKey: "kit_deployment:" + kitDeploymentID, Priority: priority, Message: message,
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
