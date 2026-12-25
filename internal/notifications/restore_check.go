package notifications

import (
	"net/url"
	"strings"
)

// The restore test Homelab repeats for every home. kombify-Cloud holds the texts
// of these ids in the product languages
// (services/notifications/internal/messagecatalog/catalogs/homelab.*.json).
const (
	MessageRestoreCheckPassed     = "homelab.restore_check.passed"
	MessageRestoreCheckBackup     = "homelab.restore_check.failed_backup"
	MessageRestoreCheckApps       = "homelab.restore_check.failed_apps"
	MessageRestoreCheckUnfinished = "homelab.restore_check.failed_unfinished"

	restoreCheckServer = "{server}"
)

type restoreCheckText struct{ title, body string }

// restoreCheckTexts are the English fallbacks, equal to the Cloud catalog
// entries. The server name stands in the title only, as in the backup notices of
// pkg/guardposture/notices.go.
var restoreCheckTexts = map[string]restoreCheckText{
	MessageRestoreCheckPassed: {
		title: "Backup works: " + restoreCheckServer,
		body:  "Homelab restored the newest backup of this server for a test, and it came back complete. Nothing on the server was changed.",
	},
	MessageRestoreCheckBackup: {
		title: "Backup test failed: " + restoreCheckServer,
		body:  "The newest backup of this server did not come back complete. The data on the server itself was not touched. Homelab makes a new backup every night and repeats the test by itself.",
	},
	MessageRestoreCheckApps: {
		title: "Backup test not finished: " + restoreCheckServer,
		body:  "Not everything on this server was running, so the backup could not be tested. Homelab repeats the test by itself. Open the server in Homelab to see what is not running.",
	},
	MessageRestoreCheckUnfinished: {
		title: "Backup test not finished: " + restoreCheckServer,
		body:  "Homelab does not know yet whether the newest backup of this server can be restored. It repeats the test by itself in one of the next nights. You do not need to do anything now.",
	},
}

// RestoreCheckNotice is one line about the restore test of one server.
type RestoreCheckNotice struct {
	TenantID, OwnerID, ServerID, ServerName, JobID string
	// MessageID is one of the ids above, empty when only an open line closes.
	MessageID string
	// ClosesJob is the failed test whose line in the feed ends with this one.
	ClosesJob string
}

func restoreCheckKey(jobID, what string) string {
	return "homelab:restore-check:" + jobID + ":" + what + ":in_app"
}

// Events returns the feed events of the notice, nil for an incomplete one. They
// stay in the feed: a test that passed interrupts nobody, and one that failed is
// repeated by Homelab itself.
func (n RestoreCheckNotice) Events() []ProductEvent {
	if strings.TrimSpace(n.TenantID) == "" || strings.TrimSpace(n.OwnerID) == "" || strings.TrimSpace(n.ServerID) == "" || strings.TrimSpace(n.JobID) == "" {
		return nil
	}
	base := ProductEvent{
		Channel: "in_app", Auth0UserID: n.OwnerID, TenantID: n.TenantID, SourceApp: "homelab", RequireFeedReceipt: true,
	}
	var events []ProductEvent
	if n.ClosesJob != "" {
		closing := base
		closing.Topic, closing.EventKey, closing.ResolvesDelivery = "system.service-degraded", "backup.restore_check.resolved", true
		closing.GroupKey = "homelab:restore-check:" + n.ClosesJob
		closing.IdempotencyKey, closing.AfterDeliveryKey = restoreCheckKey(n.ClosesJob, "resolved"), restoreCheckKey(n.ClosesJob, "failed")
		events = append(events, closing)
	}
	text, ok := restoreCheckTexts[n.MessageID]
	if !ok {
		return events
	}
	event, what, severity := base, "failed", "warning"
	event.Topic, event.EventKey, event.Actionable = "system.service-degraded", "backup.restore_check.failed", true
	if n.MessageID == MessageRestoreCheckPassed {
		what, severity = "passed", "info"
		event.Topic, event.EventKey, event.Actionable = "system.fix-applied", "backup.restore_check.passed", false
	}
	link := "/monitoring/" + url.PathEscape(n.ServerID)
	// Cloud refuses a whole notice whose fallback title could be markup. Its
	// catalog title still carries the name.
	name, shown := strings.TrimSpace(n.ServerName), strings.TrimSpace(n.ServerName)
	if lower := strings.ToLower(name); name == "" || strings.Contains(lower, "<") || strings.Contains(lower, "javascript") {
		shown = "your server"
	}
	subject := strings.Replace(text.title, restoreCheckServer, shown, 1)
	event.IdempotencyKey, event.GroupKey = restoreCheckKey(n.JobID, what), "homelab:restore-check:"+n.JobID
	event.SubjectRef, event.DeepLink, event.Priority = "server:"+n.ServerID, link, "normal"
	event.Payload = map[string]any{
		"subject": subject, "body": text.body, "severity": severity, "server_id": n.ServerID, "job_id": n.JobID,
		"link_url": link, "source_app": "homelab", "event_key": event.EventKey,
	}
	if name != "" {
		event.Message = map[string]any{"id": n.MessageID, "params": map[string]string{"server": name},
			"fallback_locale": "en", "fallback_subject": subject, "fallback_body": text.body}
	}
	return append(events, event)
}
