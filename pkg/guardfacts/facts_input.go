package guardfacts

import "time"

// Input holds the persisted backend evidence slices for one server.
type Input struct {
	Connection         *ConnectionInput
	IdentityBinding    string
	RoundTrip          *RoundTripInput
	Operations         *OperationsInput
	Posture            *PostureInput
	Security           *SecurityInput
	Updates            *UpdatesInput
	Recovery           *RecoveryInput
	Reach              *ReachInput
	HomeOpenAt         string
	HomeWithoutAddress bool
	SettingsRefused    bool
}

type ConnectionInput struct {
	State           string
	ReasonCode      string
	LastHeartbeatAt *time.Time
}

type RoundTripInput struct {
	State          string
	ReasonCode     string
	AcknowledgedAt *time.Time
}

type OperationsInput struct {
	Journal                  string
	Durable                  bool
	UnresolvedOutcomeUnknown int
	UnackedResults           int
	Reason                   string
}

type PostureInput struct {
	Mode          string
	Reported      bool
	DenyMutations bool
	UpdateState   string
	UpdateVersion string
	UpdateReason  string
}

type SecurityFindingInput struct {
	State        string
	HasException bool
}

type SecurityInput struct {
	State           string
	ReasonCode      string
	BaselineVersion string
	ObservedAt      *time.Time
	ExpiresAt       *time.Time
	Findings        []SecurityFindingInput
}

type GuardUpdateInput struct {
	Version string
	Signed  bool
	State   string
}

type OSUpdateInput struct {
	PendingSecurityUpdates *int
	RebootRequired         *bool
	LastUnattendedRun      *time.Time
}

type UpdatesInput struct {
	Guard *GuardUpdateInput
	OS    *OSUpdateInput
}

type BackupInput struct {
	State          string
	ReasonCode     string
	LastSnapshotAt *time.Time
	PolicyMaxAge   string
}

type RestoreDrillInput struct {
	State        string
	VerifiedAt   *time.Time
	PolicyMaxAge string
}

type RecoveryInput struct {
	Backup       *BackupInput
	RestoreDrill *RestoreDrillInput
}

type ReachTargetInput struct {
	State         string
	Applicability string
	Address       string
	ReasonCode    string
}

type RelayInput struct {
	State      string
	ReasonCode string
}

type ReachInput struct {
	State     string
	UpdatedAt *time.Time
	KombifyMe *ReachTargetInput
	Connect   *ReachTargetInput
	Relay     *RelayInput
}
