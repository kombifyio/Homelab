package notifications

import (
	"fmt"
	"strings"
)

// ApplicationMoveTopic is the kombify-Cloud notification topic of the owner's
// move notices (homelab/docs/APPLICATION-MOVE-UNWIND.md, sections 0 and 11).
// Cloud refuses an unseeded topic with 400 unknown_topic, which the outbox
// treats as final on the first attempt.
const ApplicationMoveTopic = "application.move"

// applicationMoveLink is where the owner continues: the Services page.
const applicationMoveLink = "/services"

// applicationMoveSourceApp is the producing product; the notice goes to the
// owner's feed and to their devices.
const applicationMoveSourceApp = "homelab"

// The channels of a move notice, the topic's default channels.
const (
	applicationMoveChannelInApp = "in_app"
	applicationMoveChannelPush  = "push"
)

var applicationMoveChannels = []string{applicationMoveChannelInApp, applicationMoveChannelPush}

// applicationMoveCopy is one notice's catalog id and its English fallback,
// equal to the kombify-Cloud catalog entry of the same id.
type applicationMoveCopy struct{ messageID, subject, body string }

var applicationMoveCopies = map[string]applicationMoveCopy{
	"interrupted": {
		messageID: "homelab.application.move.interrupted",
		subject:   "Application move interrupted",
		body:      "The move was interrupted. The application is paused on its original server and its data is still there. Open Services to continue.",
	},
	"support_required": {
		messageID: "homelab.application.move.support_required",
		subject:   "Application move needs support",
		body:      "The move could not be finished automatically. Open Services for details and contact support.",
	},
}

// ApplicationMoveNotice is one notice of a move: interrupted or
// support_required, at the unwind epoch the deciding job ended at. A move
// names a use case or workloads, never a service, so it does not reuse
// ApplicationUpdateNotice.
type ApplicationMoveNotice struct {
	TenantID, OwnerID, MoveID, SourceStackID, Event string
	Epoch                                           int
	UseCase                                         string
	Workloads                                       []string
}

// Events returns the in-app and push events of the notice, each idempotent
// per move, event, epoch and channel; nil for an incomplete notice.
func (n ApplicationMoveNotice) Events() []ProductEvent {
	text, ok := applicationMoveCopies[n.Event]
	if !ok || strings.TrimSpace(n.TenantID) == "" || strings.TrimSpace(n.OwnerID) == "" ||
		strings.TrimSpace(n.MoveID) == "" || strings.TrimSpace(n.SourceStackID) == "" || n.Epoch < 0 {
		return nil
	}
	payload := map[string]any{"job_id": n.MoveID, "link_url": applicationMoveLink}
	if useCase := strings.TrimSpace(n.UseCase); useCase != "" {
		payload["use_case"] = useCase
	}
	if len(n.Workloads) > 0 {
		payload["workloads"] = append([]string(nil), n.Workloads...)
	}
	message := map[string]any{
		"id": text.messageID, "fallback_locale": "en",
		"fallback_subject": text.subject, "fallback_body": text.body,
	}
	events := make([]ProductEvent, 0, 2)
	for _, channel := range applicationMoveChannels {
		events = append(events, ProductEvent{
			Topic: ApplicationMoveTopic, Channel: channel, Auth0UserID: n.OwnerID, TenantID: n.TenantID,
			IdempotencyKey: fmt.Sprintf("homelab:application-move:%s:%s:%d:%s", n.MoveID, n.Event, n.Epoch, channel),
			Payload:        payload, SourceApp: applicationMoveSourceApp, EventKey: "application.move." + n.Event,
			SubjectRef: "stack:" + n.SourceStackID, DeepLink: applicationMoveLink,
			GroupKey: "homelab:application-move:" + n.MoveID, Priority: "high", Message: message,
		})
	}
	return events
}
