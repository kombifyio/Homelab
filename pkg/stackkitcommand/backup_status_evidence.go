package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const PrivilegedRouteOwnerDecision = "privileged_route_owner_decision_required"

// BackupApplyUnfinished is the warning of a backup that holds the homelab as of
// its last finished Apply, because a later one did not end.
const BackupApplyUnfinished = "backup_apply_unfinished"

// BackupOwnApplicationUnsettled is the warning of a backup without an own
// application, because the last change of that application did not finish.
const BackupOwnApplicationUnsettled = "backup_own_application_unsettled"

// BackupLeavesApplicationsOut reports a warning about applications the backup
// does not hold.
func BackupLeavesApplicationsOut(reasonCode string) bool {
	return reasonCode == BackupApplyUnfinished || reasonCode == BackupOwnApplicationUnsettled
}

// BackupConfigurationStale is the refusal of a repository that was set up for an
// earlier Apply and did not follow the current one. The Guard also reports it
// with a repository it can read when no backup runs by itself and setting that
// up again failed.
const BackupConfigurationStale = "backup_configuration_stale"

// RetainedBackupWarning reports a reason code that accompanies a backup: the
// backup was read, the code names what it leaves open.
func RetainedBackupWarning(reasonCode string) bool {
	return reasonCode == PrivilegedRouteOwnerDecision || BackupLeavesApplicationsOut(reasonCode)
}

func IsRetainedBackupStatus(reasonCode, planHash string) bool {
	return RetainedBackupWarning(reasonCode) && specHashPattern.MatchString(planHash)
}

// BackupBlockedByDescription reports a refusal that leaves a running home
// without any backup: the node's StackKits release does not accept the stored
// StackSpec and has no signed Apply to read instead.
func BackupBlockedByDescription(reasonCode string) bool {
	switch reasonCode {
	case "invalid_stackspec", "backup_retained_apply_unusable", PrivilegedRouteOwnerDecision:
		return true
	default:
		return false
	}
}

// BackupScheduleMissing reports a server with a readable repository that takes no
// backup by itself: `stackkit backup schedule status` names no schedule, one that
// never started or one without a running timer. A schedule that did not follow
// the last Apply or CLI repairs itself with its next run, so it counts only once
// the newest snapshot is older than the schedule allows. A schedule the owner
// stopped is not missing, and neither is one that runs while its last snapshot is
// late, for example on a server that was off.
func BackupScheduleMissing(status, schedule []byte, now time.Time) bool {
	var read struct {
		Status string `json:"status"`
		Data   struct {
			State                string `json:"state"`
			AuthorizationCurrent bool   `json:"authorizationCurrent"`
			Timer                *struct {
				Enabled bool `json:"enabled"`
				Active  bool `json:"active"`
			} `json:"timer"`
			Authorization struct {
				Binding struct {
					Schedule struct {
						Cadence string `json:"cadence"`
					} `json:"schedule"`
				} `json:"binding"`
			} `json:"authorization"`
		} `json:"data"`
	}
	if json.Unmarshal(schedule, &read) != nil || read.Status == "" {
		// A release without this command says nothing about its schedule.
		return false
	}
	if read.Status != "success" {
		return true
	}
	switch data := read.Data; {
	case data.State == "disabled", data.State == "enabled" && data.Timer != nil && data.Timer.Enabled && data.Timer.Active && data.AuthorizationCurrent:
		return false
	case data.State != "enabled", data.Timer == nil, !data.Timer.Enabled, !data.Timer.Active:
		return true
	}
	var repository struct {
		Data struct {
			History struct {
				Snapshot struct {
					RecordedAt time.Time `json:"recordedAt"`
				} `json:"snapshot"`
			} `json:"history"`
		} `json:"data"`
	}
	if json.Unmarshal(status, &repository) != nil {
		return false
	}
	allowed := 36 * time.Hour
	switch read.Data.Authorization.Binding.Schedule.Cadence {
	case "hourly":
		allowed = 3 * time.Hour
	case "weekly":
		allowed = 8 * 24 * time.Hour
	}
	return now.Sub(repository.Data.History.Snapshot.RecordedAt) > allowed
}

