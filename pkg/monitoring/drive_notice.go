package monitoring

import "strings"

// driveNoticePrefix starts the catalog id of every drive notice. kombify-Cloud
// holds the texts of these ids in the product languages
// (services/notifications/internal/messagecatalog/catalogs/homelab.*.json).
const driveNoticePrefix = "homelab.monitoring.drive_health."

const (
	driveCategoryHardware = "hardware"
	driveCodeDisconnected = "disconnected"
	driveCodeStale        = "stale"
	driveEvidencePath     = "device_path"
	driveEvidenceModel    = "model"
	// driveEvidenceLastReading is in every condition about lost readings: when
	// they were last there.
	driveEvidenceLastReading = "last_reading_at"
	// driveEvidenceUnreachable is in a condition that accompanies an outage the
	// owner already has a notice about. It is a label of the alert as well.
	driveEvidenceUnreachable = "server_unreachable_since"

	alertLabelMessageID = "message_id"
	alertLabelDriveName = "drive_name"
)

// DriveNotice is what a person reads about one drive condition. The names stand
// in the title only: Feed clients show the body as plain text, and Cloud
// escapes parameters in a body for Markdown.
type DriveNotice struct {
	// MessageID and Params name the catalog text. MessageID is empty when a name
	// the catalog title needs is unknown; the English text then leaves it out.
	MessageID string
	Params    map[string]string
	Subject   string
	Body      string
}

// driveNoticeText is the English text, equal to the Cloud catalog entry.
type driveNoticeText struct {
	title, body string
	// namesDrive: the title names one drive, not only the server.
	namesDrive bool
}

var driveNoticeTexts = map[string]driveNoticeText{
	"check_stopped": {
		title: "Drive check has stopped",
		body:  "Homelab has had no report for a while and cannot tell whether the drives are healthy. Check that the server is switched on, online and running Guard.",
	},
	"check_unavailable": {
		title: "Drives cannot be checked",
		body:  "Homelab gets no health readings from the drives of this server. Check that Guard may access them and that a drive check tool such as smartmontools is installed.",
	},
	"readings_incomplete": {
		title: "Drive cannot be checked fully", namesDrive: true,
		body: "Some health readings of this drive are missing. Check that Guard may access the drive.",
	},
	"missing": {
		title: "Drive is missing", namesDrive: true,
		body: "This drive was there before and is no longer found. Check its connection, unless you removed or replaced it.",
	},
	"failing": {
		title: "Drive may be failing", namesDrive: true,
		body: "This drive reports a hardware problem. Back up your data now, then check or replace the drive.",
	},
	"wearing_out": {
		title: "Drive is wearing out", namesDrive: true,
		body: "This drive has used most of its rated lifetime. Check your backups and plan a replacement.",
	},
	"too_hot": {
		title: "Drive is too hot", namesDrive: true,
		body: "This drive has reached a temperature limit. Check the cooling and airflow, and reduce the load until it cools down.",
	},
	"errors_recorded": {
		title: "Drive has recorded errors", namesDrive: true,
		body: "This alone does not mean that the drive is failing. Check that your backups are current and watch whether more errors appear.",
	},
	"check_resumed": {
		title: "Drive check is running again",
		body:  "Homelab receives reports about the drives of this server again.",
	},
	"drive_checked_again": {
		title: "Drive is being checked again", namesDrive: true,
		body: "Homelab receives reports about this drive again.",
	},
	"reconnected": {
		title: "Drive is connected again", namesDrive: true,
		body: "Homelab has found this drive again.",
	},
	"no_longer_reported": {
		title: "Drive no longer reports the problem", namesDrive: true,
		body: "The latest check did not show the problem again. Keep your backups current, because it can come back.",
	},
}

// driveNoticeKind selects the text of a condition. Several condition codes
// share one text when they ask the same of the person; the rule name and the
// evidence keep the exact code.
func driveNoticeKind(a DriveAlert) string {
	resolved := a.ResolvedAt != nil
	// A drive that Guard cannot identify has a path and no id.
	oneDrive := a.DriveID != "" || strings.TrimSpace(a.Evidence[driveEvidencePath]) != ""
	if a.Category == driveCategoryHardware {
		switch {
		case resolved:
			return "no_longer_reported"
		case a.Code == "temperature":
			return "too_hot"
		case a.Code == "wear":
			return "wearing_out"
		case a.Severity == "critical":
			return "failing"
		}
		return "errors_recorded"
	}
	switch {
	case a.Code == driveCodeDisconnected && resolved:
		return "reconnected"
	case a.Code == driveCodeDisconnected:
		return "missing"
	case resolved && oneDrive:
		return "drive_checked_again"
	case resolved:
		return "check_resumed"
	case a.Code == "observation":
		return "readings_incomplete"
	case a.Code == "collection":
		return "check_unavailable"
	}
	return "check_stopped"
}

// driveName is how a person finds the drive: its model and its path on the
// server, or empty when neither is known.
func driveName(evidence map[string]string) string {
	model, path := strings.TrimSpace(evidence[driveEvidenceModel]), strings.TrimSpace(evidence[driveEvidencePath])
	if model != "" && path != "" {
		return model + " (" + path + ")"
	}
	return model + path
}

// PartOfServerOutage says whether a drive alert only accompanies an outage of
// its server that the owner already has a notice about.
func PartOfServerOutage(alert Alert) bool { return alert.Labels[driveEvidenceUnreachable] != "" }

// DriveNoticeFor returns the notice of a drive health alert, and false for
// every other alert. serverName is the name the person gave the server, or
// empty when it is unknown.
func DriveNoticeFor(alert Alert, serverName string) (DriveNotice, bool) {
	messageID := alert.Labels[alertLabelMessageID]
	kind, ok := strings.CutPrefix(messageID, driveNoticePrefix)
	if !ok {
		return DriveNotice{}, false
	}
	text, ok := driveNoticeTexts[kind]
	if !ok {
		return DriveNotice{}, false
	}
	notice := DriveNotice{MessageID: messageID, Params: map[string]string{}, Subject: text.title, Body: text.body}
	if text.namesDrive {
		if drive := alert.Labels[alertLabelDriveName]; drive != "" {
			notice.Params["drive"] = drive
			notice.Subject += ": " + drive
		} else {
			notice.MessageID = ""
		}
	}
	if serverName = strings.TrimSpace(serverName); serverName != "" {
		notice.Params["server"] = serverName
		notice.Subject += " on " + serverName
	} else {
		notice.MessageID = ""
	}
	return notice, true
}
