package appupdateauthority

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
)

// Only the installed control-plane store may supply this capability. Both
// methods must use the caller's transaction. No job payload can provide it.
type installedApplications interface {
	LockInstalledApplicationTx(ctx context.Context, tx *sql.Tx, tenant, stack, server string) error
	InstalledApplicationEvidenceTx(ctx context.Context, tx *sql.Tx, tenant, stack, server, agent, service, key string) (json.RawMessage, error)
}

// NewPostgresStore leaves automatic work disabled on a build without the
// inspection authority or on editions without a signed release feed.
func NewPostgresStore(db *sql.DB, installations *controlplane.PostgresStore, feed *appreleases.Reader) *PostgresStore {
	if db == nil || installations == nil || feed == nil {
		return nil
	}
	local, ok := any(installations).(installedApplications)
	if !ok {
		return nil
	}
	return &PostgresStore{DB: db, local: local, feed: feed}
}

// Consume the signed-runtime v1 observation under the same row locks as
// the claim. The installed authority has already rechecked the current
// enrollment, group, service revision, signed intent and release tuple.
func (store PostgresStore) readEvidence(ctx context.Context, tx *sql.Tx, inst Installation) (Evidence, error) {
	var zero Evidence
	raw, err := store.local.InstalledApplicationEvidenceTx(ctx, tx, inst.TenantID, inst.StackID, inst.ServerID, inst.AgentID, inst.ServiceID, inst.ServiceKey)
	if err != nil {
		return zero, notAuthorizedIfNoRows(err)
	}
	var facts struct {
		GuardVersion   string    `json:"guard_version"`
		Binding        string    `json:"binding"`
		ValidUntil     time.Time `json:"valid_until"`
		HeartbeatUntil time.Time `json:"heartbeat_until"`
		Inspection     struct {
			Schema         string    `json:"apiVersion"`
			Observation    string    `json:"observation"`
			ObservedAt     time.Time `json:"observed_at"`
			Service        string    `json:"service_key"`
			Workload       string    `json:"workload_ref"`
			UseCase        string    `json:"use_case"`
			Module         string    `json:"module"`
			Kit            string    `json:"kit"`
			OS             string    `json:"os_pin"`
			Arch           string    `json:"arch"`
			Intent         string    `json:"owner_intent"`
			IntentRevision uint64    `json:"intent_revision"`
			IntentDigest   string    `json:"intent_sha256"`
			Image          string    `json:"image_ref"`
			PlatformDigest string    `json:"platform_manifest_digest"`
			Version        string    `json:"version"`
			Health         string    `json:"health"`
		} `json:"inspection"`
	}
	if json.Unmarshal(raw, &facts) != nil {
		return zero, ErrNotAuthorized
	}
	d := facts.Inspection
	if d.Schema != "stackkit.application-update-inspection/v1" || d.Observation != "measured" || d.Health != "healthy" ||
		d.Service != inst.ServiceKey || d.Intent != "running" || d.IntentRevision == 0 || !digestPattern.MatchString(d.IntentDigest) ||
		!digestPattern.MatchString(facts.Binding) || !digestPattern.MatchString(d.PlatformDigest) || facts.GuardVersion == "" ||
		d.Image == "" || strings.Contains(d.Image, "@") || d.Version == "" || d.Module == "" || d.UseCase == "" || d.Workload == "" ||
		d.Arch == "" || d.Kit == "" || d.OS == "" || d.ObservedAt.IsZero() || !facts.ValidUntil.After(d.ObservedAt) {
		return zero, ErrNotAuthorized
	}
	// The plan's index digest can identify several platform images. Only the
	// actual running manifest qualifies as the receipt's old platform digest.
	image := d.Image + "@" + d.PlatformDigest
	version, _, _ := appcatalog.CurrentVersion(image, d.Version)
	snapshot := store.feed.Snapshot()
	application, ok := snapshot.Application(image)
	if !ok || application.Module != d.Module || version != strings.TrimPrefix(d.Version, "v") {
		return zero, ErrNotAuthorized
	}
	// The provider requires the stack's imported advanced trust binding,
	// an enrolled Guard host key and both verified executor operations.
	// An unbound or local-only installation cannot supply this observation.
	return Evidence{
		Installation: inst, Feed: snapshot, Binding: facts.Binding,
		Node:        appreleases.QualificationContext{Arch: d.Arch, Kit: d.Kit, OSPin: d.OS, GuardVersion: facts.GuardVersion, Mode: "advanced_guard"},
		WorkloadRef: d.Workload, UseCase: d.UseCase, Image: image, Version: d.Version,
		ObservedAt: d.ObservedAt, ValidUntil: facts.ValidUntil, HeartbeatValidUntil: facts.HeartbeatUntil,
	}, nil
}
