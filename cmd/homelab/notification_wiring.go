package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	storageauth "github.com/kombifyio/homelab/pkg/auth"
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
	ResolveServerName(context.Context, string, string) (string, error)
	Enqueue(context.Context, productnotifications.ProductEvent) error
}

const notificationSourceApp = "homelab"

const driveNotificationEventKey = "monitoring.drive_health"

// The Services page selects the canonical runtime row from this one query
// value. Neither a server ID nor a StackKit control key identifies that row.
func serviceNotificationLink(serviceID string) string {
	return "/services?service=" + url.QueryEscape(serviceID)
}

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
	title := alert.RuleName
	if notice, ok := monitoring.DriveNoticeFor(alert, ""); ok {
		title = notice.Subject
	}
	_, _, err := n.outbox.Emit(ctx, signals.Observation{
		DedupeKey: "monitor:" + identity, TenantID: tenantID, UserID: ownerID, ServerID: serverID,
		Source: source, Severity: severity, RecommendedAction: alert.Message,
		TraceID: "ril-monitor-trace:" + identity, AuditID: "ril-monitor-audit:" + identity,
		ReceivedAt: firedAt, AlertRule: alert.RuleName, Title: title,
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
	// The owner has the node.unreachable notice and gets node.recovered.
	if monitoring.PartOfServerOutage(alert) {
		return nil
	}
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
		"link_url":    "/monitoring",
	}
	if serverID != "" {
		payload["server_id"] = serverID
	}
	event := productnotifications.ProductEvent{
		Topic: topic, Auth0UserID: recipient, TenantID: organizationID, IdempotencyKey: key,
		Payload: payload,
	}
	n.describeDrive(ctx, &event, alert, organizationID)
	return n.outbox.Enqueue(ctx, event)
}

// describeDrive gives the Feed entry of a drive alert its own title and text.
// Cloud shows them in the reader's language by message id; the English text is
// the fallback. Other alerts stay as they are. The server name is only an
// addition, so a failed lookup never holds back the warning.
func (n *productAlertNotifier) describeDrive(ctx context.Context, event *productnotifications.ProductEvent, alert monitoring.Alert, organizationID string) {
	if _, ok := monitoring.DriveNoticeFor(alert, ""); !ok {
		return
	}
	serverName, err := n.outbox.ResolveServerName(ctx, organizationID, firstNotificationLabel(alert.Labels, "server_id"))
	if err != nil {
		logger.Get().Warn("drive_notice_server_name_unavailable", "error", err)
	}
	notice, _ := monitoring.DriveNoticeFor(alert, serverName)
	event.Payload["subject"], event.Payload["body"] = notice.Subject, notice.Body
	event.SourceApp, event.EventKey = notificationSourceApp, driveNotificationEventKey
	event.DeepLink = "/monitoring"
	if notice.MessageID != "" {
		event.Message = map[string]any{
			"id": notice.MessageID, "params": notice.Params, "fallback_locale": "en",
			"fallback_subject": notice.Subject, "fallback_body": notice.Body,
		}
	}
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
	// A Feed item can be opened on a different product's origin. Only the
	// registered hosted deployment can send its users to the public app.
	origin := ""
	if edition == config.EditionSaaSStandalone || edition == config.EditionSaaSEmbedded {
		if public := config.PublicOriginFromEnv(); public == "https://homelab.kombify.io" {
			origin = public
		}
	}
	outbox := productnotifications.NewOutbox(v2.db.DB, client, log.Logger, origin)
	outbox.WithBackupStoreEncryptor(storageauth.GetEncryptor())
	return outbox
}
