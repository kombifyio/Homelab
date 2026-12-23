package notifications

import (
	"fmt"
	"net/url"
	"strings"
)

// ApplicationUpdateNotice carries only the public fields of one application
// update. Manual and automatic updates share the same Feed contract.
type ApplicationUpdateNotice struct {
	TenantID, OwnerID, JobID, ServiceID        string
	UseCase, TargetVersion, Result, ReasonCode string
}

func (n ApplicationUpdateNotice) Events() []ProductEvent {
	if strings.TrimSpace(n.TenantID) == "" || strings.TrimSpace(n.OwnerID) == "" || strings.TrimSpace(n.JobID) == "" || strings.TrimSpace(n.ServiceID) == "" {
		return nil
	}
	var messageID, body string
	switch n.Result {
	case "rollback_failed":
		messageID, body = "services.applicationUpdateRollbackFailed", "The update could not restore the previous version. Open the application to check its status."
	case "unresolved":
		messageID, body = "services.applicationUpdateUnresolved", "Homelab could not confirm the update result. Open the application to check which version is running."
	default:
		return nil
	}
	return n.events("Application update needs your attention", body, messageID, "critical", "high")
}

func (n ApplicationUpdateNotice) events(subject, body, messageID, severity, priority string) []ProductEvent {
	// The service sheet resolves the owning application from its component ID.
	deepLink := "/services?service=" + url.QueryEscape(n.ServiceID)
	payload := map[string]any{
		"subject": subject, "message_id": messageID, "severity": severity, "body": body,
		"service_id": n.ServiceID, "use_case": n.UseCase, "job_id": n.JobID, "link_url": deepLink,
		"target_version": n.TargetVersion, "reason_code": n.ReasonCode,
	}
	events := make([]ProductEvent, 0, 2)
	for _, channel := range []string{"in_app", "push"} {
		events = append(events, ProductEvent{
			Topic: "application.update", Channel: channel, Auth0UserID: n.OwnerID, TenantID: n.TenantID,
			IdempotencyKey: fmt.Sprintf("homelab:application-update:%s:%s:%s", n.JobID, n.Result, channel),
			Payload:        payload, SourceApp: "homelab", EventKey: "application.update." + n.Result,
			SubjectRef: "service:" + n.ServiceID, DeepLink: deepLink, GroupKey: "homelab:application-update:" + n.ServiceID, Priority: priority,
		})
	}
	return events
}
