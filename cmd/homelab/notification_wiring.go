package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/ril/signals"
)

type productAlertNotifier struct {
	outbox productAlertOutbox
}

type productAlertOutbox interface {
	ResolveWorkerRecipient(context.Context, string, string) (string, error)
	Enqueue(context.Context, productnotifications.ProductEvent) error
}

const notificationSourceApp = "homelab"

type rilAlertOutbox interface {
	ResolveServerOwner(context.Context, string, string) (string, error)
	Emit(context.Context, signals.Observation) (signals.Record, bool, error)
}

type rilSignalAlertNotifier struct{ outbox rilAlertOutbox }

func (n *rilSignalAlertNotifier) Name() string { return "ril-signal-outbox" }

func (n *rilSignalAlertNotifier) Notify(ctx context.Context, alert monitoring.Alert) error {
	if n == nil || n.outbox == nil || alert.ResolvedAt != nil || strings.EqualFold(alert.Severity, "resolved") {
		return nil
	}
	tenantID := firstNotificationLabel(alert.Labels, "organization_id", "tenant_id")
	serverID := firstNotificationLabel(alert.Labels, "server_id", "runtime_server_id")
	if tenantID == "" || serverID == "" {
		return nil
	}
	ownerID := firstNotificationLabel(alert.Labels, "auth0_user_id", "owner_subject_id", "owner_id")
	if ownerID == "" {
		var err error
		ownerID, err = n.outbox.ResolveServerOwner(ctx, tenantID, serverID)
		if err != nil {
			return err
		}
	}
	severity := signals.SeverityHigh
	switch strings.ToLower(strings.TrimSpace(alert.Severity)) {
	case "critical":
		severity = signals.SeverityCritical
	case "info":
		severity = signals.SeverityLow
	}
	source := signals.SourceHealth
	if strings.Contains(strings.ToLower(alert.RuleName), "cpu") ||
		strings.Contains(strings.ToLower(alert.RuleName), "memory") ||
		strings.Contains(strings.ToLower(alert.RuleName), "disk") {
		source = signals.SourceResource
	}
	firedAt := alert.FiredAt.UTC()
	identity := stableAlertIdentity(tenantID, serverID, alert.RuleName, firedAt.Format(time.RFC3339Nano))
	if name := monitoring.ContainerAlertName(alert.RuleName, alert.Labels); name != "" {
		identity = stableAlertIdentity(identity, name)
	} else if eventID := firstNotificationLabel(alert.Labels, "event_id"); eventID != "" {
		identity = stableAlertIdentity(tenantID, serverID, firstNotificationLabel(alert.Labels, "drive_id"), eventID)
	}
	_, _, err := n.outbox.Emit(ctx, signals.Observation{
		DedupeKey: "monitor:" + identity, TenantID: tenantID, UserID: ownerID, ServerID: serverID,
		Source: source, Severity: severity, RecommendedAction: alert.Message,
		TraceID: "ril-monitor-trace:" + identity, AuditID: "ril-monitor-audit:" + identity,
		ReceivedAt: firedAt, AlertRule: alert.RuleName, Title: alert.RuleName,
		ServiceID: firstNotificationLabel(alert.Labels, "service_id", "container_name"),
	})
	return err
}

func stableAlertIdentity(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:16])
}

func (n *productAlertNotifier) Name() string { return "kombify-notifications-outbox" }

func (n *productAlertNotifier) Notify(ctx context.Context, alert monitoring.Alert) error {
	recipient := firstNotificationLabel(alert.Labels, "auth0_user_id", "owner_subject_id", "owner_id")
	organizationID := firstNotificationLabel(alert.Labels, "organization_id", "tenant_id")
	serverID := firstNotificationLabel(alert.Labels, "server_id", "runtime_server_id", "agent_id", "worker_id", "node_id", "hostname", "host", "instance")
	if recipient == "" {
		var err error
		recipient, err = n.outbox.ResolveWorkerRecipient(ctx, organizationID, firstNotificationLabel(alert.Labels, "agent_id", "worker_id"))
		if err != nil {
			return err
		}
	}
	topic := "system.service-degraded"
	transition := "fired"
	occurredAt := alert.FiredAt
	if alert.ResolvedAt != nil {
		topic = "system.fix-applied"
		transition = "resolved"
		occurredAt = *alert.ResolvedAt
	}
	key := fmt.Sprintf("homelab-monitor:%s:%s:%s:%s:%s:%d", organizationID, recipient, serverID, alert.RuleName, transition, occurredAt.UTC().UnixNano())
	subject := alert.RuleName
	if name := monitoring.ContainerAlertName(alert.RuleName, alert.Labels); name != "" {
		key = "homelab-monitor:" + stableAlertIdentity(organizationID, recipient, serverID, alert.RuleName,
			name, alert.FiredAt.UTC().Format(time.RFC3339Nano), transition)
		subject = fmt.Sprintf("Container %s stopped", name)
		if alert.ResolvedAt != nil {
			subject = fmt.Sprintf("Container %s is running again", name)
		}
	} else if eventID := firstNotificationLabel(alert.Labels, "event_id"); eventID != "" {
		key = "homelab-monitor:" + stableAlertIdentity(organizationID, recipient,
			serverID, firstNotificationLabel(alert.Labels, "drive_id"), eventID, transition)
	}
	payload := map[string]any{
		"subject":     subject,
		"body":        alert.Message,
		"severity":    alert.Severity,
		"transition":  transition,
		"value":       alert.Value,
		"labels":      alert.Labels,
		"occurred_at": occurredAt.UTC().Format(time.RFC3339Nano),
		"source_app":  notificationSourceApp,
		"link_url":    "/dashboard/monitoring",
	}
	if serverID != "" {
		payload["server_id"] = serverID
	}
	return n.outbox.Enqueue(ctx, productnotifications.ProductEvent{
		Topic: topic, Auth0UserID: recipient, TenantID: organizationID, IdempotencyKey: key,
		Payload: payload,
	})
}

func firstNotificationLabel(labels map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(labels[key]); value != "" {
			return value
		}
	}
	return ""
}

func bootProductNotificationOutbox(v2 *v2Boot, edition config.Edition, log *logger.Logger) *productnotifications.Outbox {
	if v2 == nil || v2.db == nil || v2.db.DB == nil {
		return nil
	}
	if edition == config.EditionSelfHostOSS && strings.TrimSpace(os.Getenv("NOTIFICATIONS_ENGINE_URL")) == "" {
		log.Warn("notification_outbox_disabled", "reason", "self-hosted engine URL missing")
		return nil
	}
	client := productnotifications.NewEngineFromEnv()
	if !client.Configured() {
		log.Warn("notification_outbox_disabled", "reason", "Ed25519 signing key or engine URL missing")
		return nil
	}
	return productnotifications.NewOutbox(v2.db.DB, client, log.Logger)
}
