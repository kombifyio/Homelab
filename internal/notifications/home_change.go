package notifications

import (
	"fmt"
	"time"
)

// HomeChangeNotice tells the owner that a repair or a change set of the home
// failed and that the state from before it did not come back either.
type HomeChangeNotice struct {
	TenantID, OwnerID, JobID, StackID, NodeID string
	At                                        time.Time
}

var homeChangeNotReturned = noticeText{"homelab.home.change.not-returned", "Change failed",
	"Some applications may not run. Open Homelab and start the change again."}

// Events returns the one line of the change, however often its end is reported.
func (n HomeChangeNotice) Events() []ProductEvent {
	if n.TenantID == "" || n.OwnerID == "" || n.JobID == "" || n.StackID == "" {
		return nil
	}
	const link, eventKey = "/dashboard", "stackkit.change.not-returned"
	subject, body, message := homeChangeNotReturned.render(nil)
	payload := map[string]any{
		"subject": subject, "body": body, "message_id": homeChangeNotReturned.id, "severity": "critical", "link_url": link,
		"kit_deployment_id": n.StackID, "node_id": n.NodeID, "job_id": n.JobID,
		"operation": "change", "state": "failed", "occurred_at": n.At.UTC().Format(time.RFC3339Nano),
	}
	var events []ProductEvent
	for _, channel := range []string{"in_app", "push"} {
		events = append(events, ProductEvent{
			Topic: "jobs.completed", Channel: channel, Auth0UserID: n.OwnerID, TenantID: n.TenantID,
			IdempotencyKey: fmt.Sprintf("homelab:stackkit:%s:%s:%s", n.JobID, eventKey, channel),
			Payload:        payload, SourceApp: "homelab", EventKey: eventKey,
			SubjectRef: "kit_deployment:" + n.StackID, DeepLink: link,
			GroupKey: "kit_deployment:" + n.StackID, Priority: "high", Message: message,
		})
	}
	return events
}
