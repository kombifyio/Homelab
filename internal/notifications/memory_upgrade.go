package notifications

import (
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// MemoryUpgradeStage is the step of the free memory move the owner is told of.
type MemoryUpgradeStage string

const (
	MemoryUpgradeOffered    MemoryUpgradeStage = "offered"
	MemoryUpgradeStarted    MemoryUpgradeStage = "started"
	MemoryUpgradeFinished   MemoryUpgradeStage = "finished"
	MemoryUpgradeRolledBack MemoryUpgradeStage = "rolled-back"
)

// MemoryUpgradeNotice tells the owner about the free move of a server to more
// memory.
type MemoryUpgradeNotice struct {
	TenantID, OwnerID, ReplacementID, StackID string
	Stage                                     MemoryUpgradeStage
	FromGB, ToGB                              int
	ExpiresAt, At                             time.Time
}

var memoryUpgradeTexts = map[MemoryUpgradeStage]noticeText{
	MemoryUpgradeOffered: {"homelab.server.memory-upgrade.offered", "Free memory upgrade for your server",
		"kombify can move your server from {from} GB to {to} GB at no cost. Your apps are unavailable until the data is on the new server. Answer by {date}."},
	MemoryUpgradeStarted: {"homelab.server.memory-upgrade.started", "Memory upgrade started",
		"Your server moves from {from} GB to {to} GB. Your apps are unavailable until the data is on the new server."},
	MemoryUpgradeFinished: {"homelab.server.memory-upgrade.finished", "Memory upgrade finished",
		"Your server now has {to} GB of memory, at no cost."},
	MemoryUpgradeRolledBack: {"homelab.server.memory-upgrade.rolled-back", "Memory upgrade undone",
		"Your server stays at {from} GB. Open Homelab to see where it stands."},
}

// Events returns the lines of one stage, once per move.
func (n MemoryUpgradeNotice) Events() []ProductEvent {
	text, ok := memoryUpgradeTexts[n.Stage]
	if !ok || n.TenantID == "" || n.OwnerID == "" || n.ReplacementID == "" || n.StackID == "" {
		return nil
	}
	link := "/dashboard?memory_upgrade=" + url.QueryEscape(n.StackID)
	eventKey := "server.memory-upgrade." + string(n.Stage)
	subject, body, message := text.render(map[string]string{
		"from": strconv.Itoa(n.FromGB), "to": strconv.Itoa(n.ToGB), "date": n.ExpiresAt.UTC().Format("2 January 2006"),
	})
	payload := map[string]any{
		"subject": subject, "body": body, "message_id": text.id, "link_url": link,
		"kit_deployment_id": n.StackID, "occurred_at": n.At.UTC().Format(time.RFC3339Nano),
	}
	var events []ProductEvent
	for _, channel := range []string{"in_app", "push"} {
		events = append(events, ProductEvent{
			Topic: "jobs.completed", Channel: channel, Auth0UserID: n.OwnerID, TenantID: n.TenantID,
			IdempotencyKey: fmt.Sprintf("homelab:memory-upgrade:%s:%s:%s", n.ReplacementID, n.Stage, channel),
			Payload:        payload, SourceApp: "homelab", EventKey: eventKey,
			SubjectRef: "kit_deployment:" + n.StackID, DeepLink: link,
			GroupKey: "memory-upgrade:" + n.ReplacementID, Priority: "high", Message: message,
		})
	}
	return events
}
