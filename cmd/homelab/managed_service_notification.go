package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

var (
	_ controlplane.GuardServiceHealthProjector = serverEventHintProjector{}
	_ signals.UnrepairedProjector              = serverEventHintProjector{}
)

const (
	serviceUnhealthyEvent    = "service.unhealthy"
	serviceRepairFailedKey   = ":service.repair_failed"
	serviceRepairResolvedKey = ":service.repair_resolved"
	// The notice of the recovery, queued with the same report, changes the entry
	// first; closing it before would leave that notice as a second entry.
	serviceRepairResolvedAfter = 30 * time.Second
)

// serviceEpisodeKey is the one Feed thread of a failure: from the last healthy
// measurement of the service on this worker until it runs again.
func serviceEpisodeKey(tenant, owner, stack, server, worker, service string, lastHealthyID int64) string {
	return "homelab:service-health:" + stableAlertIdentity(tenant, owner, stack, server, worker, service, fmt.Sprint(lastHealthyID))
}

func episodeKey(e signals.Envelope) string {
	f := e.ManagedFailure
	return serviceEpisodeKey(e.TenantID, e.UserID, f.StackID, e.ServerID, f.WorkerID, e.ServiceID, f.LastHealthyID)
}

func serviceNoticeName(name, key string) string {
	if name = strings.Join(strings.Fields(name), " "); name == "" {
		name = key
	}
	if label := []rune(name); len(label) > 80 {
		name = string(label[:79]) + "…"
	}
	return name
}

