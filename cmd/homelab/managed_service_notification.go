package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

var _ controlplane.GuardServiceHealthProjector = serverEventHintProjector{}

// ProjectGuardServiceHealth queues one in-app notice per side of an episode.
// A new owner or worker cannot inherit an old recipient's recovery message.
func (p serverEventHintProjector) ProjectGuardServiceHealth(ctx context.Context, tx *sql.Tx, server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime, change controlplane.ServiceStateTransition, lastHealthyID int64) error {
	if p.outbox == nil {
		return nil
	}
	owner := strings.TrimSpace(server.OwnerSubjectID)
	key := "homelab:service-health:" + stableAlertIdentity(server.TenantID, owner, server.StackID, server.ID,
		server.WorkerID, service.ID, fmt.Sprint(lastHealthyID))
	name := strings.Join(strings.Fields(service.Name), " ")
	if name == "" {
		name = service.ServiceKey
	}
	if label := []rune(name); len(label) > 80 {
		name = string(label[:79]) + "…"
	}
	topic, event, severity, priority := "system.service-degraded", "service.unhealthy", "warning", "high"
	after := ""
	subject, body := name+" is unhealthy", "Guard reported a problem with this service. Open monitoring for details."
	if change.ToState == string(serviceregistry.HealthHealthy) {
		after = key + ":service.unhealthy"
		topic, event, severity, priority = "system.fix-applied", "service.recovered", "info", "normal"
		subject, body = name+" is healthy again", "Guard confirmed that this service is running and healthy."
	}
	link := "/monitoring/" + url.PathEscape(server.ID)
	return p.outbox.EnqueueTx(ctx, tx, productnotifications.ProductEvent{
		Topic: topic, Auth0UserID: owner, TenantID: server.TenantID, Channel: "in_app",
		IdempotencyKey: key + ":" + event, AfterDeliveryKey: after, SourceApp: notificationSourceApp, EventKey: event,
		SubjectRef: "service:" + service.ID, DeepLink: link, GroupKey: key, Priority: priority,
		Payload: map[string]any{
			"subject": subject, "body": body, "severity": severity, "source_app": notificationSourceApp,
			"event_key": event, "server_id": server.ID, "service_id": service.ID, "link_url": link,
			"inventory_revision": server.InventoryRevision, "transition_id": change.ID,
			"occurred_at": change.ObservedAt.UTC().Format(time.RFC3339Nano),
		},
	})
}
