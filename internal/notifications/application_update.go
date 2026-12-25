package notifications

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/kombifyio/homelab/pkg/appreleases"
)

// ApplicationUpdateNotice carries only the public fields of one application
// update. Manual and automatic updates share the same Feed contract.
type ApplicationUpdateNotice struct {
	TenantID, OwnerID, JobID, ServiceID        string
	UseCase, TargetVersion, Result, ReasonCode string
	// Name is the application as its owner reads it.
	Name, PriorVersion string
	// Automatic marks an update Homelab started by the owner's setting.
	Automatic bool
	// DataReturned is set only for a return whose result proves that the data
	// was read back equal to its state before the update.
	DataReturned bool
	// Change is what the verified release feed states about the two versions.
	Change appreleases.Change

	image string
}

// noticeText is one Feed line: its kombify-Cloud catalog id, the parameters and
// the English text Cloud shows until its catalog has the id. {name}, {from}
// and {to} are the parameters.
type noticeText struct{ id, subject, body string }

func (t noticeText) render(params map[string]string) (subject, body string, message map[string]any) {
	pairs := make([]string, 0, 2*len(params))
	used := map[string]string{}
	for key, value := range params {
		pairs = append(pairs, "{"+key+"}", value)
		if strings.Contains(t.subject+t.body, "{"+key+"}") {
			used[key] = value
		}
	}
	replace := strings.NewReplacer(pairs...)
	subject, body = replace.Replace(t.subject), replace.Replace(t.body)
	return subject, body, map[string]any{
		"id": t.id, "params": used, "fallback_locale": "en", "fallback_subject": subject, "fallback_body": body,
	}
}

var (
	applicationUpdated = noticeText{"homelab.application.update.updated", "{name} was updated",
		"It now runs version {to}, before {from}."}
	applicationUpdatedNotes = noticeText{"homelab.application.update.updated-notes", "{name} was updated",
		"It now runs version {to}, before {from}. Open this message to read what is new."}
	applicationUpdatedSecurity = noticeText{"homelab.application.update.updated-security", "{name} was updated",
		"It now runs version {to}, before {from}. The update closes a known security gap."}
	applicationReturned = noticeText{"homelab.application.update.returned", "{name}: update failed",
		"Version {from} runs again."}
	applicationReturnedWithData = noticeText{"homelab.application.update.returned-with-data", "{name}: update failed",
		"Version {from} runs again. Your data is as it was before."}
	applicationReturnedAutomatic = noticeText{"homelab.application.update.returned-automatic", "{name}: update failed",
		"Version {from} runs again. Your data is as it was before. Homelab does not install version {to} by itself again."}
	applicationNotStarted = noticeText{"homelab.application.update.not-started", "{name}: update not started",
		"Its data could not be saved first, so nothing was changed. Check the free space on the server, then start the update to {to} yourself. Homelab does not try it again by itself."}
	applicationReturnFailed = noticeText{"homelab.application.update.return-failed", "{name} needs your attention",
		"The update to {to} did not work, and version {from} did not start again. Open {name} in Homelab and choose \"Return to old version\"."}
)

func (n ApplicationUpdateNotice) complete() bool {
	return strings.TrimSpace(n.TenantID) != "" && strings.TrimSpace(n.OwnerID) != "" &&
		strings.TrimSpace(n.JobID) != "" && strings.TrimSpace(n.ServiceID) != ""
}

func (n ApplicationUpdateNotice) Events() []ProductEvent {
	if !n.complete() {
		return nil
	}
	versions := n.PriorVersion != "" && n.TargetVersion != ""
	switch n.Result {
	case "updated":
		// One calm line. Without both versions it could not say what changed.
		if !versions {
			return nil
		}
		text := applicationUpdated
		switch {
		case n.Change.ClosesAdvisory:
			text = applicationUpdatedSecurity
		case n.Change.ReleaseNotesURL != "":
			text = applicationUpdatedNotes
		}
		return n.line(text, n.Change.ReleaseNotesURL, "info", "low", "in_app")
	case "rolled_back":
		if n.PriorVersion == "" {
			body := "The previous version runs again."
			if n.DataReturned {
				body += " Your data is as it was before."
			}
			return n.events(n.displayName()+": update failed", body, "services.applicationUpdateReturned",
				nil, "", "warning", "normal", "in_app", "push")
		}
		text := applicationReturned
		if n.DataReturned {
			text = applicationReturnedWithData
			if n.Automatic {
				text = applicationReturnedAutomatic
			}
		}
		return n.line(text, "", "warning", "normal", "in_app", "push")
	case "refused":
		// A person who started the update reads the refusal on the page.
		if !n.Automatic || n.ReasonCode != "checkpoint_failed" {
			return nil
		}
		return n.line(applicationNotStarted, "", "info", "normal", "in_app")
	case "rollback_failed":
		if versions {
			return n.line(applicationReturnFailed, "", "critical", "high", "in_app", "push")
		}
		return n.events("Application update needs your attention",
			"The update could not restore the previous version. Open the application to check its status.",
			"services.applicationUpdateRollbackFailed", nil, "", "critical", "high", "in_app", "push")
	case "unresolved":
		return n.events("Application update needs your attention",
			"Homelab could not confirm the update result. Open the application to check which version is running.",
			"services.applicationUpdateUnresolved", nil, "", "critical", "high", "in_app", "push")
	}
	return nil
}

func (n ApplicationUpdateNotice) displayName() string {
	if name := strings.TrimSpace(n.Name); name != "" {
		return name
	}
	return n.UseCase
}

func (n ApplicationUpdateNotice) line(text noticeText, link, severity, priority string, channels ...string) []ProductEvent {
	subject, body, message := text.render(map[string]string{"name": n.displayName(), "from": n.PriorVersion, "to": n.TargetVersion})
	return n.events(subject, body, text.id, message, link, severity, priority, channels...)
}

func (n ApplicationUpdateNotice) events(subject, body, messageID string, message map[string]any, link, severity, priority string, channels ...string) []ProductEvent {
	// The service sheet resolves the owning application from its component ID.
	deepLink := link
	if deepLink == "" {
		deepLink = "/services?service=" + url.QueryEscape(n.ServiceID)
	}
	payload := map[string]any{
		"subject": subject, "message_id": messageID, "severity": severity, "body": body,
		"service_id": n.ServiceID, "use_case": n.UseCase, "job_id": n.JobID, "link_url": deepLink,
		"target_version": n.TargetVersion, "reason_code": n.ReasonCode,
	}
	if message != nil {
		payload["application_name"], payload["prior_version"] = n.Name, n.PriorVersion
	}
	events := make([]ProductEvent, 0, len(channels))
	for _, channel := range channels {
		events = append(events, ProductEvent{
			Topic: "application.update", Channel: channel, Auth0UserID: n.OwnerID, TenantID: n.TenantID,
			IdempotencyKey: fmt.Sprintf("homelab:application-update:%s:%s:%s", n.JobID, n.Result, channel),
			Payload:        payload, SourceApp: "homelab", EventKey: "application.update." + n.Result,
			SubjectRef: "service:" + n.ServiceID, DeepLink: deepLink, GroupKey: "homelab:application-update:" + n.ServiceID, Priority: priority,
			Message: message,
		})
	}
	return events
}