// SignedBackupSchedule is what the owner's signed approval says about the backup
// that runs by itself, as `stackkit backup schedule status` shows it.
type SignedBackupSchedule struct {
	// State is "enabled", "disabled" by the owner or "prepared": a setup began
	// and did not finish.
	State string
	// Program and Binary are the command and its digest.
	Program, Binary string
	// UnitDigest covers the exact service and timer files.
	UnitDigest string
}

// ReadSignedBackupSchedule is empty when there is no schedule to read.
func ReadSignedBackupSchedule(schedule []byte) SignedBackupSchedule {
	var read struct {
		Status string `json:"status"`
		Data   struct {
			State         string `json:"state"`
			Authorization struct {
				Binding struct {
					CLI struct {
						Path   string `json:"path"`
						Digest string `json:"digest"`
					} `json:"cli"`
					UnitDigest string `json:"unitDigest"`
				} `json:"binding"`
			} `json:"authorization"`
		} `json:"data"`
	}
	if json.Unmarshal(schedule, &read) != nil || read.Status != "success" {
		return SignedBackupSchedule{}
	}
	binding := read.Data.Authorization.Binding
	return SignedBackupSchedule{
		State: read.Data.State, Program: binding.CLI.Path, Binary: binding.CLI.Digest, UnitDigest: binding.UnitDigest,
	}
}

// homeBackupRepository is the repository only the core of a home server keeps.
const homeBackupRepository = "kopia:local:basement"

// HomeBackupReady reports the backup repository of a home server, not of a Cloud
// server, that is ready for the last Apply and about which nothing is open.
func HomeBackupReady(status []byte) bool {
	var repository struct {
		Status string `json:"status"`
		Data   struct {
			RepositoryID    string    `json:"repositoryId"`
			Ready           bool      `json:"ready"`
			Warning         *struct{} `json:"warning"`
			AppliedPlanHash string    `json:"appliedPlanHash"`
		} `json:"data"`
	}
	return json.Unmarshal(status, &repository) == nil && repository.Status == "success" &&
		repository.Data.RepositoryID == homeBackupRepository && repository.Data.Ready &&
		repository.Data.Warning == nil && repository.Data.AppliedPlanHash == ""
}

// BackupRunFailed says that the last backup a server started by itself never
// finished. StackKits refuses one, for example, while a restore operation of the
// same repository is open. The Guard reports it with a repository it can read.
const BackupRunFailed = "backup_run_failed"

// scheduledBackupLongest is longer than one night's backup can take: the timer's
// service tries it three times within the hour and stops each try after 14 minutes.
const scheduledBackupLongest = time.Hour

// ScheduledBackup reads the last backup the server started by itself from
// `stackkit backup schedule status`: open while StackKits has no result of it,
// failed once it can no longer be running and no newer snapshot exists.
func ScheduledBackup(status, schedule []byte, now time.Time) (open, failed bool) {
	var read struct {
		Status string `json:"status"`
		Data   struct {
			State         string `json:"state"`
			Authorization struct {
				ChangedAt time.Time `json:"changedAt"`
				Execution *struct {
					Slot  time.Time `json:"slot"`
					State string    `json:"state"`
				} `json:"execution"`
			} `json:"authorization"`
		} `json:"data"`
	}
	if json.Unmarshal(schedule, &read) != nil || read.Status != "success" || read.Data.State != "enabled" {
		return false, false
	}
	last := read.Data.Authorization
	if last.Execution == nil || last.Execution.State != "pending" {
		return false, false
	}
	var repository struct {
		Data struct {
			History struct {
				Snapshot struct {
					RecordedAt time.Time `json:"recordedAt"`
				} `json:"snapshot"`
			} `json:"history"`
		} `json:"data"`
	}
	if json.Unmarshal(status, &repository) != nil {
		return true, false
	}
	return true, now.Sub(last.ChangedAt) > scheduledBackupLongest && !repository.Data.History.Snapshot.RecordedAt.After(last.Execution.Slot)
}

var refusalReasonPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)

