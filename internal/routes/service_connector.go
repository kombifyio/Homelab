package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimehealth"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The Owner reviews only one change at a time. Neither a server selector nor
// a URL, provider key, node, container or image is accepted from a client.
type connectorChange struct {
	Action                    string `json:"action"`
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
	ReviewDigest              string `json:"review_digest"`
	EnableAssistIfMissing     bool   `json:"enable_assist_if_missing,omitempty"`
}

type serviceConnectorRequest struct {
	connectorChange
	OwnerApproved bool `json:"owner_approved"`
}

// Each field is a single choice. Reject duplicate or case-folded answers and
// require the Assist option to be entirely absent on withdrawal.
func readConnectorApproval(body io.Reader) (serviceConnectorRequest, bool) {
	var r serviceConnectorRequest
	fields := map[string]any{
		"action": &r.Action, "expected_inventory_revision": &r.ExpectedInventoryRevision,
		"review_digest": &r.ReviewDigest, "owner_approved": &r.OwnerApproved,
		"enable_assist_if_missing": &r.EnableAssistIfMissing,
	}
	d := json.NewDecoder(body)
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return r, false
	}
	for d.More() {
		field, err := d.Token()
		name, ok := field.(string)
		if err != nil || !ok || fields[name] == nil || d.Decode(fields[name]) != nil {
			return r, false
		}
		delete(fields, name)
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || d.Decode(&struct{}{}) != io.EOF {
		return r, false
	}
	scope := (r.Action == "ensure" && r.EnableAssistIfMissing) ||
		(r.Action == "revoke" && fields["enable_assist_if_missing"] != nil)
	return r, scope && r.OwnerApproved && r.ExpectedInventoryRevision > 0 && applicationContainerPattern.MatchString(r.ReviewDigest)
}

func (h *serviceRuntimeHandlers) connectorRelease(ctx context.Context, tenant, stack string, cached bool) (jobs.ConnectorRelease, error) {
	if h.connectorAdmission != nil && !jobs.StageCandidateReleaseConfigured() {
		return h.connectorAdmission()
	}
	return jobs.ApplicationConnectorReleaseForStack(ctx, tenant, stack, cached)
}

func connectorUnavailable(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Connector setup awaits a published supporting StackKits pin and current node qualification", map[string]any{"reason_code": "application_connector_source_preview"})
}

// GetServiceRuntime reads the latest confirmed inventory timestamp. The
// aggregate head only stores the last material change. Require the exact
// same component, source and snapshot before using the newer observation.
func currentConnectorSource(t adoptionTarget, now time.Time) bool {
	row := t.head.Service
	if !jobs.HomeAssistantComponent(row) || row.ID != t.service.ID || row.ServerID != t.server.ID || row.StackID != t.stack.ID ||
		row.TenantID != t.tenant || t.server.TenantID != t.tenant || t.server.StackID != t.stack.ID || t.server.OwnerSubjectID != t.owner ||
		t.head.Revision <= 0 || t.stack.StackKitInstanceID == "" || t.server.WorkerID == "" || t.server.NodeID == "" ||
		t.server.Generation <= 0 || t.server.Metadata["identity_binding"] != controlplane.IdentityBindingHostKey ||
		t.server.InventoryRevision <= 0 || metadataInt64(row.Metadata, "inventory_revision") != t.server.InventoryRevision ||
		(t.server.ConnectionState != "connected" && t.server.ConnectionState != "degraded") ||
		t.service.TenantID != row.TenantID || t.service.ServerID != row.ServerID || t.service.StackID != row.StackID ||
		!jobs.HomeAssistantComponent(t.service) || metadataInt64(t.service.Metadata, "inventory_revision") != t.server.InventoryRevision ||
		jobs.ApplicationContainerIdentity(t.service) != jobs.ApplicationContainerIdentity(row) ||
		jobs.ApplicationConnectorImageDigest(t.service) != jobs.ApplicationConnectorImageDigest(row) ||
		t.service.ObservedAt == nil || t.service.ObservedAt.After(now.Add(30*time.Second)) || now.Sub(*t.service.ObservedAt) > runtimehealth.FreshHeartbeatWindow {
		return false
	}
	digest, ok := strings.CutPrefix(jobs.ApplicationConnectorImageDigest(row), "sha256:")
	return ok && applicationContainerPattern.MatchString(digest)
}

