package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// The applied-state read of one server (platform-pi2zxk): what the last
// verified Apply installed on it, from stack_applied_states. It never reads
// the saved spec. Only `current` may be relied on; every other status says
// why not.
const (
	serverAppliedStateSchema = "homelab.server-applied-state/v1"
	// serverAppliedStateMaxAge is how long the newest evidence (a verified
	// Apply or a clean drift check after it) keeps the fact current.
	serverAppliedStateMaxAge = 24 * time.Hour

	appliedStateCurrent     = "current"
	appliedStateChanging    = "changing"
	appliedStateStale       = "stale"
	appliedStateUnverified  = "unverified"
	appliedStateUnavailable = "unavailable"
)

type serverAppliedStateSource struct {
	JobID     string `json:"job_id"`
	Operation string `json:"operation"`
}

type serverAppliedStateResponse struct {
	SchemaVersion   string                         `json:"schema_version"`
	ServerID        string                         `json:"server_id"`
	KitDeploymentID string                         `json:"kit_deployment_id,omitempty"`
	NodeRef         string                         `json:"node_ref,omitempty"`
	Status          string                         `json:"status"`
	ReasonCode      string                         `json:"reason_code,omitempty"`
	ApplyGeneration *int64                         `json:"apply_generation,omitempty"`
	RecordedAt      *time.Time                     `json:"recorded_at,omitempty"`
	Release         *controlplane.AppliedRelease   `json:"release,omitempty"`
	Edition         *string                        `json:"edition"`
	EditionStatus   string                         `json:"edition_status"`
	PlanHash        string                         `json:"plan_hash,omitempty"`
	ApplyResultHash string                         `json:"apply_result_hash,omitempty"`
	AppliedAt       *time.Time                     `json:"applied_at,omitempty"`
	VerifiedAt      *time.Time                     `json:"verified_at,omitempty"`
	CheckedAt       *time.Time                     `json:"checked_at,omitempty"`
	EvidenceAt      *time.Time                     `json:"evidence_at,omitempty"`
	ExpiresAt       *time.Time                     `json:"expires_at,omitempty"`
	ChangingJobID   string                         `json:"changing_job_id,omitempty"`
	Source          *serverAppliedStateSource      `json:"source,omitempty"`
	Workloads       []controlplane.AppliedWorkload `json:"workloads"`
	// AutoWiring is the generic post-deploy plan of the applied use cases,
	// present only while the record is current. Its relay activation default
	// is a hook for the consumer to activate; it carries no credential.
	AutoWiring *stackkitrelease.AutoWiringPlan `json:"auto_wiring,omitempty"`
	ReadAt     time.Time                       `json:"read_at"`
}

