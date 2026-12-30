package recoveryproof

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// Wire structs matching schemas/stackkit-restore-drill-report-v1.schema.json
// and schemas/stackkit-application-recovery-receipt-v1.schema.json without
// importing root StackKits packages.

type restoreDrillReportWire struct {
	BackupRenewal       json.RawMessage                 `json:"backupRenewal,omitempty"`
	SchemaVersion       string                          `json:"schemaVersion"`
	Mode                string                          `json:"mode"`
	Operation           string                          `json:"operation"`
	DrillID             string                          `json:"drillId"`
	Status              string                          `json:"status"`
	CapabilityID        string                          `json:"capabilityId"`
	AnchorID            string                          `json:"anchorId"`
	AnchorSource        string                          `json:"anchorSource"`
	KopiaSnapshotIDs    []string                        `json:"kopiaSnapshotIds"`
	RestoreResultID     string                          `json:"restoreResultId"`
	StagingPath         string                          `json:"stagingPath"`
	StagingRemoved      bool                            `json:"stagingRemoved"`
	Activated           bool                            `json:"activated"`
	Phases              []restoreDrillPhaseWire         `json:"phases"`
	Verification        []restoreDrillCheckWire         `json:"verification"`
	ApplicationRecovery *applicationRecoveryReceiptWire `json:"applicationRecovery,omitempty"`
	BackupSurvival      json.RawMessage                 `json:"backupSurvival,omitempty"`
	StartedAt           time.Time                       `json:"startedAt"`
	CompletedAt         time.Time                       `json:"completedAt"`
}