func (h *serviceRuntimeHandlers) connectorTarget(ctx context.Context, t adoptionTarget) (jobs.StackKitLifecycleRequest, bool) {
	authority, ok := h.orch.(interface {
		ReviewApplicationConnector(context.Context, jobs.StackKitLifecycleRequest) (string, int64, error)
	})
	if !ok || !currentConnectorSource(t, h.now()) {
		return jobs.StackKitLifecycleRequest{}, false
	}
	binding := &jobs.ApplicationConnectorBinding{ServerID: t.server.ID, ServerGeneration: t.server.Generation,
		LeaseID: t.server.LeaseID, ProviderRef: t.server.ProviderRef, NodeID: t.server.NodeID}
	req := jobs.StackKitLifecycleRequest{StackID: t.stack.ID, StackKitInstanceID: t.stack.StackKitInstanceID, TenantID: t.tenant,
		OwnerID: t.owner, AgentID: t.server.WorkerID, NodeID: t.server.NodeID, ServiceID: t.service.ID, ServiceKey: "smart-home", Connector: binding}
	agentID, generation, err := authority.ReviewApplicationConnector(ctx, req)
	if err != nil || agentID == "" || generation < 0 {
		return jobs.StackKitLifecycleRequest{}, false
	}
	req.AgentID = agentID
	binding.WorkerGeneration = generation
	return req, true
}

func connectorProjection(row *controlplane.ServiceRuntime) map[string]any {
	if id, ok := row.Metadata["application_connector_retirement"].(string); ok && id != "" && row.Metadata["application_connector"] == nil {
		return map[string]any{"status": "withdrawal_required", "operation_id": id}
	}
	raw, err := json.Marshal(row.Metadata["application_connector"])
	var retained map[string]any
	if err != nil || json.Unmarshal(raw, &retained) != nil {
		return nil
	}
	return retained
}

func localConnectorCheck(row *controlplane.ServiceRuntime, retained map[string]any, b *jobs.ApplicationConnectorBinding, now time.Time) (time.Time, bool) {
	verified, err := time.Parse(time.RFC3339Nano, stringFromAny(retained["verified_at"]))
	expiry, expiryErr := time.Parse(time.RFC3339Nano, stringFromAny(retained["expires_at"]))
	intent := jobs.ApplicationIntentRevision(row)
	worker, workerErr := strconv.ParseInt(fmt.Sprint(retained["worker_generation"]), 10, 64)
	return verified, b != nil && !row.MutationLock.Locked() && retained["status"] == "active" && retained["handed_over"] == true &&
		intent > 0 && intent == metadataInt64(row.Metadata, "application_connector_projection_revision") &&
		err == nil && !verified.After(now.Add(time.Minute)) &&
		expiryErr == nil && expiry.After(now) &&
		workerErr == nil && worker == b.WorkerGeneration && metadataInt64(retained, "server_generation") == b.ServerGeneration &&
		retained["node_id"] == b.NodeID && retained["lease_id"] == b.LeaseID && retained["provider_ref"] == b.ProviderRef &&
		retained["container_id"] == jobs.ApplicationContainerIdentity(row) && retained["image_digest"] == jobs.ApplicationConnectorImageDigest(row)
}

// An expired or stale grant still needs withdrawal. Never interpret an
// unrecognized projection as permission to start a new enrollment.
func connectorReview(t adoptionTarget, req jobs.StackKitLifecycleRequest, retained map[string]any) *connectorChange {
	row := t.head.Service
	if req.Connector == nil || row.MutationLock.Locked() {
		return nil
	}
	action := "ensure"
	if id, retiring := row.Metadata["application_connector_retirement"]; retiring {
		if retained["status"] != "withdrawal_required" || id != retained["operation_id"] || row.Metadata["application_connector_job_id"] != nil {
			return nil
		}
		action = "revoke"
	} else if retained != nil {
		switch retained["status"] {
		case "active":
			action = "revoke"
		case "revoked":
		default:
			return nil
		}
		if retained["container_id"] != jobs.ApplicationContainerIdentity(row) || retained["image_digest"] != jobs.ApplicationConnectorImageDigest(row) {
			return nil
		}
	} else if row.Metadata["application_connector"] != nil || row.Metadata["application_connector_job_id"] != nil {
		return nil
	}
	change := connectorChange{Action: action, ExpectedInventoryRevision: t.server.InventoryRevision, EnableAssistIfMissing: action == "ensure"}
	// Correlation only. The handler and job independently recheck authority.
	raw, _ := json.Marshal([]any{"home-assistant-review/v1", t.tenant, t.owner, t.stack.ID, t.stack.StackKitInstanceID,
		t.server.ID, t.server.Generation, t.server.WorkerID, req.AgentID, req.Connector.WorkerGeneration, t.server.NodeID,
		row.ID, t.head.Revision, jobs.ApplicationContainerIdentity(row), jobs.ApplicationConnectorImageDigest(row),
		row.Metadata["application_connector_job_id"], row.Metadata["application_connector_retirement"], change})
	digest := sha256.Sum256(raw)
	change.ReviewDigest = hex.EncodeToString(digest[:])
	return &change
}

