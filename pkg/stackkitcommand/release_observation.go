package stackkitcommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const (
	ReleaseObservationCapability = "stackkit.application-release.observe.v1"
	ReleaseObservationOperation  = "application-release.observe"
	releaseObservationSchema     = "stackkit.application-release-observation/v1"
	ReleaseObservationTimeout    = 45
)

// RequireReleaseObservation admits exactly the read-only invocation shipped
// by the pinned node. A different operation cannot inherit the read exemption.
func RequireReleaseObservation(c stackkitrelease.AdvancedOperationsCatalog) error {
	if err := c.Dispatchable(ReleaseObservationOperation); err != nil {
		return err
	}
	op, _ := c.Lookup(ReleaseObservationOperation)
	if op.Mutates || op.Requires != (stackkitrelease.AdvancedRequirements{}) ||
		op.Modes.Standard != "denied" || op.Modes.Advanced != "allowed" ||
		op.Command != "stackkit use-cases observe-release" || len(op.OptionalArgs) != 0 ||
		len(op.Results) != 1 || op.Results[0].Status != "success" || op.Results[0].SchemaVersion != releaseObservationSchema ||
		!slices.Equal(op.Argv, []string{"use-cases", "observe-release", "{useCase}", "--capability-sha256", "{capabilitySha256}", "--json"}) {
		return errors.New("installed application release observation has an unexpected contract")
	}
	return nil
}

// Validate a closed projection so adding another field to the command
// cannot silently introduce an effect into this operation.
func validateReleaseObservationCommand(c *agentpb.StackKitCommand) error {
	o := c.ReleaseObservation
	if o == nil || !commandIDPattern.MatchString(o.OriginalCommandId) || o.OriginalCommandId == c.CommandId ||
		!applicationUpdateDigestPattern.MatchString(o.CapabilitySha256) || !ValidApplicationUseCase(o.UseCase) ||
		c.TimeoutSeconds != ReleaseObservationTimeout || strings.TrimSpace(c.SpecPath) == "" || strings.TrimSpace(c.StackkitInstanceId) == "" {
		return errors.New("invalid application release observation identity")
	}
	if err := validateLocalExecutionPlacement(c, "release observation"); err != nil {
		return err
	}
	expected := &agentpb.StackKitCommand{
		CommandId: c.CommandId, Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE,
		WorkingDirectory: c.WorkingDirectory, SpecPath: c.SpecPath, TimeoutSeconds: ReleaseObservationTimeout,
		StackkitInstanceId: c.StackkitInstanceId, Release: c.Release,
		LocalNodeRef: c.LocalNodeRef, LocalSiteRef: c.LocalSiteRef, LocalExecutionChannelRef: c.LocalExecutionChannelRef,
		ReleaseObservation: &agentpb.StackKitReleaseObservation{OriginalCommandId: o.OriginalCommandId, CapabilitySha256: o.CapabilitySha256, UseCase: o.UseCase},
	}
	if !proto.Equal(expected, c) {
		return errors.New("release observation accepts only the original identity, workspace and installed release")
	}
	return nil
}

func ReleaseObservationArgs(c stackkitrelease.AdvancedOperationsCatalog, cmd *agentpb.StackKitCommand) ([]string, error) {
	if cmd.GetReleaseObservation() == nil {
		return nil, errors.New("missing release observation")
	}
	if err := ValidateCommand(cmd); err != nil {
		return nil, err
	}
	if err := RequireReleaseObservation(c); err != nil {
		return nil, err
	}
	o := cmd.ReleaseObservation
	return c.RenderRequiredArgv(ReleaseObservationOperation, map[string]string{"useCase": o.UseCase, "capabilitySha256": o.CapabilitySha256})
}

