package monitoring

import (
	"context"
	"time"

	"github.com/kombifyio/homelab/pkg/drivehealth"
	"github.com/kombifyio/homelab/pkg/guardtelemetry"
)

// DriveAlert is one durable condition episode. Observation failures are separate
// from hardware evidence; recovery is recorded only when fresh evidence covers it.
type DriveAlert struct {
	ID              string            `json:"id"`
	TenantID        string            `json:"-"`
	WorkerID        string            `json:"worker_id"`
	ConditionKey    string            `json:"condition_key,omitempty"`
	ServerID        string            `json:"server_id"`
	DriveID         string            `json:"drive_id,omitempty"`
	Category        string            `json:"category"`
	Code            string            `json:"code"`
	Severity        string            `json:"severity"`
	Message         string            `json:"message"`
	Evidence        map[string]string `json:"evidence"`
	RecommendedStep string            `json:"recommended_step"`
	FirstSeenAt     time.Time         `json:"first_seen_at"`
	LastSeenAt      time.Time         `json:"last_seen_at"`
	ResolvedAt      *time.Time        `json:"resolved_at,omitempty"`
}
type DriveState struct {
	DriveID           string               `json:"drive_id"`
	DevicePath        string               `json:"device_path"`
	ObservationStatus string               `json:"observation_status"`
	Health            string               `json:"health"`
	LastAttemptAt     time.Time            `json:"last_attempt_at"`
	LastAttempt       *drivehealth.Reading `json:"last_attempt"`
	LastSuccess       *drivehealth.Reading `json:"last_success"`
	Alerts            []DriveAlert         `json:"alerts"`
}
type DriveServerState struct {
	TenantID          string       `json:"-"`
	ServerID          string       `json:"server_id"`
	WorkerID          string       `json:"worker_id"`
	SourceEpoch       string       `json:"-"`
	Sequence          int64        `json:"-"`
	LastAttemptAt     time.Time    `json:"last_attempt_at"`
	CollectionStatus  string       `json:"collection_status"`
	CollectionReason  string       `json:"collection_reason,omitempty"`
	InventoryComplete bool         `json:"inventory_complete"`
	Drives            []DriveState `json:"drives"`
	Alerts            []DriveAlert `json:"alerts"`
}
type DriveHealthResponse struct {
	GeneratedAt time.Time          `json:"generated_at"`
	Servers     []DriveServerState `json:"servers"`
}

// DriveHealthStore commits the state and its notification events atomically.
// Empty tenant is the self-hosted tenant, never a wildcard.
type DriveHealthStore interface {
	Update(context.Context, guardtelemetry.Identity, func(*DriveServerState) ([]DriveAlert, error)) error
	List(context.Context, string, string) ([]DriveServerState, error)
	Deliver(context.Context, string, Notifier) error
	ListTenants(context.Context, string, int) ([]string, error)
}
type DriveHealthService struct {
	Store        DriveHealthStore
	Notifier     Notifier
	Now          func() time.Time
	StaleAfter   time.Duration
	TenantScopes func(context.Context) ([]string, error)
	OnError      func(error)
	// ServerContact reads the server's connection record. Nil means that no
	// record exists and the drive check stands for itself.
	ServerContact func(ctx context.Context, tenantID, serverID string) (ServerContact, error)
}

func (s *DriveHealthService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}
func (s *DriveHealthService) staleAfter() time.Duration {
	if s.StaleAfter > 0 {
		return s.StaleAfter
	}
	return 30 * time.Minute
}