func (h serverRuntimeHandlers) appliedState(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.read")
	if err != nil || server == nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	response, err := resolveServerAppliedState(e.Request.Context(), h.appliedStates, h.store, *server, h.now().UTC())
	var readErr *appliedStateReadError
	if errors.As(err, &readErr) {
		httpx.RecordDependencyFailure(e, readErr.stage, readErr.err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The applied state is unavailable", map[string]any{"reason": "applied_state_read_failed"})
	}
	if err != nil {
		return err
	}
	response.AutoWiring = h.autoWiringPlan(e.Request.Context(), *server, response)
	return httpx.Success(e, http.StatusOK, response)
}

// appliedStateServers is the part of the canonical server store the
// applied-state resolution reads: the servers of one deployment.
type appliedStateServers interface {
	ListServerRuntimesByTenant(ctx context.Context, tenantID, stackID string) ([]controlplane.ServerRuntime, error)
}

// appliedStateReadError is a failed store read of the applied-state
// resolution; stage names the read for the dependency record.
type appliedStateReadError struct {
	stage string
	err   error
}

func (e *appliedStateReadError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *appliedStateReadError) Unwrap() error { return e.err }

// resolveServerAppliedState is the one reading of what the last verified
// Apply installed on server. The applied-state read serves it, and the backup
// read names the Apply it carries (runtimeBackupApplyFrom), so both answer
// from the same row with the same status rules.
func resolveServerAppliedState(ctx context.Context, appliedStates controlplane.AppliedStateReader, servers appliedStateServers, server controlplane.ServerRuntime, now time.Time) (serverAppliedStateResponse, error) {
	response := serverAppliedStateResponse{
		SchemaVersion: serverAppliedStateSchema, ServerID: server.ID, KitDeploymentID: strings.TrimSpace(server.StackID),
		Status: appliedStateUnavailable, EditionStatus: "not_recorded", Workloads: []controlplane.AppliedWorkload{}, ReadAt: now,
	}
	if response.KitDeploymentID == "" {
		response.ReasonCode = "server_not_in_kit_deployment"
		return response, nil
	}
	if appliedStates == nil {
		response.ReasonCode = "applied_state_not_provisioned"
		return response, nil
	}
	rows, err := appliedStates.ListStackAppliedStates(ctx, server.TenantID, response.KitDeploymentID)
	if errors.Is(err, controlplane.ErrAppliedStateNotProvisioned) {
		response.ReasonCode = "applied_state_not_provisioned"
		return response, nil
	}
	if err != nil {
		return serverAppliedStateResponse{}, &appliedStateReadError{stage: "servers.applied_state.read", err: err}
	}
	nodeRef := strings.TrimSpace(stringFromAnyMap(server.Metadata, "spec_node_id"))
	if nodeRef == "" && len(rows) == 1 && servers != nil {
		// A server without a recorded StackSpec node is that node only when
		// it is the deployment's one server.
		deploymentServers, listErr := servers.ListServerRuntimesByTenant(ctx, server.TenantID, response.KitDeploymentID)
		if listErr != nil {
			return serverAppliedStateResponse{}, &appliedStateReadError{stage: "servers.applied_state.servers", err: listErr}
		}
		active := 0
		for _, candidate := range deploymentServers {
			if strings.TrimSpace(candidate.StackID) == response.KitDeploymentID && candidate.DecommissionedAt == nil {
				active++
			}
		}
		if active == 1 {
			nodeRef = rows[0].NodeRef
		}
	}
	if nodeRef == "" {
		response.ReasonCode = "server_node_unbound"
		if len(rows) == 0 {
			response.ReasonCode = "no_verified_apply"
		}
		return response, nil
	}
	response.NodeRef = nodeRef
	var row *controlplane.StackAppliedState
	for index := range rows {
		if rows[index].NodeRef == nodeRef {
			row = &rows[index]
		}
	}
	if row == nil {
		response.ReasonCode = "no_verified_apply"
		return response, nil
	}
	generation, recordedAt := row.Generation, row.ObservedAt
	response.ApplyGeneration, response.RecordedAt = &generation, &recordedAt
	response.Source = &serverAppliedStateSource{JobID: row.SourceJobID, Operation: row.SourceOperation}
	if row.Status != controlplane.AppliedStateStatusVerified {
		response.Status, response.ReasonCode = appliedStateUnverified, row.ReasonCode
		return response, nil
	}
	if row.ServerID != server.ID {
		// The evidence was taken while another server, or no identifiable
		// one, held this node: it says nothing about this server.
		response.Status, response.ReasonCode = appliedStateUnavailable, "applied_state_of_other_server"
		if row.ServerID == "" {
			response.ReasonCode = "server_unbound_at_apply"
		}
		return response, nil
	}
	release := row.Release
	response.Release = &release
	if release.Edition == "public" || release.Edition == "private" {
		response.Edition, response.EditionStatus = &release.Edition, "recorded"
	}
	response.PlanHash, response.ApplyResultHash = row.PlanHash, row.ApplyResultHash
	response.AppliedAt, response.VerifiedAt, response.CheckedAt = row.AppliedAt, row.VerifiedAt, row.CheckedAt
	evidence := row.VerifiedAt
	if row.CheckedAt != nil && (evidence == nil || row.CheckedAt.After(*evidence)) {
		evidence = row.CheckedAt
	}
	if evidence != nil {
		expires := evidence.Add(serverAppliedStateMaxAge)
		response.EvidenceAt, response.ExpiresAt = evidence, &expires
	}
	if row.Workloads != nil {
		response.Workloads = row.Workloads
	}
	changeID, changeState, err := appliedStates.StackChangeSince(ctx, server.TenantID, response.KitDeploymentID, nodeRef, row.ObservedAt, jobs.AppliedStateUnchangedOperations())
	switch {
	case err != nil:
		return serverAppliedStateResponse{}, &appliedStateReadError{stage: "servers.applied_state.jobs", err: err}
	case changeID != "" && (changeState == "pending" || changeState == "running"):
		response.Status, response.ReasonCode, response.ChangingJobID = appliedStateChanging, "lifecycle_change_running", changeID
	case changeID != "":
		// The change ended without its outcome reaching the record (for
		// example a job abandoned after its process died): nothing proves
		// what the node runs now.
		response = serverAppliedStateResponse{
			SchemaVersion: response.SchemaVersion, ServerID: response.ServerID, KitDeploymentID: response.KitDeploymentID,
			NodeRef: response.NodeRef, Status: appliedStateUnverified, ReasonCode: "lifecycle_change_unrecorded",
			ApplyGeneration: response.ApplyGeneration, RecordedAt: response.RecordedAt, EditionStatus: "not_recorded",
			ChangingJobID: changeID, Source: response.Source, Workloads: []controlplane.AppliedWorkload{}, ReadAt: response.ReadAt,
		}
	case response.ExpiresAt == nil || !now.Before(*response.ExpiresAt):
		response.Status, response.ReasonCode = appliedStateStale, "evidence_expired"
	default:
		response.Status = appliedStateCurrent
	}
	return response, nil
}
