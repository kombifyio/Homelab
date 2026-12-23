package controlplane

import (
	"encoding/json"
	"strconv"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"golang.org/x/mod/semver"
	"google.golang.org/protobuf/proto"
)

// The authenticated full heartbeat identifies the installed runtime. The
// original Apply remains the authority for placement and the minimum pin.
type installedRuntime struct {
	generation int64
	guard      string
	pin        *agentpb.StackKitReleasePin
	validUntil time.Time
}

// The caller holds the worker, host key, server and applied-state locks.
// Even a generation-zero host must have an explicit generation in its proof.
func currentUpdateSupport(raw []byte, server, host, generationText string, heartbeat, now time.Time, applied *agentpb.StackKitReleasePin) (installedRuntime, error) {
	var zero installedRuntime
	generation, err := strconv.ParseInt(generationText, 10, 64)
	if err != nil || generation < 0 || strconv.FormatInt(generation, 10) != generationText {
		return zero, ErrInspectionMismatch
	}
	var v struct {
		Schema, Server, Host string
		Generation           *int64
		ObservedAt           time.Time `json:"observed_at"`
		Proof                stackkitcommand.InstalledUpdateSupport
	}
	if json.Unmarshal(raw, &v) != nil || v.Schema != "homelab.guard-update-support/v1" || v.Server != server ||
		v.Host != host || v.Generation == nil || *v.Generation != generation || !v.Proof.Valid() ||
		v.ObservedAt.IsZero() || v.ObservedAt.After(now) || v.Proof.MeasuredAt.After(v.ObservedAt) || heartbeat.After(now) {
		return zero, ErrInspectionMismatch
	}
	oldest := v.Proof.MeasuredAt
	if heartbeat.Before(oldest) {
		oldest = heartbeat
	}
	until := oldest.Add(runtimehealth.FreshHeartbeatWindow)
	if !now.Before(until) {
		return zero, ErrInspectionMismatch
	}

	// A same-version repack, architecture change or downgrade is not an
	// upgrade. The Guard rechecks the signed tree under lock at execution.
	pin := v.Proof.ReleasePin()
	if !proto.Equal(pin, applied) && (pin.PlatformOs != applied.PlatformOs || pin.PlatformArch != applied.PlatformArch ||
		!semver.IsValid(pin.Version) || !semver.IsValid(applied.Version) || semver.Compare(pin.Version, applied.Version) <= 0 ||
		pin.ArchiveSha256 == applied.ArchiveSha256 || pin.ReleaseIndexSha256 == applied.ReleaseIndexSha256) {
		return zero, ErrInspectionMismatch
	}
	return installedRuntime{generation: generation, guard: v.Proof.GuardVersion, pin: pin, validUntil: until}, nil
}
