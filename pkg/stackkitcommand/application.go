package stackkitcommand

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

const ApplicationAdoptionCapability = "stackkit.application-adoption.v1"
const HomeAssistantAdoptionProfile = "home-assistant-container-in-place/v1"

// HomeAssistantSupervisorReadProfile is Home Assistant OS or a supervised
// installation: an inspection reads it, no operation is ever admitted.
const HomeAssistantSupervisorReadProfile = "home-assistant-supervisor-read/v1"

type ApplicationAuthority struct {
	PlanHash              string `json:"planHash"`
	LifecycleContractHash string `json:"lifecycleContractHash"`
	LifecycleVersion      string `json:"lifecycleVersion"`
	PackageRef            string `json:"packageRef"`
}
type ApplicationSource struct {
	ContainerID         string   `json:"containerId"`
	ImageID             string   `json:"imageId"`
	ImageDigest         string   `json:"imageDigest"`
	Revision            string   `json:"revision"`
	ConfigMount         string   `json:"configMount"`
	ConfigurationDigest string   `json:"configurationDigest"`
	AccountsDigest      string   `json:"accountsDigest"`
	SourceOrigin        string   `json:"sourceOrigin,omitempty"`
	NetworkMode         string   `json:"networkMode,omitempty"`
	PreservedDevices    []string `json:"preservedDevices,omitempty"`
	HasCustomComponents bool     `json:"hasCustomComponents,omitempty"`
	HasExternalRecorder bool     `json:"hasExternalRecorder,omitempty"`
	VersionDrift        bool     `json:"versionDrift,omitempty"`
	ObservedImageDigest string   `json:"observedImageDigest,omitempty"`
	// Instance is nil when the release does not report it, which proves nothing.
	Instance *ApplicationInstance `json:"instance,omitempty"`
	// Configuration is nil under the same condition.
	Configuration *ApplicationConfiguration `json:"configuration,omitempty"`
	// Unproven names each value the read could not state completely and why.
	Unproven map[string]string `json:"unproven,omitempty"`
}

// ApplicationConfiguration names what the installation configures, without
// addresses or credentials. Unreadable lists the files that left a value unknown.
type ApplicationConfiguration struct {
	Integrations []string `json:"integrations"`
	// MQTTBroker is none, same_host, other_host or unknown.
	MQTTBroker  string   `json:"mqttBroker"`
	Automations *int     `json:"automations,omitempty"`
	Unreadable  []string `json:"unreadable,omitempty"`
}

// ApplicationContents lists the parts of an installation one by one. Unproven
// names each kind that is not listed completely: a missing item of such a kind
// is unknown, not absent. It is no part of the source identity, because it
// changes with every add-on update.
type ApplicationContents struct {
	Items    []ApplicationContentItem `json:"items"`
	Unproven map[string]string        `json:"unproven,omitempty"`
	// Settings is nil when unknown, with the reason under Unproven "setting".
	// Beside settings, that gap is a setting made here that the release does not
	// list, or a section the read could not follow.
	Settings *ApplicationSettings `json:"settings,omitempty"`
}

// ApplicationSettings are the basic settings one exact release accepts, as its
// own source files state them.
type ApplicationSettings struct {
	Version string               `json:"version"`
	Items   []ApplicationSetting `json:"items"`
}

// ApplicationSetting names an accepted key, never its configured value.
// Unproven is type, or allowed when the release restricts the value further.
type ApplicationSetting struct {
	Key      string   `json:"key"`
	Type     string   `json:"type,omitempty"`
	Required bool     `json:"required,omitempty"`
	Allowed  []string `json:"allowed,omitempty"`
	Min      *float64 `json:"min,omitempty"`
	Max      *float64 `json:"max,omitempty"`
	Unproven string   `json:"unproven,omitempty"`
}

// ApplicationContentItem leaves out every field the read could not prove.
type ApplicationContentItem struct {
	Kind     string `json:"kind"`
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	Version  string `json:"version,omitempty"`
	Origin   string `json:"origin,omitempty"`
	Location string `json:"location"`
	Detail   string `json:"detail,omitempty"`
	Devices  *int   `json:"devices,omitempty"`
}

