package stackkitcommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"google.golang.org/protobuf/proto"
)

const (
	UpdateInspectionCapability = "stackkit.application-update.inspect.v1"
	UpdateInspectionOperation  = "application-release.inspect"
	UpdateInspectionTimeout    = 45
	updateInspectionSchema     = "stackkit.application-update-inspection/v1"
)

func RequireUpdateInspection(c stackkitrelease.AdvancedOperationsCatalog) error {
	if err := c.Dispatchable(UpdateInspectionOperation); err != nil {
		return err
	}
	op, _ := c.Lookup(UpdateInspectionOperation)
	if op.Mutates || op.Requires != (stackkitrelease.AdvancedRequirements{TrustImported: true}) || op.Modes.Standard != "denied" || op.Modes.Advanced != "allowed" || op.Command != "stackkit use-cases inspect-update" || len(op.OptionalArgs) != 0 || len(op.Results) != 1 || op.Results[0].Status != "success" || op.Results[0].SchemaVersion != updateInspectionSchema || !slices.Equal(op.Argv, []string{"use-cases", "inspect-update", "{useCase}", "--json"}) {
		return errors.New("installed update inspection has an unexpected contract")
	}
	return nil
}

func validateUpdateInspectionCommand(c *agentpb.StackKitCommand) error {
	o := c.UpdateInspection
	if o == nil || !ValidApplicationUseCase(o.UseCase) || !commandIDPattern.MatchString(o.StackId) || !serviceKeyPattern.MatchString(o.WorkloadRef) || !serviceKeyPattern.MatchString(o.Module) || o.IssuedAtUnix <= 0 || o.ExpiresAtUnix <= o.IssuedAtUnix || o.ExpiresAtUnix-o.IssuedAtUnix > 90 || c.TimeoutSeconds != UpdateInspectionTimeout || strings.TrimSpace(c.SpecPath) == "" || strings.TrimSpace(c.StackkitInstanceId) == "" {
		return errors.New("invalid update inspection identity or lifetime")
	}
	if err := validateLocalExecutionPlacement(c, "update inspection"); err != nil {
		return err
	}
	expected := &agentpb.StackKitCommand{CommandId: c.CommandId, Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE, WorkingDirectory: c.WorkingDirectory, SpecPath: c.SpecPath, TimeoutSeconds: UpdateInspectionTimeout, StackkitInstanceId: c.StackkitInstanceId, Release: c.Release, LocalNodeRef: c.LocalNodeRef, LocalSiteRef: c.LocalSiteRef, LocalExecutionChannelRef: c.LocalExecutionChannelRef, UpdateInspection: &agentpb.StackKitUpdateInspection{UseCase: o.UseCase, StackId: o.StackId, WorkloadRef: o.WorkloadRef, Module: o.Module, IssuedAtUnix: o.IssuedAtUnix, ExpiresAtUnix: o.ExpiresAtUnix}}
	if !proto.Equal(expected, c) {
		return errors.New("update inspection accepts only its identity, workspace and installed release")
	}
	return nil
}

func UpdateInspectionArgs(c stackkitrelease.AdvancedOperationsCatalog, cmd *agentpb.StackKitCommand) ([]string, error) {
	if cmd.GetUpdateInspection() == nil {
		return nil, errors.New("missing update inspection")
	}
	if err := ValidateCommand(cmd); err != nil {
		return nil, err
	}
	if err := RequireUpdateInspection(c); err != nil {
		return nil, err
	}
	return c.RenderRequiredArgv(UpdateInspectionOperation, map[string]string{"useCase": cmd.UpdateInspection.UseCase})
}

type UpdateInspection struct {
	APIVersion     string    `json:"apiVersion"`
	Observation    string    `json:"observation"`
	Reason         string    `json:"reason_code,omitempty"`
	ObservedAt     time.Time `json:"observed_at"`
	StackID        string    `json:"stack_id,omitempty"`
	NodeRef        string    `json:"node_ref,omitempty"`
	WorkloadRef    string    `json:"workload_ref,omitempty"`
	Module         string    `json:"module,omitempty"`
	ServiceKey     string    `json:"service_key,omitempty"`
	UseCase        string    `json:"use_case,omitempty"`
	Kit            string    `json:"kit,omitempty"`
	OSPin          string    `json:"os_pin,omitempty"`
	Arch           string    `json:"arch,omitempty"`
	SpecHash       string    `json:"applied_spec_hash,omitempty"`
	PlanHash       string    `json:"plan_hash,omitempty"`
	ApplyHash      string    `json:"apply_receipt_hash,omitempty"`
	Intent         string    `json:"owner_intent,omitempty"`
	IntentRevision uint64    `json:"intent_revision,omitempty"`
	IntentDigest   string    `json:"intent_sha256,omitempty"`
	Version        string    `json:"version,omitempty"`
	Image          string    `json:"image_ref,omitempty"`
	ImageDigest    string    `json:"image_digest,omitempty"`
	PlatformDigest string    `json:"platform_manifest_digest,omitempty"`
	Health         string    `json:"health,omitempty"`
	StartedAt      time.Time `json:"started_at,omitempty"`
}