// BackupStatusRefusal returns the reason code a failed `stackkit backup status`
// named in its actionable error, for example backup_not_configured or
// stack_not_applied. It is empty for any other document and for the generic
// codes, which say no more than that the read failed. Message and guidance
// text never leave the node this way.
func BackupStatusRefusal(stdout []byte) string {
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			SchemaVersion string   `json:"schemaVersion"`
			Code          string   `json:"code"`
			ReasonCode    string   `json:"reasonCode"`
			Message       string   `json:"message"`
			UserGuidance  []string `json:"userGuidance"`
			Retryable     *bool    `json:"retryable"`
		} `json:"data"`
	}
	if len(stdout) == 0 || len(stdout) > maxResultBytes || json.Unmarshal(stdout, &envelope) != nil ||
		envelope.SchemaVersion != CommandResultVersion || envelope.Command != "stackkit backup status" ||
		(envelope.Status != "failed" && envelope.Status != "denied") ||
		envelope.Data.SchemaVersion != "stackkit.actionable-error/v1" ||
		strings.TrimSpace(envelope.Data.Code) == "" ||
		strings.TrimSpace(envelope.Data.Message) == "" ||
		len(envelope.Data.UserGuidance) == 0 ||
		envelope.Data.Retryable == nil {
		return ""
	}
	switch reason := envelope.Data.ReasonCode; reason {
	case "status_failed", "status_denied", "unknown_failure", "io":
		return ""
	default:
		if !refusalReasonPattern.MatchString(reason) {
			return ""
		}
		return reason
	}
}

// BackupStatusEvidence is the closed reading of a successful `stackkit backup
// status`: whether the node's repository is ready and the state of the newest
// snapshot and staged-restore receipts. It carries no path, credential or
// repository detail; the node read them from its own custody and reports only
// these states.
type BackupStatusEvidence struct {
	RepositoryReady bool
	// Snapshot and StagedRestore are one of "recorded", "unverified" or
	// "clock-skew": "recorded" is an authenticated receipt, "unverified" none
	// (or one that could not be authenticated), "clock-skew" a receipt dated
	// after the node's clock.
	Snapshot        string
	StagedRestore   string
	WarningReason   string
	AppliedPlanHash string
}

// ParseBackupStatusEvidence admits the node's successful backup status result
// for the dispatched command. It never reads an unknown state as healthy: a
// state outside the closed set is "unverified".
func ParseBackupStatusEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (BackupStatusEvidence, error) {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS ||
		result.CommandId != command.CommandId {
		return BackupStatusEvidence{}, fmt.Errorf("bound successful StackKit backup status result is required")
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			AppliedPlanHash string `json:"appliedPlanHash"`
			Warning         *struct {
				ReasonCode string `json:"reasonCode"`
			} `json:"warning"`
			Ready   *bool `json:"ready"`
			History *struct {
				Snapshot struct {
					State string `json:"state"`
				} `json:"snapshot"`
				StagedRestore struct {
					State string `json:"state"`
				} `json:"stagedRestore"`
			} `json:"history"`
		} `json:"data"`
	}
	if len(result.CommandResultJson) == 0 || len(result.CommandResultJson) > maxResultBytes || json.Unmarshal(result.CommandResultJson, &envelope) != nil {
		return BackupStatusEvidence{}, fmt.Errorf("decode StackKit backup status evidence")
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		envelope.Data.Ready == nil || envelope.Data.History == nil {
		return BackupStatusEvidence{}, fmt.Errorf("StackKit backup status evidence identity is invalid")
	}
	evidence := BackupStatusEvidence{
		RepositoryReady: *envelope.Data.Ready,
		Snapshot:        closedReceiptState(envelope.Data.History.Snapshot.State),
		StagedRestore:   closedReceiptState(envelope.Data.History.StagedRestore.State),
	}
	if envelope.Data.Warning != nil || envelope.Data.AppliedPlanHash != "" {
		if envelope.Data.Warning == nil || !IsRetainedBackupStatus(envelope.Data.Warning.ReasonCode, envelope.Data.AppliedPlanHash) ||
			(command.ExpectedPlanHash != "" && command.ExpectedPlanHash != envelope.Data.AppliedPlanHash) {
			return BackupStatusEvidence{}, fmt.Errorf("retained backup status differs from the admitted Apply")
		}
		evidence.WarningReason = envelope.Data.Warning.ReasonCode
		evidence.AppliedPlanHash = envelope.Data.AppliedPlanHash
	}
	return evidence, nil
}

func closedReceiptState(value string) string {
	switch state := strings.TrimSpace(value); state {
	case "recorded", "clock-skew":
		return state
	default:
		return "unverified"
	}
}