var (
	applicationContentKinds   = []string{"addon", "custom_integration", "community_package", "database", "network_storage", "external_service"}
	applicationContentGaps    = []string{"not_reported", "not_readable", "not_conclusive", "manual_not_listed"}
	applicationContentOrigins = []string{"", "official", "community", "local", "hacs", "manual", "unknown"}
	applicationContentPlaces  = []string{"installation", "supervisor", "same_host", "other_host", "network", "internet", "unknown"}
	applicationSettingTypes   = []string{"text", "integer", "number", "boolean", "choice", "list", "group"}
	applicationSettingValue   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_+./ -]{0,63}$`)
	applicationContentID      = regexp.MustCompile(`^[A-Za-z0-9._-]{0,80}$`)
	applicationContentName    = regexp.MustCompile(`^[^/:@\pC]{0,80}$`)
	applicationContentVersion = regexp.MustCompile(`^([0-9A-Za-z][0-9A-Za-z.+_-]{0,63})?$`)
	applicationContentDetail  = regexp.MustCompile(`^[a-z_/]{0,32}$`)
)

// valid keeps paths, addresses and names a person chose out of the evidence.
// Only a Supervisor runs add-ons and manages network storage.
func (c *ApplicationContents) valid(supervised bool) bool {
	if c == nil {
		return true
	}
	for _, item := range c.Items {
		if !slices.Contains(applicationContentKinds, item.Kind) || !slices.Contains(applicationContentOrigins, item.Origin) || !slices.Contains(applicationContentPlaces, item.Location) ||
			!applicationContentID.MatchString(item.ID) || !applicationContentName.MatchString(item.Name) || !applicationContentVersion.MatchString(item.Version) || !applicationContentDetail.MatchString(item.Detail) ||
			(item.Devices != nil && *item.Devices < 0) || (item.Origin == "local" && item.ID+item.Name != "") || (item.Kind == "network_storage" && item.ID+item.Name != "") ||
			(!supervised && (item.Kind == "addon" || item.Kind == "network_storage")) {
			return false
		}
	}
	for kind, reason := range c.Unproven {
		if kind == "setting" && reason == "version_differs" {
			continue
		}
		if (kind != "setting" && !slices.Contains(applicationContentKinds, kind)) || !slices.Contains(applicationContentGaps, reason) {
			return false
		}
	}
	return len(c.Items) <= 1000 && c.Settings.valid()
}

// valid admits a type or the reason why there is none, never both.
func (s *ApplicationSettings) valid() bool {
	if s == nil {
		return true
	}
	for _, item := range s.Items {
		if !applicationIntegration.MatchString(item.Key) || (item.Type == "") != (item.Unproven == "type") || (item.Type == "choice") != (len(item.Allowed) > 0) ||
			(item.Type != "" && !slices.Contains(applicationSettingTypes, item.Type)) || !slices.Contains([]string{"", "type", "allowed"}, item.Unproven) ||
			slices.ContainsFunc(item.Allowed, func(value string) bool { return !applicationSettingValue.MatchString(value) }) || len(item.Allowed) > 1000 {
			return false
		}
	}
	return len(s.Items) <= 200 && s.Version != "" && applicationInstanceVersion.MatchString(s.Version)
}

var applicationIntegration = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func (c *ApplicationConfiguration) valid() bool {
	if c == nil {
		return true
	}
	for _, domain := range c.Integrations {
		if !applicationIntegration.MatchString(domain) {
			return false
		}
	}
	for _, file := range c.Unreadable {
		if file != "core.config_entries" && file != "automations.yaml" {
			return false
		}
	}
	return len(c.Integrations) <= 1000 && slices.Contains([]string{"none", "same_host", "other_host", "unknown"}, c.MQTTBroker) &&
		(c.Automations == nil || *c.Automations >= 0)
}

// ApplicationInstance names the installation inside the container. An empty
// Identity or Version is missing proof.
type ApplicationInstance struct {
	Identity         string `json:"identity"`
	InstallationType string `json:"installationType"`
	Version          string `json:"version"`
}

var (
	applicationInstanceIdentity = regexp.MustCompile(`^(home-assistant-[0-9a-f]{32})?$`)
	applicationInstanceVersion  = regexp.MustCompile(`^([0-9A-Za-z][0-9A-Za-z.+-]{0,63})?$`)
)

func (i *ApplicationInstance) equal(other *ApplicationInstance) bool {
	return i == other || (i != nil && other != nil && *i == *other)
}

// valid admits only the digest name, so a raw native ID never passes.
func (i *ApplicationInstance) valid(installationType string) bool {
	if i == nil {
		return installationType == "container"
	}
	return applicationInstanceIdentity.MatchString(i.Identity) && applicationInstanceVersion.MatchString(i.Version) && i.InstallationType == installationType
}

func (s ApplicationSource) Equal(other ApplicationSource) bool {
	return s.ContainerID == other.ContainerID &&
		s.ImageID == other.ImageID &&
		s.ImageDigest == other.ImageDigest &&
		s.Revision == other.Revision &&
		s.ConfigMount == other.ConfigMount &&
		s.ConfigurationDigest == other.ConfigurationDigest &&
		s.AccountsDigest == other.AccountsDigest &&
		s.SourceOrigin == other.SourceOrigin &&
		s.NetworkMode == other.NetworkMode &&
		slices.Equal(s.PreservedDevices, other.PreservedDevices) &&
		s.HasCustomComponents == other.HasCustomComponents &&
		s.HasExternalRecorder == other.HasExternalRecorder &&
		s.VersionDrift == other.VersionDrift &&
		s.ObservedImageDigest == other.ObservedImageDigest &&
		s.Instance.equal(other.Instance) &&
		reflect.DeepEqual(s.Configuration, other.Configuration) &&
		reflect.DeepEqual(s.Unproven, other.Unproven)
}

type ApplicationAdoptionNotice struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// ApplicationEvidence is the producer's source-bound lifecycle assessment or
// verified receipt. No credentials or application configuration cross Guard.
type ApplicationEvidence struct {
	APIVersion         string                      `json:"apiVersion"`
	Authority          ApplicationAuthority        `json:"authority"`
	WorkloadRef        string                      `json:"workloadRef"`
	ProfileRef         string                      `json:"profileRef"`
	Mode               string                      `json:"mode"`
	Source             ApplicationSource           `json:"source"`
	ContentsDigest     string                      `json:"contentsDigest,omitempty"`
	PlanDigest         string                      `json:"planDigest"`
	OperationID        string                      `json:"operationId,omitempty"`
	OwnedFields        []string                    `json:"ownedFields"`
	PreservedFields    []string                    `json:"preservedFields"`
	AdmittedOperations []string                    `json:"admittedOperations"`
	Notices            []ApplicationAdoptionNotice `json:"notices,omitempty"`
	VerifiedOwnerRef   string                      `json:"verifiedOwnerRef"`
	Status             string                      `json:"status,omitempty"`
	VerifiedAt         time.Time                   `json:"verifiedAt,omitempty"`
	Action             string                      `json:"action,omitempty"`
	PowerState         string                      `json:"powerState,omitempty"`
	// Contents comes with an inspection only, from a release that reports it.
	Contents *ApplicationContents `json:"contents,omitempty"`
}

// InspectedVersion returns the version proven by the authorized inspection,
// or "" with the reason it stays unknown. Inventory hints never stand in for
// it, and contradictory version evidence invalidates any reported version.
func (e *ApplicationEvidence) InspectedVersion() (version, reason string) {
	instance, parts := e.Source.Instance, e.Contents
	if parts != nil && parts.Unproven["setting"] == "version_differs" {
		return "", "version_differs"
	}
	if instance == nil {
		return "", "not_reported"
	}
	if instance.Version == "" {
		return "", "not_readable"
	}
	if parts != nil && parts.Settings != nil && parts.Settings.Version != instance.Version {
		return "", "version_differs"
	}
	return instance.Version, ""
}

func IsApplicationOperation(op agentpb.StackKitOperation) bool {
	return op >= agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT && op <= agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL
}
func ApplicationOperationName(op agentpb.StackKitOperation) string {
	switch op {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT:
		return "application.inspect"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_ADOPT:
		return "application.adopt"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_VERIFY:
		return "application.verify"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_RELEASE:
		return "application.release"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL:
		return "application.control"
	}
	return ""
}
func applicationCommandName(op agentpb.StackKitOperation) string {
	name := ApplicationOperationName(op)
	if name == "" {
		return ""
	}
	return "stackkit " + strings.ReplaceAll(name, ".", " ")
}

var applicationAdoptionIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{7,99}$`)