func exactInspectionObject(raw []byte, allowed map[string]bool) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("invalid inspection object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || !allowed[key] {
			return nil, errors.New("unexpected inspection field")
		}
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate inspection field")
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, errors.New("invalid inspection field")
		}
		fields[key] = value
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid inspection object ending")
	}
	return fields, nil
}

func validUpdateInspectionImage(image string) bool {
	if len(image) == 0 || len(image) > 512 || strings.Contains(image, "@") {
		return false
	}
	parsed, err := reference.Parse(image)
	if err != nil || parsed.String() != image {
		return false
	}
	_, named := parsed.(reference.Named)
	_, tagged := parsed.(reference.Tagged)
	return named && tagged
}

func ParseUpdateInspection(raw []byte, cmd *agentpb.StackKitCommand) (*UpdateInspection, error) {
	if cmd.GetUpdateInspection() == nil || ValidateCommand(cmd) != nil || len(raw) > 32<<10 {
		return nil, errors.New("invalid update inspection command or envelope")
	}
	envFields, err := exactInspectionObject(raw, map[string]bool{"schemaVersion": true, "command": true, "status": true, "data": true})
	if err != nil || len(envFields) != 4 {
		return nil, errors.New("invalid update inspection envelope")
	}
	var env struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.SchemaVersion != CommandResultVersion || env.Command != ResultCommandName(cmd.Operation) || env.Status != "success" {
		return nil, errors.New("invalid update inspection envelope")
	}
	fields, err := exactInspectionObject(env.Data, map[string]bool{"apiVersion": true, "observation": true, "reason_code": true, "observed_at": true, "stack_id": true, "node_ref": true, "workload_ref": true, "module": true, "service_key": true, "use_case": true, "kit": true, "os_pin": true, "arch": true, "applied_spec_hash": true, "plan_hash": true, "apply_receipt_hash": true, "owner_intent": true, "intent_revision": true, "intent_sha256": true, "version": true, "image_ref": true, "image_digest": true, "platform_manifest_digest": true, "health": true, "started_at": true})
	if err != nil {
		return nil, err
	}
	var d UpdateInspection
	dec := json.NewDecoder(bytes.NewReader(env.Data))
	dec.DisallowUnknownFields()
	if dec.Decode(&d) != nil || dec.Decode(new(any)) != io.EOF || d.APIVersion != updateInspectionSchema {
		return nil, errors.New("invalid update inspection result")
	}
	o := cmd.UpdateInspection
	if d.ObservedAt.IsZero() || d.ObservedAt.Before(time.Unix(o.IssuedAtUnix, 0)) || !d.ObservedAt.Before(time.Unix(o.ExpiresAtUnix, 0)) {
		return nil, errors.New("update inspection outside its lifetime")
	}
	if d.Observation == "held" {
		if len(fields) != 4 || !commandIDPattern.MatchString(d.Reason) {
			return nil, errors.New("invalid held update inspection")
		}
		return &d, nil
	}
	if d.Observation != "measured" || d.Reason != "" || d.StackID != o.StackId || d.NodeRef != cmd.LocalNodeRef || d.WorkloadRef != o.WorkloadRef || d.Module != o.Module || !serviceKeyPattern.MatchString(d.ServiceKey) || d.UseCase != o.UseCase || !serviceKeyPattern.MatchString(d.Kit) || !serviceKeyPattern.MatchString(d.OSPin) || d.Arch != cmd.Release.GetPlatformArch() || !specHashPattern.MatchString(d.SpecHash) || !specHashPattern.MatchString(d.PlanHash) || !specHashPattern.MatchString(d.ApplyHash) || !applicationUpdateVersionPattern.MatchString(d.Version) || !validUpdateInspectionImage(d.Image) || !specHashPattern.MatchString(d.ImageDigest) || !specHashPattern.MatchString(d.PlatformDigest) || d.Health != "healthy" || d.StartedAt.IsZero() || d.StartedAt.After(d.ObservedAt) {
		return nil, errors.New("incomplete or contradictory update inspection")
	}
	if (d.IntentRevision == 0) != (d.IntentDigest == "") || (d.IntentDigest != "" && !specHashPattern.MatchString(d.IntentDigest)) || (d.Intent == "running" && d.IntentRevision == 0) || (d.Intent != "plan_default" && d.Intent != "running") {
		return nil, errors.New("invalid update intent")
	}
	return &d, nil
}
