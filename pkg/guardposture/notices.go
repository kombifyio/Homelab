package guardposture

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// noticePrefix starts the catalog id of every backup notice. kombify-Cloud holds
// the texts of these ids in the product languages
// (services/notifications/internal/messagecatalog/catalogs/homelab.*.json).
const noticePrefix = "homelab.guard."

// backupEventKeys are the findings whose notice is written in plain language.
var backupEventKeys = map[string]string{
	keyBackupMissing: "guard.backup_missing",
	keyBackupStale:   "guard.backup_stale",
	keyBackupBlocked: "guard.backup_blocked",
	keyDrillStale:    "guard.restore_drill_stale",
	keyBackupDrive:   "guard.backup_drive_outdated",
}

// noticeServer stands where the catalog texts have {$server}.
const noticeServer = "{server}"

// noticeText is the English text, equal to the Cloud catalog entry. The server
// name stands in the title only: Feed clients show the body as plain text, and
// Cloud escapes parameters in a body for Markdown.
type noticeText struct{ title, body string }

var noticeTexts = map[string]noticeText{
	"backup_missing": {
		title: noticeServer + " has no current backup",
		body:  "Homelab has found no current backup of this server. If something breaks, your data may be lost. Keep the server switched on overnight, and open it in Homelab if this does not change.",
	},
	"backup_missing_resolved": {
		title: noticeServer + " is backed up now",
		body:  "Homelab has found a backup of this server. You do not need to do anything.",
	},
	"backup_stale": {
		title: "The backup of " + noticeServer + " is out of date",
		body:  "There has been no new backup for some time. If something breaks, your latest changes are lost. Check that the server is switched on overnight, and open it in Homelab if no new backup appears.",
	},
	"backup_stale_resolved": {
		title: noticeServer + " is backed up again",
		body:  "Homelab has found a new backup of this server. You do not need to do anything.",
	},
	"backup_blocked": {
		title: noticeServer + " cannot be backed up",
		body:  "No backup runs because the server cannot read the settings of your homelab. Open the server in Homelab and check its backup.",
	},
	"backup_blocked_resolved": {
		title: noticeServer + " can be backed up again",
		body:  "Homelab can read the backup of this server again. You do not need to do anything.",
	},
	"restore_check_overdue": {
		title: "The restore test of " + noticeServer + " is overdue",
		body:  "It has not been checked for a long time whether a backup of this server can be restored. Open the server in Homelab and check its backup.",
	},
	"restore_check_overdue_resolved": {
		title: "The backup of " + noticeServer + " passed a restore test",
		body:  "A backup of this server was restored for a test. You do not need to do anything.",
	},
	"backup_drive_missing": {
		title: "The backup drive of " + noticeServer + " is missing",
		body:  "The backup drive is not connected and has not received a new copy for a long time. Plug it into the server again. The copy is then updated with the next backup.",
	},
	"backup_drive_outdated": {
		title: noticeServer + " has no current second backup copy",
		body:  "The backup drive has not received a new copy for a long time. Open the server in Homelab and check the drive.",
	},
	"backup_drive_resolved": {
		title: "The second backup copy of " + noticeServer + " is up to date again",
		body:  "The backup drive holds a current copy again. You do not need to do anything.",
	},
}

// noticeKind selects the text of a backup finding, or empty for every other one.
func noticeKind(e AlertEvent) string {
	kind := ""
	switch e.Key {
	case keyBackupMissing:
		kind = "backup_missing"
	case keyBackupStale:
		kind = "backup_stale"
	case keyBackupBlocked:
		kind = "backup_blocked"
		if e.ReasonCode == stackkitcommand.BackupConfigurationStale {
			// The settings are readable, only no new backup appears.
			kind = "backup_missing"
		}
	case keyDrillStale:
		kind = "restore_check_overdue"
	case keyBackupDrive:
		switch {
		case e.Resolved:
			kind = "backup_drive"
		case e.State == driveCopyStateOutdated:
			kind = "backup_drive_outdated"
		default:
			kind = "backup_drive_missing"
		}
	default:
		return ""
	}
	if e.Resolved {
		kind += "_resolved"
	}
	return kind
}

// Named returns the notice of a backup finding under the server's name, and
// every other alert unchanged.
func (e AlertEvent) Named(serverName string) AlertEvent {
	kind := noticeKind(e)
	text, ok := noticeTexts[kind]
	if !ok {
		return e
	}
	serverName = strings.TrimSpace(serverName)
	e.Body, e.MessageID, e.Params = text.body, "", nil
	if lower := strings.ToLower(serverName); serverName == "" || strings.Contains(lower, "<") || strings.Contains(lower, "javascript") {
		// Cloud refuses a whole notice whose fallback title could be markup. Its
		// catalog title still carries the name.
		title := strings.Replace(text.title, noticeServer, "your server", 1)
		e.Subject = strings.ToUpper(title[:1]) + title[1:]
	} else {
		e.Subject = strings.Replace(text.title, noticeServer, serverName, 1)
	}
	if serverName == "" {
		return e
	}
	e.MessageID, e.Params = noticePrefix+kind, map[string]string{"server": serverName}
	return e
}
