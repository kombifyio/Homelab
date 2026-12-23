package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/usecaseready"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

const useCaseReadyNotificationTopic = "jobs.completed"

type useCaseReadyStore interface {
	GetHomelabByOwner(ctx context.Context, tenantID, ownerSubjectID string) (*controlplane.Homelab, error)
	GetJob(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
}

// useCaseReadyNotifier announces homelab.on_use_case_ready once a use case a
// wizard run added has finished rolling out: a completed, undegraded deploy
// or provision of its kit deployment, or every node job of the run's
// extension group. It reads the use cases and the chosen first steps the run
// recorded in the homelab intent (usecaseready) and enqueues one event per use
// case and run through the existing outbox, so a repeated observation, a
// retry or a later rollout of the same deployment never announces it twice.
// Delivery stays with the central Notifications service; Cloud, Kubi and the
// Autopilot read the event from there.
type useCaseReadyNotifier struct {
	outbox stackKitLifecycleNotificationOutbox
	store  useCaseReadyStore
}

func (n useCaseReadyNotifier) ObserveTerminalJob(ctx context.Context, job jobs.JobSnapshot) error {
	if n.outbox == nil || n.store == nil || job.State != jobs.JobStateCompleted {
		return nil
	}
	tenantID := stackKitNotificationString(job, "tenant_id")
	ownerID := stackKitNotificationString(job, "owner_id")
	stackID := strings.TrimSpace(job.TargetID)
	if tenantID == "" || ownerID == "" || stackID == "" {
		return nil
	}
	runID := ""
	switch job.Type {
	case jobs.JobTypeDeploy, jobs.JobTypeProvision:
		if useCaseReadyDegraded(job.Result[jobs.DegradedComponentsResultField]) {
			return nil
		}
		// A Modern change job carries its wizard run; announce only that run.
		if receipt, _ := job.Result[jobs.WizardExtendReceiptKey].(map[string]any); receipt != nil {
			if receipt["tenant_id"] != tenantID || receipt["owner_id"] != ownerID || receipt["stack_id"] != stackID {
				return nil
			}
			runID, _ = receipt["run_id"].(string)
		}
	case jobs.JobTypeStackKitLifecycle:
		receipt, _ := job.Result[jobs.WizardExtendReceiptKey].(map[string]any)
		if receipt == nil || receipt["tenant_id"] != tenantID || receipt["owner_id"] != ownerID || receipt["stack_id"] != stackID {
			return nil
		}
		runID, _ = receipt["run_id"].(string)
		group, _ := receipt["group_job_ids"].(string)
		complete, err := n.groupCompleted(ctx, tenantID, stackID, job.ID, group)
		if err != nil || !complete {
			return err
		}
	default:
		return nil
	}
	homelab, err := n.store.GetHomelabByOwner(ctx, tenantID, ownerID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && homelab == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	wizard, _ := homelab.Intent["wizard"].(map[string]any)
	entries := usecaseready.Entries(wizard)
	occurredAt := time.Now().UTC()
	if job.CompletedAt != nil {
		occurredAt = job.CompletedAt.UTC()
	}
	for _, slug := range usecaseready.Slugs(entries) {
		entry := entries[slug]
		if entry.StackID != stackID || (runID != "" && entry.RunID != runID) {
			continue
		}
		if err := n.outbox.Enqueue(ctx, useCaseReadyEvent(tenantID, ownerID, homelab.ID, slug, entry, job, occurredAt)); err != nil {
			return err
		}
	}
	return nil
}

// useCaseReadyDegraded reports whether a rollout left any component degraded,
// whatever slice type the in-memory or stored snapshot carries.
func useCaseReadyDegraded(value any) bool {
	if value == nil {
		return false
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return true
	}
	var components []json.RawMessage
	if json.Unmarshal(raw, &components) != nil {
		return true
	}
	return len(components) > 0
}

// groupCompleted reports whether every job of an extension group completed.
// A missing or foreign member is not complete, so nothing is announced early.
func (n useCaseReadyNotifier) groupCompleted(ctx context.Context, tenantID, stackID, jobID, group string) (bool, error) {
	for _, id := range strings.Split(group, ",") {
		id = strings.TrimSpace(id)
		if id == "" || id == jobID {
			continue
		}
		member, err := n.store.GetJob(ctx, tenantID, id)
		if errors.Is(err, controlplane.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if member == nil || member.StackID != stackID || member.State != string(jobs.JobStateCompleted) {
			return false, nil
		}
	}
	return true, nil
}

func useCaseReadyEvent(tenantID, ownerID, homelabID, slug string, entry usecaseready.Entry, job jobs.JobSnapshot, occurredAt time.Time) productnotifications.ProductEvent {
	title := entry.Title
	if title == "" {
		title = slug
	}
	stackName := strings.TrimSpace(job.TargetName)
	body := fmt.Sprintf("%s is ready.", title)
	if stackName != "" {
		body = fmt.Sprintf("%s is ready on %s.", title, stackName)
	}
	if count := len(entry.FirstSteps); count == 1 {
		body += " One first step is waiting."
	} else if count > 1 {
		body += fmt.Sprintf(" %d first steps are waiting.", count)
	}
	steps := make([]map[string]any, 0, len(entry.FirstSteps))
	for _, step := range entry.FirstSteps {
		steps = append(steps, map[string]any{
			"id": step.ID, "kind": step.Kind, "agent": step.Agent,
			"optional": step.Optional, "completion": step.Completion,
		})
	}
	deepLink := "/dashboard"
	payload := map[string]any{
		"subject": title + " is ready", "body": body, "link_url": deepLink,
		"schema_version": usecaseready.Schema, "trigger": usecaseready.EventKey,
		"use_case": slug, "alternative": entry.Alternative,
		// The catalog title the run recorded, so Kubi and the Feed can name
		// the use case; empty for an entry recorded without one.
		"title":     strings.TrimSpace(entry.Title),
		"tenant_id": tenantID, "homelab_id": homelabID,
		"kit_deployment_id": entry.StackID, "stack_name": stackName,
		"run_id": entry.RunID, "job_id": strings.TrimSpace(job.ID),
		"first_steps": steps, "release": entry.Release,
		"occurred_at": occurredAt.Format(time.RFC3339Nano),
	}
	return productnotifications.ProductEvent{
		Topic: useCaseReadyNotificationTopic, Channel: "in_app",
		Auth0UserID: ownerID, TenantID: tenantID,
		IdempotencyKey: fmt.Sprintf("homelab:use-case-ready:%s:%s:in_app", entry.RunID, slug),
		Payload:        payload, SourceApp: notificationSourceApp, EventKey: usecaseready.EventKey,
		SubjectRef: "use_case:" + slug, DeepLink: deepLink,
		// One Feed strand per use case: the Feed folds by source app, group
		// key and event key, so a shared deployment key would fold the use
		// cases of one rollout into a single item.
		GroupKey: "kit_deployment:" + entry.StackID + ":use_case:" + slug, Priority: "normal",
	}
}