// Even an owner with permission on more than one server must be looking at
// the same service, stack and tenant at every step of the approval.
func (h *serviceRuntimeHandlers) authorizeConnector(ctx context.Context, t adoptionTarget, id string) error {
	if t.service.ID != id || t.service.TenantID != t.tenant || t.stack.TenantID != t.tenant ||
		t.server == nil || t.server.TenantID != t.tenant || t.server.OwnerSubjectID != t.owner ||
		t.service.ServerID != t.server.ID || t.service.StackID != t.stack.ID || t.server.StackID != t.stack.ID ||
		t.head == nil || t.head.Service == nil || t.head.Service.ID != id || t.head.Service.TenantID != t.tenant ||
		t.head.Service.ServerID != t.server.ID || t.head.Service.StackID != t.stack.ID {
		return &inventoryError{status: http.StatusForbidden, reasonCode: "inventory_access_denied", message: "Inventory access denied"}
	}
	return authorizeOwnerServerOperate(ctx, h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID)
}

func (h *serviceRuntimeHandlers) readConnector(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return err
	}
	ctx := e.Request.Context()
	if err = h.authorizeConnector(ctx, t, e.Request.PathValue("serviceId")); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	row := t.head.Service
	retained := connectorProjection(row)
	var projection map[string]any
	if retained != nil {
		projection = map[string]any{}
		for _, key := range []string{"status", "receipt_digest", "operation_id", "application_version", "verified_at", "expires_at", "mcp_setup"} {
			if value := retained[key]; value != nil {
				projection[key] = value
			}
		}
	}
	release, admissionErr := h.connectorRelease(ctx, t.tenant, t.stack.ID, true)
	req, current := h.connectorTarget(ctx, t)
	now := h.now()
	verified, matches := localConnectorCheck(row, retained, req.Connector, now)
	matches = matches && current && admissionErr == nil && retained["guard_identity"] == "guard:"+t.server.ID+"/"+t.server.WorkerID
	qualified := matches && now.Sub(verified) <= runtimehealth.FreshHeartbeatWindow
	var change *connectorChange
	var pending bool
	reason := ""
	switch {
	case admissionErr != nil || !release.Reviewed:
		reason = "application_connector_source_preview"
	case row.MutationLock.Locked():
		reason = "service_locked"
	case !current:
		reason = "application_connector_verification_required"
	default:
		if id, err := h.activeServiceActionJob(ctx, t.tenant, t.stack.ID, row.ID, ""); err != nil {
			reason = "application_connector_operation_unavailable"
		} else if id != "" {
			pending = true
			reason = "application_connector_operation_pending"
		} else {
			change = connectorReview(t, req, retained)
			if change == nil || (change.Action == "revoke" && !qualified) {
				reason = "application_connector_verification_required"
			}
		}
	}
	// A timestamp can explain a recent handover between full inventories.
	// It cannot make a stale result dispatchable or grant access.
	if matches && !pending && !qualified && now.Sub(verified) <= 2*jobs.ConnectorMaintenanceInterval {
		projection["last_handover_at"] = verified.UTC()
	}
	return httpx.Success(e, http.StatusOK, map[string]any{
		"service_id": row.ID, "source_preview": admissionErr != nil || !release.Reviewed,
		"dispatchable": qualified && !pending, "connector": projection, "reason_code": reason,
		"change": change, "pending": pending,
	})
}

