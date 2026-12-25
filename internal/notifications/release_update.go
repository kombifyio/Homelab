package notifications

import (
	"fmt"
	"strings"
	"time"
)

// ReleaseUpdateNotice tells the owner how the update of their home's software
// (its StackKits release) ended. Home is what the node proved, one of
// controlplane.StackKitsHome*, or empty when nothing is confirmed.
type ReleaseUpdateNotice struct {
	TenantID, OwnerID, JobID, StackID, StackKitID, NodeID string
	From, To, Home, State                                 string
	// Security is true when a release note marks a security fix for this home.
	Security bool
	// Changes are the most relevant release notes, as released.
	Changes      []string
	ChangelogURL string
	CompletedAt  time.Time
	// Late is the answer of a server that came after the update's job had ended.
	Late bool
}

var (
	releaseUpdated = noticeText{"homelab.release.update.updated", "Homelab was updated",
		"It now runs version {to}, before {from}. Open this message to read what is new."}
	releaseUpdatedVersion = noticeText{"homelab.release.update.updated-version", "Homelab was updated",
		"It now runs version {to}, before {from}."}
	releaseUpdatedChanges = noticeText{"homelab.release.update.updated-changes", "Homelab was updated",
		"It now runs version {to}, before {from}. What is new: {changes}"}
	releaseUpdatedSecurity = noticeText{"homelab.release.update.updated-security", "Homelab was updated",
		"It now runs version {to}, before {from}. The update closes a security gap: {changes}"}
	releaseReturned = noticeText{"homelab.release.update.returned", "Homelab: update failed",
		"Version {from} runs again."}
	releaseReturnedWithData = noticeText{"homelab.release.update.returned-with-data", "Homelab: update failed",
		"Version {from} runs again. Your data is as it was before."}
	releaseNotStarted = noticeText{"homelab.release.update.not-started", "Homelab: update not started",
		"Nothing was changed. Open Homelab to see what version {to} needs."}
	releaseUnfinished = noticeText{"homelab.release.update.unfinished", "Homelab: update stopped partway",
		"The update to version {to} stopped partway, and the previous version is not confirmed. Open Homelab and approve the update again to finish it."}
	releaseUnknown = noticeText{"homelab.release.update.unknown", "Homelab: update not confirmed",
		"Open Homelab to see which version your home runs before you start the update to {to} again."}
)

// Events returns the one line of a finished update: in the Feed only when it
// succeeded, also as a push when the owner should know that it did not.
func (n ReleaseUpdateNotice) Events() []ProductEvent {
	if n.TenantID == "" || n.OwnerID == "" || n.JobID == "" || n.StackID == "" || n.To == "" {
		return nil
	}
	text, severity, priority, link := releaseUnknown, "warning", "high", "/dashboard"
	channels := []string{"in_app", "push"}
	switch n.Home {
	case "updated":
		if n.From == "" {
			return nil
		}
		severity, priority, channels = "info", "low", channels[:1]
		text, link = releaseUpdated, n.ChangelogURL
		if link == "" {
			text = releaseUpdatedVersion
		}
		if len(n.Changes) != 0 {
			text = releaseUpdatedChanges
			if n.Security {
				text = releaseUpdatedSecurity
			}
		}
	case "returned", "returned_with_data":
		if n.From == "" {
			break
		}
		priority, text = "normal", releaseReturned
		if n.Home == "returned_with_data" {
			text = releaseReturnedWithData
		}
	case "unchanged":
		priority, text = "normal", releaseNotStarted
	case "unfinished":
		severity, text = "critical", releaseUnfinished
	}
	if link == "" {
		link = "/dashboard"
	}
	subject, body, message := text.render(map[string]string{"from": n.From, "to": n.To, "changes": strings.Join(n.Changes, "; ")})
	payload := map[string]any{
		"subject": subject, "body": body, "message_id": text.id, "severity": severity, "link_url": link,
		"stackkit_id": n.StackKitID, "kit_deployment_id": n.StackID, "node_id": n.NodeID, "job_id": n.JobID,
		"operation": "update", "state": n.State, "home": n.Home, "prior_version": n.From, "target_version": n.To,
		"occurred_at": n.CompletedAt.UTC().Format(time.RFC3339Nano),
	}
	eventKey := "stackkit.update." + n.State
	delivery := eventKey
	if n.Late {
		// The job's own notice, if there was one, could not say how it ended.
		delivery += ":late"
	}
	events := make([]ProductEvent, 0, len(channels))
	for _, channel := range channels {
		events = append(events, ProductEvent{
			Topic: "jobs.completed", Channel: channel, Auth0UserID: n.OwnerID, TenantID: n.TenantID,
			IdempotencyKey: fmt.Sprintf("homelab:stackkit:%s:%s:%s", n.JobID, delivery, channel),
			Payload:        payload, SourceApp: "homelab", EventKey: eventKey,
			SubjectRef: "stackkit:" + n.StackKitID, DeepLink: link,
			GroupKey: "kit_deployment:" + n.StackID, Priority: priority, Message: message,
		})
	}
	return events
}