type restoreDrillPhaseWire struct {
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"startedAt"`
	DurationMS int64     `json:"durationMs"`
	Error      string    `json:"error,omitempty"`
}

type restoreDrillCheckWire struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type applicationRecoveryReceiptWire struct {
	SchemaVersion      string                          `json:"schemaVersion"`
	DrillID            string                          `json:"drillId"`
	Status             string                          `json:"status"`
	FailureCode        string                          `json:"failureCode,omitempty"`
	Error              string                          `json:"error,omitempty"`
	ReceiptPath        string                          `json:"receiptPath"`
	WorkloadRef        string                          `json:"workloadRef"`
	ModuleRef          string                          `json:"moduleRef"`
	AppRelease         string                          `json:"appRelease"`
	PostgresImage      string                          `json:"postgresImage"`
	DependencyVersions map[string]string               `json:"dependencyVersions"`
	Scope              applicationRecoveryScopeWire    `json:"scope"`
	Versions           applicationRecoveryVersionsWire `json:"versions"`
	EvidenceAge        applicationRecoveryAgeWire      `json:"evidenceAge"`
	Isolation          applicationRecoveryIsoWire      `json:"isolation"`
	Readiness          applicationRecoveryReadyWire    `json:"readiness"`
	DataReadback       applicationRecoveryReadbackWire `json:"dataReadback"`
	Unknowns           []string                        `json:"unknowns"`
}

type applicationRecoveryScopeWire struct {
	SiteRef              string   `json:"siteRef"`
	NodeRef              string   `json:"nodeRef"`
	LinuxProfile         string   `json:"linuxProfile"`
	LiveProject          string   `json:"liveProject"`
	CloneProject         string   `json:"cloneProject"`
	BackedUpVolumes      []string `json:"backedUpVolumes"`
	StagedVolumes        []string `json:"stagedVolumes"`
	RestoredVolumes      []string `json:"restoredVolumes"`
	VerifiedDependencies []string `json:"verifiedDependencies"`
	ConfigFilesVerified  []string `json:"configFilesVerified"`
	SecretSlotsVerified  []string `json:"secretSlotsVerified"`
}

type applicationRecoveryVersionsWire struct {
	StackKitVersion      string `json:"stackkitVersion"`
	PlanHash             string `json:"planHash"`
	ManifestHash         string `json:"manifestHash"`
	PolicyArtifactDigest string `json:"policyArtifactDigest"`
	KopiaHelperImage     string `json:"kopiaHelperImage"`
}

type applicationRecoveryAgeWire struct {
	SnapshotAnchorID   string    `json:"snapshotAnchorId"`
	SnapshotCreatedAt  time.Time `json:"snapshotCreatedAt"`
	SnapshotAgeSeconds int64     `json:"snapshotAgeSeconds"`
	RestoreResultID    string    `json:"restoreResultId"`
	RestoreCompletedAt time.Time `json:"restoreCompletedAt"`
	DrillStartedAt     time.Time `json:"drillStartedAt"`
	DrillCompletedAt   time.Time `json:"drillCompletedAt"`
	DrillDurationMS    int64     `json:"drillDurationMs"`
}

type applicationRecoveryIsoWire struct {
	CloneProject                    string `json:"cloneProject"`
	LiveProjectUntouched            bool   `json:"liveProjectUntouched"`
	LiveVolumesUnmounted            bool   `json:"liveVolumesUnmounted"`
	InternalNetworksOnly            bool   `json:"internalNetworksOnly"`
	MasqueradeDisabled              bool   `json:"masqueradeDisabled"`
	RoutingLabelsStripped           bool   `json:"routingLabelsStripped"`
	PublishedHostPortsOnlyLoopback  bool   `json:"publishedHostPortsOnlyLoopback"`
	OutboundNotificationsProhibited bool   `json:"outboundNotificationsProhibited"`
	OutboundNotificationsDetected   bool   `json:"outboundNotificationsDetected"`
	CloneResourcesCleanedUp         bool   `json:"cloneResourcesCleanedUp"`
}

type applicationRecoveryReadyWire struct {
	DatabaseReady    bool                  `json:"databaseReady"`
	DatabaseName     string                `json:"databaseName"`
	PublicTableCount int64                 `json:"publicTableCount"`
	EntryHTTPStatus  int                   `json:"entryHttpStatus"`
	EntryHTTPReady   bool                  `json:"entryHttpReady"`
	DependencyChecks []dependencyCheckWire `json:"dependencyChecks"`
}

type dependencyCheckWire struct {
	ComponentRef string `json:"componentRef"`
	Role         string `json:"role"`
	Lifecycle    string `json:"lifecycle"`
	State        string `json:"state"`
	Health       string `json:"health,omitempty"`
	ExitCode     int    `json:"exitCode"`
	Ready        bool   `json:"ready"`
}

type applicationRecoveryReadbackWire struct {
	Method  string                   `json:"method"`
	Volumes []volumeVerificationWire `json:"volumes"`
}

type volumeVerificationWire struct {
	LiveName      string `json:"liveName"`
	CloneName     string `json:"cloneName"`
	Files         int64  `json:"files"`
	Bytes         int64  `json:"bytes"`
	Digest        string `json:"digest"`
	MatchesStaged bool   `json:"matchesStaged"`
}

// decodeStrict reads exactly one JSON object, refusing unknown members and
// trailing data. Malformed input is StatusInvalid, not a Go error: a bad
// receipt is evidence about the system, not a fault in the consumer.
func decodeStrict(raw []byte, into any) (Status, error) {
	if len(raw) > maxReceiptBytes {
		return StatusInvalid, errors.New("receipt is oversized")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return StatusInvalid, fmt.Errorf("not a valid receipt: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return StatusInvalid, errors.New("trailing data after the receipt")
	}
	return "", nil
}

func digestOf(raw []byte) string {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		compact.Reset()
		compact.Write(raw)
	}
	sum := sha256.Sum256(compact.Bytes())
	return "sha256:" + hex.EncodeToString(sum[:])
}

func identifier(value string) bool {
	if value == "" || len(value) > 200 || value != strings.TrimSpace(value) || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x21 || r == 0x7f {
			return false
		}
	}
	return true
}

func text(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= 500
}

func digest(value string) bool {
	hexPart, ok := strings.CutPrefix(value, "sha256:")
	if !ok || len(hexPart) != 64 {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil && strings.ToLower(hexPart) == hexPart && strings.Trim(hexPart, "0") != ""
}

func version(value string) bool {
	if !identifier(value) {
		return false
	}
	switch strings.ToLower(strings.TrimPrefix(value, "v")) {
	case "0", "0.0", "0.0.0", "latest", "unknown", "dev", "main", "master":
		return false
	}
	return true
}

func pinnedImage(value string) bool {
	if !version(value) {
		return false
	}
	lower := strings.ToLower(value)
	return !strings.HasSuffix(lower, ":latest")
}

func stringSet(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		out[v] = true
	}
	return out
}