// The English texts a drive condition records as its message and recommended
// step. Each has a stable, language-neutral code (driveMessageCodes,
// driveStepCodes) so a reader can localise a condition without parsing prose;
// the condition's own `code` names what was observed, these codes name the
// text that describes it. Change a text only together with its code.
const (
	driveMessageCollectionUnavailable = "Drive health collection is unavailable"
	driveMessageUnattributed          = "Drive identity and health cannot be attributed"
	driveMessageAbsent                = "Previously observed drive is absent from the complete inventory"
	driveMessageObservationIncomplete = "Drive observation is incomplete or unavailable"
	driveMessageHardwareCondition     = "Drive reports a hardware health condition"
	driveMessageDriveStale            = "Drive health observation is stale"
	driveMessageCollectionStale       = "Drive health observations are stale"

	driveStepCheckGuardTooling        = "Check Guard permissions and the installed drive inspection tool."
	driveStepReadIdentity             = "Check drive access and read its hardware identity before assessing health."
	driveStepCheckConnection          = "Check the drive connection or confirm the hardware replacement."
	driveStepCheckFields              = "Check drive access and missing SMART or NVMe fields."
	driveStepBackUpAndReplace         = "Back up data immediately and inspect or replace the drive."
	driveStepInspectNVMeWarning       = "Back up data and inspect the NVMe critical warning before further writes."
	driveStepPlanReplacement          = "Plan replacement and verify backups; consumed rated endurance alone is not a hardware failure or lifetime prediction."
	driveStepCheckCooling             = "Check cooling, airflow, and device temperature limits; reduce load while investigating excessive heat."
	driveStepReplaceSpareDepleted     = "Back up data and replace the drive with depleted spare capacity."
	driveStepMonitorCounter           = "Verify backups and monitor subsequent readings for increases."
	driveStepInvestigateIncrease      = "Back up data immediately and investigate the increasing drive error counter."
	driveStepInspectNVMeErrorLog      = "Inspect the NVMe error log; command errors alone do not establish media failure."
	driveStepRestoreGuardConnectivity = "Restore Guard connectivity and collect fresh drive health readings."
)

var driveMessageCodes = map[string]string{
	driveMessageCollectionUnavailable: "collection_unavailable",
	driveMessageUnattributed:          "drive_unattributed",
	driveMessageAbsent:                "drive_absent",
	driveMessageObservationIncomplete: "observation_incomplete",
	driveMessageHardwareCondition:     "hardware_condition",
	driveMessageDriveStale:            "drive_observation_stale",
	driveMessageCollectionStale:       "collection_observations_stale",
}

var driveStepCodes = map[string]string{
	driveStepCheckGuardTooling:        "check_guard_drive_tooling",
	driveStepReadIdentity:             "read_drive_identity",
	driveStepCheckConnection:          "check_drive_connection",
	driveStepCheckFields:              "check_drive_fields",
	driveStepBackUpAndReplace:         "back_up_and_replace_drive",
	driveStepInspectNVMeWarning:       "inspect_nvme_critical_warning",
	driveStepPlanReplacement:          "plan_drive_replacement",
	driveStepCheckCooling:             "check_drive_cooling",
	driveStepReplaceSpareDepleted:     "replace_drive_spare_depleted",
	driveStepMonitorCounter:           "monitor_error_counter",
	driveStepInvestigateIncrease:      "investigate_error_counter_increase",
	driveStepInspectNVMeErrorLog:      "inspect_nvme_error_log",
	driveStepRestoreGuardConnectivity: "restore_guard_connectivity",
}

// MessageCode is the stable code of the alert's message; empty when the
// stored message is not one of the drive condition texts.
func (a DriveAlert) MessageCode() string { return driveMessageCodes[a.Message] }

// RecommendedStepCode is the stable code of the alert's recommended step;
// empty when the stored step is not one of the drive condition texts.
func (a DriveAlert) RecommendedStepCode() string { return driveStepCodes[a.RecommendedStep] }

// ServerContact is the last time the server went offline or came back.
type ServerContact struct {
	// UnreachableSince is set while the server is offline and its owner has the
	// notice about that. The drive check then has nothing to add.
	UnreachableSince time.Time
	// ResumedAt is when an offline server came back.
	ResumedAt time.Time
}