// ValidApplicationAdoptionID reports whether id matches the exact StackKits
// application adoption operation identifier carried in --adoption-id.
func ValidApplicationAdoptionID(id string) bool {
	return applicationAdoptionIDPattern.MatchString(id)
}

// RequireApplicationAdoptionRelease verifies that the pinned release catalog
// dispatches application.release with required --adoption-id {adoptionId}
// arguments. Older catalogs without it are refused without fallback.
func RequireApplicationAdoptionRelease(catalog stackkitrelease.AdvancedOperationsCatalog) error {
	if err := catalog.Dispatchable("application.release"); err != nil {
		return err
	}
	entry, ok := catalog.Lookup("application.release")
	if !ok || !entry.Mutates || !entry.Requires.OwnerApproval ||
		!slices.Contains(entry.Argv, "--adoption-id") ||
		!slices.Contains(entry.Argv, "{adoptionId}") {
		return fmt.Errorf("the pinned StackKits release %s does not bind application.release to --adoption-id", catalog.ReleaseVersion)
	}
	return nil
}

func validateApplicationFields(c *agentpb.StackKitCommand) error {
	if !IsApplicationStackOperation(c.Operation) && !IsOwnApplicationOperation(c.Operation) && c.OwnApplicationName != "" {
		return fmt.Errorf("own application name requires a Stack it operation")
	}
	if !IsApplicationStackOperation(c.Operation) && (c.StackItHttpPort != 0 || c.StackItNoOutbound || c.StackItMemoryMib != 0 || c.StackItCpus != "" || c.StackItAdoptComposeProject || c.StackItHttpService != "") {
		return fmt.Errorf("stack it override fields require a Stack it operation")
	}
	if c.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_RELEASE && c.ApplicationAdoptionId != "" {
		return fmt.Errorf("application adoption id is only valid for application release")
	}
	if !IsApplicationOperation(c.Operation) && !IsApplicationStackOperation(c.Operation) && !IsApplicationConnectorOperation(c.Operation) && !IsHomeGraphSyncOperation(c.Operation) && !IsHomeGraphAdoptionOperation(c.Operation) && (c.ApplicationContainerId != "" || c.ApplicationPlanDigest != "" || (c.ApplicationOperationId != "" && !IsOwnApplicationOperation(c.Operation)) || c.ApplicationAction != "") {
		return fmt.Errorf("application fields require an application operation")
	}
	return nil
}
func validateApplicationCommand(c *agentpb.StackKitCommand) error {
	if c.ServiceKey != "smart-home" || c.StackkitInstanceId == "" {
		return fmt.Errorf("application adoption requires the supported smart-home lifecycle and exact workspace identity")
	}
	if !sha256Pattern.MatchString(c.ApplicationContainerId) {
		return fmt.Errorf("application requires a full immutable Docker container ID")
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT || c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY {
		if c.OwnerApproved || c.ApplicationPlanDigest != "" || c.ApplicationOperationId != "" || c.ApplicationAction != "" {
			return fmt.Errorf("application read cannot carry mutation fields")
		}
		return nil
	}
	// A RIL proof (only admitted for application control) is the approval
	// of a governed start, stop or restart of the adopted application.
	if (!c.OwnerApproved && c.RilExecutionProof == nil) || !commandIDPattern.MatchString(c.ApplicationOperationId) {
		return fmt.Errorf("application mutation requires Owner approval and stable operation identity")
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_ADOPT {
		if !specHashPattern.MatchString(c.ApplicationPlanDigest) {
			return fmt.Errorf("application adopt requires the reviewed source plan digest")
		}
	} else if c.ApplicationPlanDigest != "" {
		return fmt.Errorf("application plan digest is only valid for adopt")
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_RELEASE {
		if !ValidApplicationAdoptionID(c.ApplicationAdoptionId) {
			return fmt.Errorf("application release requires the exact node adoption id")
		}
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL {
		if !slices.Contains([]string{"start", "stop", "restart"}, c.ApplicationAction) {
			return fmt.Errorf("application action must be start, stop, or restart")
		}
	} else if c.ApplicationAction != "" {
		return fmt.Errorf("application action is only valid for control")
	}
	return nil
}

func ParseApplicationEvidence(c *agentpb.StackKitCommand, r *agentpb.StackKitResult) (ApplicationEvidence, error) {
	var e ApplicationEvidence
	if c == nil || r == nil || !r.Success || !IsApplicationOperation(c.Operation) {
		return e, fmt.Errorf("successful application evidence is required")
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(r.CommandResultJson, &envelope); err != nil {
		return e, err
	}
	raw := envelope.Data
	var currentSource *ApplicationSource
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_VERIFY {
		var verified struct {
			APIVersion        string            `json:"apiVersion"`
			SignatureVerified bool              `json:"signatureVerified"`
			Receipt           json.RawMessage   `json:"receipt"`
			CurrentSource     ApplicationSource `json:"currentSource"`
		}
		if json.Unmarshal(raw, &verified) != nil || verified.APIVersion != "stackkit.application-adoption-verification/v1" || !verified.SignatureVerified {
			return e, fmt.Errorf("application verification lacks local signature verification")
		}
		raw = verified.Receipt
		currentSource = &verified.CurrentSource
	}
	if c.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT {
		var signed struct {
			Result    json.RawMessage `json:"result"`
			Signature struct {
				OwnerRef string `json:"ownerRef"`
				KeyID    string `json:"keyId"`
				Value    string `json:"value"`
			} `json:"signature"`
		}
		if err := json.Unmarshal(raw, &signed); err != nil {
			return e, err
		}
		digest := sha256.Sum256(r.CommandResultJson)
		if !r.PinnedCliEvidenceVerified || r.PinnedCliEvidenceSha256 != "sha256:"+hex.EncodeToString(digest[:]) || signed.Signature.OwnerRef == "" || signed.Signature.KeyID == "" || signed.Signature.Value == "" {
			return e, fmt.Errorf("application receipt lacks authenticated pinned-CLI custody verification")
		}
		raw = signed.Result
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return e, err
	}
	wantVersion := "stackkit.application-adoption-result/v1"
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT {
		wantVersion = "stackkit.application-adoption-plan/v1"
	}
	if e.APIVersion != wantVersion || e.Source.ContainerID != c.ApplicationContainerId || !specHashPattern.MatchString(e.PlanDigest) || !specHashPattern.MatchString(e.Source.Revision) || !specHashPattern.MatchString(e.Source.ConfigurationDigest) || !specHashPattern.MatchString(e.Source.AccountsDigest) || e.Source.ConfigMount == "" || e.Source.ImageDigest == "" || e.VerifiedOwnerRef == "" || e.WorkloadRef == "" || e.Authority.PackageRef == "" || !specHashPattern.MatchString(e.Authority.PlanHash) || !specHashPattern.MatchString(e.Authority.LifecycleContractHash) || e.Authority.LifecycleVersion == "" {
		return e, fmt.Errorf("application evidence does not bind the supported source and lifecycle")
	}
	readOnly := c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT && e.ProfileRef == HomeAssistantSupervisorReadProfile && e.Mode == "observe"
	if !readOnly && (e.ProfileRef != HomeAssistantAdoptionProfile || e.Mode != "adopt_in_place") {
		return e, fmt.Errorf("application evidence does not bind the supported source and lifecycle")
	}
	installationType := "container"
	if readOnly {
		installationType = "supervisor"
	}
	if readOnly != (e.Source.SourceOrigin == "supervisor") || (!readOnly && len(e.Source.Unproven) > 0) {
		return e, fmt.Errorf("application evidence does not match the origin of its source")
	}
	for value, reason := range e.Source.Unproven {
		if value != "devices" || (reason != "addons_not_read" && reason != "not_readable") {
			return e, fmt.Errorf("application evidence names an unsupported gap")
		}
	}
	if !e.Source.Instance.valid(installationType) || !e.Source.Configuration.valid() {
		return e, fmt.Errorf("application evidence carries an unsupported installation identity or configuration")
	}
	if e.ContentsDigest != "" && !specHashPattern.MatchString(e.ContentsDigest) {
		return e, fmt.Errorf("application evidence carries an invalid contents digest")
	}
	if !e.Contents.valid(readOnly) || (e.Contents != nil && e.ContentsDigest == "") || (e.Contents != nil && c.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT) {
		return e, fmt.Errorf("application evidence carries an unsupported list of contents")
	}
	if e.Contents != nil && e.Contents.Settings != nil {
		if version, _ := e.InspectedVersion(); version == "" {
			return e, fmt.Errorf("application evidence carries settings that contradict the inspected version")
		}
	}
	for _, field := range []string{"accounts", "configuration", "persistentData"} {
		if !slices.Contains(e.PreservedFields, field) {
			return e, fmt.Errorf("application preservation contract is incomplete")
		}
	}
	if e.WorkloadRef != "smart-home" {
		return e, fmt.Errorf("application evidence differs from the supported workload")
	}
	if readOnly {
		if len(e.OwnedFields) > 0 || len(e.AdmittedOperations) > 0 {
			return e, fmt.Errorf("a read-only installation must not admit any operation")
		}
		return e, nil
	}
	if !slices.Equal(e.OwnedFields, []string{"container.power-state"}) {
		return e, fmt.Errorf("application receipt does not limit ownership to supported runtime control")
	}
	for _, op := range e.AdmittedOperations {
		if !slices.Contains([]string{"verify", "start", "stop", "restart", "release"}, op) {
			return e, fmt.Errorf("application receipt admits an unsupported operation")
		}
	}
	if !slices.Contains(e.AdmittedOperations, "verify") || !slices.Contains(e.AdmittedOperations, "release") {
		return e, fmt.Errorf("application receipt has no verification/release binding")
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_ADOPT && (e.PlanDigest != c.ApplicationPlanDigest || e.OperationID != c.ApplicationOperationId) {
		return e, fmt.Errorf("application receipt differs from approved plan or operation")
	}
	if currentSource != nil && !currentSource.Equal(e.Source) {
		return e, fmt.Errorf("application current runtime no longer matches its signed binding")
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_RELEASE || c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL {
		if e.OperationID != c.ApplicationOperationId {
			return e, fmt.Errorf("application result differs from dispatched operation identity")
		}
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL {
		want := "running"
		if c.ApplicationAction == "stop" {
			want = "stopped"
		}
		if e.Action != c.ApplicationAction || e.PowerState != want {
			return e, fmt.Errorf("application control has no matching measured power outcome")
		}
	}
	if c.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT {
		wantStatus := "verified"
		if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_RELEASE {
			wantStatus = "released"
		}
		if e.Status != wantStatus || e.VerifiedAt.IsZero() || e.VerifiedAt.After(time.Now().Add(time.Minute)) {
			return e, fmt.Errorf("application receipt has no verified outcome")
		}
	}
	return e, nil
}

func ApplicationEvidenceMap(e ApplicationEvidence) map[string]any {
	raw, _ := json.Marshal(e)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}
func SameApplicationSource(a, b ApplicationEvidence) bool {
	return a.Source.Equal(b.Source) && a.Authority == b.Authority && a.WorkloadRef == b.WorkloadRef && a.PlanDigest == b.PlanDigest && a.ContentsDigest == b.ContentsDigest && a.VerifiedOwnerRef == b.VerifiedOwnerRef && strings.Join(a.PreservedFields, "\x00") == strings.Join(b.PreservedFields, "\x00")
}