func (h *serviceRuntimeHandlers) setupConnector(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, true)
	if err != nil {
		return err
	}
	ctx := e.Request.Context()
	if err = h.authorizeConnector(ctx, t, e.Request.PathValue("serviceId")); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	key := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		return httpx.BadRequest(e, "A bounded Idempotency-Key is required", nil)
	}
	r, valid := readConnectorApproval(http.MaxBytesReader(e.Response, e.Request.Body, 4096))
	if !valid {
		return httpx.BadRequest(e, "Connector requires the exact reviewed change and Owner approval", nil)
	}
	if !jobs.HomeAssistantComponent(t.head.Service) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Connector requires the measured Home Assistant component", map[string]any{"reason_code": "application_connector_owned_source_required"})
	}
	if h.orch == nil || h.jobs == nil {
		return connectorUnavailable(e)
	}
	// Recover an acknowledgement, never repeat the operation. Current source
	// checks below still guard any request which could enqueue a new job.
	data, _ := json.Marshal(r.connectorChange)
	fingerprint := sha256.Sum256(data)
	replay := jobs.StackKitLifecycleRequest{TenantID: t.tenant, OwnerID: t.owner, StackID: t.stack.ID, StackKitInstanceID: t.stack.StackKitInstanceID, ServiceID: t.service.ID, ServiceKey: "smart-home",
		Operation: jobs.StackKitLifecycleApplicationConnector, DurableJobID: jobs.StackKitServiceActionJobID(t.tenant, t.owner, key), ServiceActionDigest: hex.EncodeToString(fingerprint[:])}
	if replayed, replayErr := h.replayServiceAction(e, t.tenant, t.service, replay.Operation, replay); replayed || replayErr != nil {
		return replayErr
	}
	if err = h.validateAdoptionSource(e, t, adoptionRequest{ExpectedInventoryRevision: r.ExpectedInventoryRevision}); err != nil {
		return err
	}
	release, err := h.connectorRelease(ctx, t.tenant, t.stack.ID, false)
	if err != nil || !release.Reviewed || release.Pin == nil {
		return connectorUnavailable(e)
	}
	req, current := h.connectorTarget(ctx, t)
	if !current {
		return connectorUnavailable(e)
	}
	row := t.head.Service
	review := connectorReview(t, req, connectorProjection(row))
	if review == nil || *review != r.connectorChange {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The connection or reviewed source has changed", map[string]any{"reason_code": "application_connector_review_changed"})
	}
	b := req.Connector
	b.ReleasePin = release.Pin
	b.ExpectedIntentRevision = jobs.ApplicationIntentRevision(row)
	b.ExpectedConnectorJobID, _ = row.Metadata["application_connector_job_id"].(string)
	b.Request.SchemaVersion = stackkitcommand.ApplicationConnectorRequestSchema
	b.Request.Connector.Binding = stackkitcommand.ConnectorSource{ResourceID: row.ID, ContainerID: jobs.ApplicationContainerIdentity(row), ImageDigest: jobs.ApplicationConnectorImageDigest(row), ServiceRevision: t.head.Revision}
	b.Request.Connector.Action = r.Action
	b.Request.Connector.EnableAssistIfMissing = r.EnableAssistIfMissing
	if r.Action == "ensure" {
		b.Request.Connector.ExpectedGuard = "guard:" + t.server.ID + "/" + t.server.WorkerID
	}
	req.Operation, req.OwnerApproved = replay.Operation, true
	req.DurableJobID, req.ServiceActionDigest = replay.DurableJobID, replay.ServiceActionDigest
	return h.enqueueServiceAction(e, t.tenant, t.stack.ID, row, req.Operation, req)
}

// A manual refresh may maintain an already approved key. Only the server
// owner can request it, using the existing approval and no caller inputs.
func (h *serviceRuntimeHandlers) verifyConnector(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return err
	}
	ctx := e.Request.Context()
	if err = h.authorizeConnector(ctx, t, e.Request.PathValue("serviceId")); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, 4097))
	var body map[string]json.RawMessage
	if readErr != nil || len(raw) > 4096 || json.Unmarshal(raw, &body) != nil || body == nil || len(body) != 0 {
		return httpx.BadRequest(e, "Connector verification accepts only an empty metadata object", nil)
	}
	if _, err = h.connectorRelease(e.Request.Context(), t.tenant, t.stack.ID, false); err != nil {
		return connectorUnavailable(e)
	}
	consumer, ok := h.orch.(interface {
		RefreshApplicationConnector(context.Context, string, string, string) (string, error)
	})
	if !ok {
		return connectorUnavailable(e)
	}
	id, err := consumer.RefreshApplicationConnector(e.Request.Context(), t.tenant, t.owner, t.service.ID)
	if err != nil {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Current connector setup, source and node authority are required for verification", map[string]any{"reason_code": "application_connector_verification_required"})
	}
	return httpx.Success(e, http.StatusAccepted, serviceActionResponse{JobID: id, ServiceID: t.service.ID, Action: jobs.StackKitLifecycleApplicationConnectorVerify, Status: "queued"})
}