// ProjectUnrepaired changes the entry of the failure to its honest result, once:
// automatic repair gave up. It shares the thread of the failure, so the Feed shows
// one entry, and stays open until ProjectGuardServiceRunning resolves it.
func (p serverEventHintProjector) ProjectUnrepaired(ctx context.Context, tx *sql.Tx, e signals.Envelope) error {
	if p.outbox == nil || e.ManagedFailure == nil {
		return nil
	}
	f, key := e.ManagedFailure, episodeKey(e)
	var name, serviceKey string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(name,''), COALESCE(service_key,'') FROM services WHERE tenant_id=$1 AND id=$2`,
		e.TenantID, e.ServiceID).Scan(&name, &serviceKey); err != nil {
		return err
	}
	name = serviceNoticeName(name, serviceKey)
	link := serviceNotificationLink(e.ServiceID)
	return p.outbox.EnqueueTx(ctx, tx, productnotifications.ProductEvent{
		Topic: "system.service-degraded", Auth0UserID: e.UserID, TenantID: e.TenantID, Channel: "in_app",
		RequireFeedReceipt: true, Actionable: true,
		IdempotencyKey: key + serviceRepairFailedKey, AfterDeliveryKey: key + ":" + serviceUnhealthyEvent,
		SourceApp: notificationSourceApp, EventKey: serviceUnhealthyEvent,
		SubjectRef: "service:" + e.ServiceID, DeepLink: link, GroupKey: key, Priority: "high",
		ServiceTarget: fmt.Sprintf("%d:%s", f.Generation, f.WorkerID),
		Message: map[string]any{"id": productnotifications.MessageRepairFailed, "params": map[string]string{"service": name},
			"fallback_locale": "en", "fallback_subject": name + " still does not run properly",
			"fallback_body": "Homelab could not repair it automatically and has stopped trying. Open the application to restart it yourself."},
		Payload: map[string]any{
			"severity": "warning", "source_app": notificationSourceApp, "event_key": serviceUnhealthyEvent,
			"server_id": e.ServerID, "service_id": e.ServiceID, "link_url": link, "transition_id": f.TransitionID,
			"occurred_at": time.Now().UTC().Format(time.RFC3339Nano),
		},
	})
}

// ProjectGuardServiceRunning closes the entries that say the service still does
// not run. An entry that was never delivered has nothing to close.
func (p serverEventHintProjector) ProjectGuardServiceRunning(ctx context.Context, tx *sql.Tx, server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime) error {
	if p.outbox == nil {
		return nil
	}
	episodes, err := signals.UnrepairedEpisodesTx(ctx, tx, server.TenantID, server.ID, service.ID)
	if err != nil {
		return err
	}
	notBefore := time.Now().UTC().Add(serviceRepairResolvedAfter)
	for _, episode := range episodes {
		key := episodeKey(episode)
		if err := p.outbox.EnqueueTx(ctx, tx, productnotifications.ProductEvent{
			Topic: "system.service-degraded", Auth0UserID: episode.UserID, TenantID: episode.TenantID, Channel: "in_app",
			RequireFeedReceipt: true, ResolvesDelivery: true, NotBefore: &notBefore,
			IdempotencyKey: key + serviceRepairResolvedKey, AfterDeliveryKey: key + serviceRepairFailedKey,
			SourceApp: notificationSourceApp, EventKey: "service.repair_resolved", GroupKey: key,
		}); err != nil {
			return err
		}
	}
	return nil
}

// ProjectGuardServiceHealth queues one in-app notice per side of an episode.
// A new owner or worker cannot inherit an old recipient's recovery message.
func (p serverEventHintProjector) ProjectGuardServiceHealth(ctx context.Context, tx *sql.Tx, server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime, change controlplane.ServiceStateTransition, lastHealthyID int64) error {
	if p.outbox == nil {
		return nil
	}
	owner := strings.TrimSpace(server.OwnerSubjectID)
	key := serviceEpisodeKey(server.TenantID, owner, server.StackID, server.ID, server.WorkerID, service.ID, lastHealthyID)
	name := serviceNoticeName(service.Name, service.ServiceKey)
	topic, event, severity, priority := "system.service-degraded", serviceUnhealthyEvent, "warning", "high"
	idempotencyKey := key + ":" + serviceUnhealthyEvent
	after := ""
	messageID := "homelab.service.unhealthy"
	at := change.ObservedAt.UTC().Format(time.RFC3339)
	subject, body := name+" failed a health check", "Guard detected a service problem at "+at+". Open the service for details."
	if change.ToState == string(serviceregistry.HealthHealthy) {
		after = key + ":" + serviceUnhealthyEvent
		topic, event, severity, priority = "system.fix-applied", "service.recovered", "info", "normal"
		idempotencyKey = key + ":service.recovered"
		// This is an immutable observation in a feed, not current health.
		messageID = "homelab.service.recovered"
		subject, body = name+" passed a health check", "Guard observed the service running and healthy at "+at+". No repair was confirmed."
		results, err := actions.ServiceRepairsTx(ctx, tx, server.TenantID, owner, []actions.ServiceObservation{{Server: server, Service: *service}}, time.Now().UTC())
		if err != nil {
			return err
		}
		if result, ok := results[service.ID]; ok {
			expectedAutoCard := "ril-action-card:" + signals.ManagedFailureSignalID(
				server.TenantID, owner, server.ID, server.StackID, server.WorkerID, service.ID, lastHealthyID,
			)
			if result.Outcome == "verified" && result.Reason == "guard_unhealthy" {
				if actions.IsManagedRestart(result.ActionCardID) && result.ActionCardID == expectedAutoCard {
					// Update the opening failure Feed entry in place so one automatic
					// repair stays one line instead of adding a second line.
					event = serviceUnhealthyEvent
					messageID = productnotifications.MessageAutoRepaired
					subject = "kombify restarted " + name + " automatically — running again"
					body = "kombify restarted " + name + " automatically after a failed health check and confirmed it was running again at " + at + ". Open the application for details."
				} else if !actions.IsManagedRestart(result.ActionCardID) {
					messageID = "homelab.service.restart_verified"
					body = "Guard detected a failed health check. An approved restart completed, and Guard confirmed the service was running and healthy at " + at + "."
				}
			} else if result.Outcome == "unverified" && !result.Automatic {
				messageID = "homelab.service.restart_unconfirmed"
				body = "Guard observed healthy service at " + at + ". The repair is unconfirmed. Check the approval and latest observation before taking another action."
			}
		}
	}
	link := serviceNotificationLink(service.ID)
	return p.outbox.EnqueueTx(ctx, tx, productnotifications.ProductEvent{
		Topic: topic, Auth0UserID: owner, TenantID: server.TenantID, Channel: "in_app",
		RequireFeedReceipt: true,
		NotBefore:          &change.ObservedAt,
		IdempotencyKey:     idempotencyKey, AfterDeliveryKey: after, SourceApp: notificationSourceApp, EventKey: event,
		SubjectRef: "service:" + service.ID, DeepLink: link, GroupKey: key, Priority: priority,
		ServiceTarget: fmt.Sprintf("%d:%s", server.Generation, server.WorkerID),
		Message: map[string]any{"id": messageID, "params": map[string]string{"service": name, "at": at},
			"fallback_locale": "en", "fallback_subject": subject, "fallback_body": body},
		Payload: map[string]any{
			"severity": severity, "source_app": notificationSourceApp,
			"event_key": event, "server_id": server.ID, "service_id": service.ID, "link_url": link,
			"inventory_revision": server.InventoryRevision, "transition_id": change.ID,
			"occurred_at": change.ObservedAt.UTC().Format(time.RFC3339Nano),
		},
	})
}
