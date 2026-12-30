package stackkitcommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Household setup of one application: `stackkit setup tailor <workload>`
// (catalog operations application.tailor.preview and application.tailor). The
// node takes the values from its own applied plan and the owner account of the
// application from its own custody. A command names the workload and nothing
// else, and the answer names settings and never a value.
const (
	ApplicationTailoringCapability      = "stackkit.application-tailoring.v1"
	ApplicationTailorOperation          = "application.tailor"
	ApplicationTailorPreviewOperation   = "application.tailor.preview"
	ApplicationTailoringResultVersion   = "stackkit.setup-tailoring/v1"
	applicationTailoringCommandName     = "stackkit setup tailor"
	maxApplicationTailoringTitle        = 120
	applicationTailoredBootstrapLevel   = "tailored"
	applicationTailoringWorkloadArgName = "workloadRef"
)

// Setting states of a tailoring.
const (
	TailoredSettingSet      = "set"
	TailoredSettingCurrent  = "current"
	TailoredSettingKept     = "kept"
	TailoredSettingPlanned  = "planned"
	TailoredSettingNoSource = "no-source"
)

// MaxTailoredSettings bounds the settings one receipt names.
const MaxTailoredSettings = 64

var (
	tailoringWorkloadPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	tailoredSettingPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}(/[a-z0-9][a-z0-9-]{0,62})?$`)
	tailoredSettingStates    = []string{
		TailoredSettingSet, TailoredSettingCurrent, TailoredSettingKept, TailoredSettingPlanned, TailoredSettingNoSource,
	}
)

// ApplicationTailoring is the answer of a tailoring or of its preview.
type ApplicationTailoring struct {
	SchemaVersion  string            `json:"schemaVersion"`
	WorkloadRef    string            `json:"workloadRef"`
	BootstrapLevel string            `json:"bootstrapLevel"`
	DryRun         bool              `json:"dryRun"`
	Arranged       bool              `json:"arranged"`
	Settings       []TailoredSetting `json:"settings"`
}

// TailoredSetting is one setting of the application and what became of it.
type TailoredSetting struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	State string `json:"state"`
	Fact  string `json:"fact,omitempty"`
}

// IsApplicationTailoringOperation reports a tailoring or its preview.
func IsApplicationTailoringOperation(operation agentpb.StackKitOperation) bool {
	return applicationTailoringCatalogOperation(operation) != ""
}

// ValidTailoringWorkload reports a workload a tailoring may name.
func ValidTailoringWorkload(workloadRef string) bool {
	return tailoringWorkloadPattern.MatchString(workloadRef)
}

// ValidTailoredSetting reports a setting a receipt may name, with a state it
// may have.
func ValidTailoredSetting(id, state string) bool {
	return tailoredSettingPattern.MatchString(id) && slices.Contains(tailoredSettingStates, state)
}

func applicationTailoringCatalogOperation(operation agentpb.StackKitOperation) string {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR:
		return ApplicationTailorOperation
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR_PREVIEW:
		return ApplicationTailorPreviewOperation
	default:
		return ""
	}
}

func validateApplicationTailoringCommand(command *agentpb.StackKitCommand) error {
	if !ValidTailoringWorkload(command.WorkloadRef) || strings.TrimSpace(command.StackkitInstanceId) == "" {
		return errors.New("StackKit application tailoring requires stackkit_instance_id and one canonical workload_ref")
	}
	if run := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR; run != command.OwnerApproved {
		return errors.New("StackKit application tailoring requires Owner approval and its preview takes none")
	}
	admitted := &agentpb.StackKitCommand{
		CommandId: command.CommandId, Operation: command.Operation, WorkingDirectory: command.WorkingDirectory, SpecPath: command.SpecPath,
		OutputDirectory: command.OutputDirectory, TimeoutSeconds: command.TimeoutSeconds, Release: command.Release,
		LocalSiteRef: command.LocalSiteRef, LocalNodeRef: command.LocalNodeRef, LocalExecutionChannelRef: command.LocalExecutionChannelRef,
		StackkitInstanceId: command.StackkitInstanceId, WorkloadRef: command.WorkloadRef, OwnerApproved: command.OwnerApproved,
	}
	if !proto.Equal(admitted, command) {
		return errors.New("StackKit application tailoring takes its workload and nothing else")
	}
	return nil
}

// ApplicationTailoringArgs renders the argv the pinned release declares for a
// tailoring or its preview.
func ApplicationTailoringArgs(catalog stackkitrelease.AdvancedOperationsCatalog, command *agentpb.StackKitCommand) ([]string, error) {
	if !IsApplicationTailoringOperation(command.GetOperation()) {
		return nil, errors.New("StackKit application tailoring command is required")
	}
	if err := ValidateCommand(command); err != nil {
		return nil, err
	}
	return catalog.RenderRequiredArgv(applicationTailoringCatalogOperation(command.Operation), map[string]string{applicationTailoringWorkloadArgName: command.WorkloadRef})
}

// ParseApplicationTailoring reads the data document of a successful tailoring
// or preview and holds it to the command that asked for it.
func ParseApplicationTailoring(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (ApplicationTailoring, error) {
	var out ApplicationTailoring
	if !IsApplicationTailoringOperation(command.GetOperation()) {
		return out, errors.New("StackKit application tailoring command is required")
	}
	if err := ValidateResult(result, command); err != nil {
		return out, err
	}
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil || envelope.SchemaVersion != CommandResultVersion ||
		envelope.Command != applicationTailoringCommandName || envelope.Status != commandResultStatusSuccess {
		return out, fmt.Errorf("application tailoring returned no successful %s document", CommandResultVersion)
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil || decoder.Decode(&struct{}{}) != io.EOF || out.SchemaVersion != ApplicationTailoringResultVersion {
		return ApplicationTailoring{}, fmt.Errorf("application tailoring returned no %s document", ApplicationTailoringResultVersion)
	}
	if err := out.validate(command); err != nil {
		return ApplicationTailoring{}, err
	}
	return out, nil
}

func (out ApplicationTailoring) validate(command *agentpb.StackKitCommand) error {
	preview := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR_PREVIEW
	if out.WorkloadRef != command.WorkloadRef || out.DryRun != preview {
		return errors.New("application tailoring answered another command")
	}
	if !slices.Contains([]string{"clean", "identity", applicationTailoredBootstrapLevel}, out.BootstrapLevel) ||
		(!preview && out.BootstrapLevel != applicationTailoredBootstrapLevel) || len(out.Settings) > MaxTailoredSettings {
		return errors.New("application tailoring result is out of contract")
	}
	seen := make(map[string]bool, len(out.Settings))
	for _, setting := range out.Settings {
		if !ValidTailoredSetting(setting.ID, setting.State) || seen[setting.ID] ||
			(preview && setting.State == TailoredSettingSet) || len([]rune(setting.Title)) > maxApplicationTailoringTitle || len([]rune(setting.Fact)) > maxApplicationTailoringTitle {
			return errors.New("application tailoring result names an invalid setting")
		}
		seen[setting.ID] = true
	}
	return nil
}