// ReleaseObservation is a point-in-time measurement, never a historical
// update outcome. An unresolved read may omit even the release record.
type ReleaseObservation struct {
	APIVersion       string    `json:"apiVersion"`
	Observation      string    `json:"observation"`
	Reason           string    `json:"reason_code,omitempty"`
	ObservedAt       time.Time `json:"observed_at"`
	CapabilityDigest string    `json:"capability_sha256"`
	CapabilityID     string    `json:"capability_id,omitempty"`
	OperationID      string    `json:"operation_id,omitempty"`
	State            string    `json:"operation_state,omitempty"`
	NodeRef          string    `json:"node_ref,omitempty"`
	WorkloadRef      string    `json:"workload_ref,omitempty"`
	UseCase          string    `json:"use_case,omitempty"`
	TargetDigest     string    `json:"target_digest,omitempty"`
	PriorDigest      string    `json:"prior_digest,omitempty"`
	SpecHash         string    `json:"applied_spec_hash,omitempty"`
	ApplyHash        string    `json:"apply_receipt_hash,omitempty"`
	Version          string    `json:"version,omitempty"`
	Runtime          *struct {
		ContainerID    string    `json:"container_id"`
		ImageID        string    `json:"image_config_digest"`
		StartedAt      time.Time `json:"started_at"`
		PlatformDigest string    `json:"platform_manifest_digest"`
		OS             string    `json:"os"`
		Arch           string    `json:"architecture"`
		Health         string    `json:"health"`
	} `json:"runtime,omitempty"`
}

// ParseReleaseObservation checks the command-result data independently of
// the enclosing success status. The caller must still check the live claim.
func ParseReleaseObservation(raw []byte, cmd *agentpb.StackKitCommand) (*ReleaseObservation, error) {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	o := cmd.GetReleaseObservation()
	if o == nil || len(raw) > 32<<10 || json.Unmarshal(raw, &env) != nil {
		return nil, errors.New("invalid observation envelope")
	}
	var d ReleaseObservation
	dec := json.NewDecoder(bytes.NewReader(env.Data))
	dec.DisallowUnknownFields()
	if dec.Decode(&d) != nil || d.APIVersion != releaseObservationSchema || d.CapabilityDigest != o.CapabilitySha256 || d.ObservedAt.IsZero() {
		return nil, errors.New("release observation does not match the requested capability")
	}
	if d.Observation == "unresolved" {
		if d.Runtime != nil || d.Version != "" || !commandIDPattern.MatchString(d.Reason) {
			return nil, errors.New("invalid unresolved release observation")
		}
		return &d, nil
	}
	r := d.Runtime
	if d.Reason != "" || d.CapabilityID == "" || len(d.CapabilityID) > 256 || !ValidApplicationReleaseOperationID(d.OperationID) ||
		d.UseCase != o.UseCase || d.NodeRef != cmd.LocalNodeRef || d.WorkloadRef == "" || !applicationUpdateVersionPattern.MatchString(d.Version) ||
		!specHashPattern.MatchString(d.TargetDigest) || !specHashPattern.MatchString(d.PriorDigest) || d.TargetDigest == d.PriorDigest ||
		!specHashPattern.MatchString(d.SpecHash) || !specHashPattern.MatchString(d.ApplyHash) ||
		r == nil || !sha256Pattern.MatchString(r.ContainerID) || !specHashPattern.MatchString(r.ImageID) || !specHashPattern.MatchString(r.PlatformDigest) ||
		r.PlatformDigest == r.ImageID || r.StartedAt.IsZero() || r.StartedAt.After(d.ObservedAt) ||
		r.Health != "healthy" || r.OS != cmd.Release.GetPlatformOs() || r.Arch != cmd.Release.GetPlatformArch() {
		return nil, errors.New("incomplete or contradictory release observation")
	}
	switch d.Observation {
	case "target_running":
		if d.State == "checkpointed" || d.State == "finalized" {
			return &d, nil
		}
	case "prior_running":
		if d.State == "rolled-back" || d.State == "finalized" {
			return &d, nil
		}
	}
	return nil, fmt.Errorf("release observation conflicts with the signed operation state")
}
