package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// serverPostureStepUpMaxAge bounds how old the multi-factor sign-in behind a
// repair, or behind the approval of automatic repair, may be. Both let the Guard
// change the host's firewall, ssh or update configuration.
const serverPostureStepUpMaxAge = 300 * time.Second

// Stable refusal reasons of the posture routes.
const (
	postureReasonStepUp      = "server_security_step_up_required"
	postureReasonNotReady    = "guard_not_connected"
	postureReasonUnavailable = "security_posture_unavailable"
)

// ServerPosture is the kombify Guard posture service as the server routes use
// it. Nil in editions that run no posture; the read model then carries none.
type ServerPosture interface {
	View(posture *guardposture.Posture) guardposture.View
	Views(ctx context.Context, tenantID string) (map[string]guardposture.View, error)
	RequestVerify(ctx context.Context, identity guardposture.Identity, displayName string) error
	Findings(ctx context.Context, tenantID, workerID string, limit int) ([]guardposture.FindingRecord, error)
	Repairs(ctx context.Context, tenantID, workerID string, limit int) ([]guardposture.Repair, error)
	RequestRepair(ctx context.Context, request guardposture.RepairRequest) (*guardposture.Repair, error)
	AutoRepair(ctx context.Context, tenantID, workerID string) (*guardposture.AutoRepairPolicy, error)
	SetAutoRepair(ctx context.Context, tenantID, workerID, actor string, enabled bool, controls []string, expiresAt time.Time) (*guardposture.AutoRepairPolicy, error)
}

// postureViews reads the tenant's posture views once. A read failure leaves the
// sections absent instead of failing the inventory, which never depends on
// posture.
func (h serverRuntimeHandlers) postureViews(ctx context.Context, tenantID string) map[string]guardposture.View {
	if h.posture == nil {
		return nil
	}
	views, err := h.posture.Views(ctx, tenantID)
	if err != nil {
		slog.Warn("guard_posture_read_failed", "error", err.Error())
		return nil
	}
	if views == nil {
		views = map[string]guardposture.View{}
	}
	return views
}

// applyPosture attaches the persisted posture to a server that has a Guard. A
// Guard that never reported is shown as unknown, never as secure.
func (h serverRuntimeHandlers) applyPosture(item *serverRuntimeResponse, workerID string, views map[string]guardposture.View) {
	if h.posture == nil || views == nil || strings.TrimSpace(workerID) == "" {
		return
	}
	view, ok := views[strings.TrimSpace(workerID)]
	if !ok {
		view = h.posture.View(nil)
	}
	item.Security, item.Recovery, item.Updates = serverSecurityFrom(view.Security), &view.Recovery, &view.Updates
	item.Power, item.Connector = view.Power, &view.Connector
}

// serverSecurity is the judged posture of the server read model
// (list_server_runtimes and the server detail). Like the findings read
// (postureSecuritySummary), an owner-approved exception keeps only its expiry:
// its owner and reason are free text the evidence only clips. The shallower
// Findings and Exception fields replace the embedded ones in the JSON.
type serverSecurity struct {
	guardposture.Security
	Findings []serverSecurityFinding `json:"findings"`
}

type serverSecurityFinding struct {
	guardposture.Finding
	Exception *serverSecurityException `json:"exception,omitempty"`
}

type serverSecurityException struct {
	ExpiresAt time.Time `json:"expires_at"`
}

func serverSecurityFrom(security guardposture.Security) *serverSecurity {
	out := &serverSecurity{Security: security, Findings: make([]serverSecurityFinding, 0, len(security.Findings))}
	out.Security.Findings = nil
	for _, finding := range security.Findings {
		item := serverSecurityFinding{Finding: finding}
		item.Finding.Exception = nil
		if finding.Exception != nil {
			item.Exception = &serverSecurityException{ExpiresAt: finding.Exception.ExpiresAt.UTC()}
		}
		out.Findings = append(out.Findings, item)
	}
	return out
}

// postureServer authenticates the owner, proves the server is theirs and
// returns it with its Guard identity. A server of another tenant or owner is
// indistinguishable from a missing one.
func (h serverRuntimeHandlers) postureServer(e *httpx.Event, capability string, mutating bool) (*controlplane.ServerRuntime, guardposture.Identity, string, error) {
	if h.posture == nil {
		return nil, guardposture.Identity{}, "", httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Security posture is unavailable", map[string]any{"reason": postureReasonUnavailable})
	}
	server, err := h.ownedServer(e, capability)
	if err != nil || server == nil {
		return nil, guardposture.Identity{}, "", err
	}
	ownerID, _, _ := authenticatedUser(e)
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if tenantErr != nil || strings.TrimSpace(server.TenantID) == "" || strings.TrimSpace(server.TenantID) != strings.TrimSpace(tenantID) {
		return nil, guardposture.Identity{}, "", httpx.NotFound(e, "Server not found")
	}
	if strings.TrimSpace(server.WorkerID) == "" {
		return nil, guardposture.Identity{}, "", httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server has no kombify Guard", map[string]any{"reason": postureReasonNotReady, "guidance": "Pair the server so a Guard reports its security posture."})
	}
	if mutating {
		if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.store, inventoryScope{tenantID: server.TenantID, ownerID: ownerID}, server.ID); err != nil {
			return nil, guardposture.Identity{}, "", writeInventoryHTTPError(e, err)
		}
	}
	identity := guardposture.Identity{
		TenantID:       server.TenantID,
		WorkerID:       strings.TrimSpace(server.WorkerID),
		ServerID:       server.ID,
		OwnerSubjectID: server.OwnerSubjectID,
		ManagedVPS:     strings.TrimSpace(server.LeaseID) != "",
	}
	return server, identity, firstNonEmpty(server.DisplayName, server.Name), nil
}

func firstSetupRepairDenial() error {
	return &guardposture.RepairDenial{
		Code:     guardposture.DenyFirstSetupRequired,
		Message:  "This server has not completed an approved homelab setup yet, so host security repairs cannot change it.",
		Guidance: "Complete the approved first setup or confirm an existing StackKits home on this server before requesting host security repairs or enabling automatic repair.",
	}
}

func repairReadinessUnavailable() error {
	return &guardposture.RepairDenial{
		Code:    guardposture.DenyUnavailable,
		Message: "Host security repair readiness cannot be verified right now.",
	}
}

// HostSecurityRepairAuthorizer checks from the canonical server, stack, worker
// and applied-state stores whether a Guard's host may receive host security
// repairs, automatic repair execution, or a local repair grant. Kombify-managed
// VPS hosts and BYOS hosts with a kombify-managed or joined StackKits home are
// admitted; pre-setup BYOS hosts and mismatched or retired servers fail closed.
func HostSecurityRepairAuthorizer(servers controlplane.ServerRuntimeStore, stacks controlplane.StackStore, workers ServerWorkerReader, applied controlplane.AppliedStateReader) func(context.Context, guardposture.Identity) error {
	return func(ctx context.Context, identity guardposture.Identity) error {
		tenantID := strings.TrimSpace(identity.TenantID)
		serverID := strings.TrimSpace(identity.ServerID)
		workerID := strings.TrimSpace(identity.WorkerID)
		ownerID := strings.TrimSpace(identity.OwnerSubjectID)
		if servers == nil || tenantID == "" || serverID == "" || workerID == "" || ownerID == "" {
			return firstSetupRepairDenial()
		}
		server, err := servers.GetServerRuntime(ctx, tenantID, serverID)
		if errors.Is(err, controlplane.ErrNotFound) || server == nil {
			return firstSetupRepairDenial()
		}
		if err != nil {
			return repairReadinessUnavailable()
		}
		if strings.TrimSpace(server.TenantID) != tenantID || !serverRuntimeOwnedBy(*server, ownerID) || strings.TrimSpace(server.WorkerID) != workerID {
			return firstSetupRepairDenial()
		}
		return admitServerSecurityRepair(ctx, server, servers, stacks, workers, applied)
	}
}

func (h serverRuntimeHandlers) admitPostureRepairHost(ctx context.Context, server *controlplane.ServerRuntime) error {
	var stacks controlplane.StackStore
	if h.home != nil && h.home.Stacks != nil {
		stacks = h.home.Stacks
	} else {
		stacks, _ = h.store.(controlplane.StackStore)
	}
	workers := h.workers
	if workers == nil && h.home != nil && h.home.Workers != nil {
		workers = h.home.Workers
	}
	if workers == nil {
		workers, _ = h.store.(ServerWorkerReader)
	}
	applied := h.appliedStates
	if applied == nil {
		applied, _ = h.store.(controlplane.AppliedStateReader)
	}
	return admitServerSecurityRepair(ctx, server, h.store, stacks, workers, applied)
}

func admitServerSecurityRepair(ctx context.Context, server *controlplane.ServerRuntime, servers controlplane.ServerRuntimeStore, stacks controlplane.StackStore, workers ServerWorkerReader, applied controlplane.AppliedStateReader) error {
	if server == nil || server.DecommissionedAt != nil || server.LifecycleState != string(serverregistry.LifecycleActive) {
		return firstSetupRepairDenial()
	}
	if strings.TrimSpace(stringFromAnyMap(server.Metadata, "server_node_role")) == "substrate" {
		return firstSetupRepairDenial()
	}
	if strings.TrimSpace(server.LeaseID) != "" {
		return nil
	}
	stackID := strings.TrimSpace(server.StackID)
	if stackID == "" {
		return firstSetupRepairDenial()
	}
	if stacks == nil {
		return repairReadinessUnavailable()
	}
	stack, err := stacks.GetStack(ctx, server.TenantID, stackID)
	if errors.Is(err, controlplane.ErrNotFound) || stack == nil {
		return firstSetupRepairDenial()
	}
	if err != nil {
		return repairReadinessUnavailable()
	}
	running, err := jobs.HomeOnServer(ctx, server, stack, workers, servers, applied, nil)
	if err != nil {
		return repairReadinessUnavailable()
	}
	if !running {
		return firstSetupRepairDenial()
	}
	return nil
}

// postureStepUp requires the entitlement that meters maintaining one's own
// server and either a fresh multi-factor sign-in of the person or an agent
// acting for the person, the same gate as releasing an unresolved outcome. It
// returns the acting agent for the audit record.
func (h serverRuntimeHandlers) postureStepUp(e *httpx.Event) (string, error) {
	gate := entitlementGateOrHosted(h.postureEntitlements)
	ctx := e.Request.Context()
	if !gate.SignedGrant(ctx, ServerMaintenanceEntitlement) {
		return "", tenantguard.PlanDenial(ServerMaintenanceEntitlement)
	}
	agentID, ok := freshPersonOrActingAgent(ctx, gate, h.now().UTC(), serverPostureStepUpMaxAge)
	if !ok {
		// Reject, not Error: a helper's caller stops on a non-nil error only.
		message, details := stepUpRefusal(ctx, "A fresh multi-factor sign-in is required to change the host's security configuration", postureReasonStepUp)
		return "", httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, message, details)
	}
	return agentID, nil
}

type postureVerifyResponse struct {
	ServerID    string    `json:"server_id"`
	RequestedAt time.Time `json:"requested_at"`
}

// postureVerify asks the Guard to observe the host now. It changes nothing on
// the host and is answered the next time the Guard checks in.
func (h serverRuntimeHandlers) postureVerify(e *httpx.Event) error {
	server, identity, name, err := h.postureServer(e, "homelab.servers.security.verify", false)
	if err != nil || server == nil {
		return err
	}
	if err := h.posture.RequestVerify(e.Request.Context(), identity, name); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Security posture is unavailable", nil)
	}
	return httpx.Success(e, http.StatusAccepted, postureVerifyResponse{ServerID: server.ID, RequestedAt: h.now().UTC()})
}

type postureFindingResponse struct {
	ID         string     `json:"id"`
	Key        string     `json:"key"`
	Scope      string     `json:"scope"`
	Severity   string     `json:"severity"`
	State      string     `json:"state"`
	Expected   string     `json:"expected"`
	Observed   string     `json:"observed"`
	ReasonCode string     `json:"reason_code,omitempty"`
	Capability string     `json:"remediation_capability,omitempty"`
	OpenedAt   time.Time  `json:"opened_at"`
	LastSeenAt time.Time  `json:"last_seen_at"`
	AlertedAt  *time.Time `json:"alerted_at,omitempty"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
}

// postureFindings lists the findings ledger of one server: the open findings
// and the recent history, which are the same persisted rows the read model and
// the alerts come from.
func (h serverRuntimeHandlers) postureFindings(e *httpx.Event) error {
	server, identity, _, err := h.postureServer(e, "homelab.servers.security.findings", false)
	if err != nil || server == nil {
		return err
	}
	records, err := h.posture.Findings(e.Request.Context(), identity.TenantID, identity.WorkerID, 200)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Security findings are unavailable", nil)
	}
	open, history := []postureFindingResponse{}, []postureFindingResponse{}
	for _, record := range records {
		item := postureFindingResponse{
			ID: record.ID, Key: record.Key, Scope: record.Scope, Severity: record.Severity, State: record.State,
			Expected: record.Expected, Observed: record.Observed, ReasonCode: record.ReasonCode, Capability: record.Capability,
			OpenedAt: record.OpenedAt, LastSeenAt: record.LastSeenAt, AlertedAt: record.AlertedAt, ResolvedAt: record.ResolvedAt,
		}
		if record.ResolvedAt == nil {
			open = append(open, item)
		} else {
			history = append(history, item)
		}
	}
	response := map[string]any{"server_id": server.ID, "open": open, "history": history}
	// The judged posture beside the ledger: a ledger without open findings says
	// nothing about whether, or when, the host was observed. A read failure
	// leaves it absent, like the server read model.
	if views := h.postureViews(e.Request.Context(), identity.TenantID); views != nil {
		view, ok := views[identity.WorkerID]
		if !ok {
			view = h.posture.View(nil)
		}
		response["security"] = postureSecuritySummary(view.Security)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, response)
}

type postureSecurityFindingResponse struct {
	Control            string                   `json:"control"`
	State              string                   `json:"state"`
	Severity           string                   `json:"severity"`
	Expected           string                   `json:"expected"`
	Observed           string                   `json:"observed"`
	Remediation        guardposture.Remediation `json:"remediation"`
	ReasonCode         string                   `json:"reason_code,omitempty"`
	ExceptionExpiresAt *time.Time               `json:"exception_expires_at,omitempty"`
}

type postureSecurityResponse struct {
	State           string                           `json:"state"`
	ReasonCode      string                           `json:"reason_code,omitempty"`
	BaselineVersion string                           `json:"baseline_version,omitempty"`
	ObservedAt      *time.Time                       `json:"observed_at,omitempty"`
	ExpiresAt       *time.Time                       `json:"expires_at,omitempty"`
	Findings        []postureSecurityFindingResponse `json:"findings"`
}

// postureSecuritySummary is the judged posture as an agent-facing read returns
// it: an owner-approved exception keeps only its expiry, because its owner and
// reason are free text the evidence only clips.
func postureSecuritySummary(security guardposture.Security) postureSecurityResponse {
	out := postureSecurityResponse{
		State: security.State, ReasonCode: security.ReasonCode, BaselineVersion: security.BaselineVersion,
		ObservedAt: security.ObservedAt, ExpiresAt: security.ExpiresAt, Findings: []postureSecurityFindingResponse{},
	}
	for _, finding := range security.Findings {
		item := postureSecurityFindingResponse{
			Control: finding.Control, State: finding.State, Severity: finding.Severity, Expected: finding.Expected,
			Observed: finding.Observed, Remediation: finding.Remediation, ReasonCode: finding.ReasonCode,
		}
		if finding.Exception != nil && !finding.Exception.ExpiresAt.IsZero() {
			expires := finding.Exception.ExpiresAt.UTC()
			item.ExceptionExpiresAt = &expires
		}
		out.Findings = append(out.Findings, item)
	}
	return out
}

func (h serverRuntimeHandlers) postureRepairs(e *httpx.Event) error {
	server, identity, _, err := h.postureServer(e, "homelab.servers.security.repairs", false)
	if err != nil || server == nil {
		return err
	}
	repairs, err := h.posture.Repairs(e.Request.Context(), identity.TenantID, identity.WorkerID, 50)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Security repairs are unavailable", nil)
	}
	if repairs == nil {
		repairs = []guardposture.Repair{}
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, map[string]any{"server_id": server.ID, "repairs": repairs})
}

var postureRepairFields = map[string]bool{"controls": true}

type postureRepairRequest struct {
	Controls []string `json:"controls"`
}

// postureRequestRepair admits a repair of named drifted controls. Every bound is
// enforced where the decision is made, so a retry, a double click or a second
// operator cannot step past one.
func (h serverRuntimeHandlers) postureRequestRepair(e *httpx.Event) error {
	server, identity, name, err := h.postureServer(e, "homelab.servers.security.repair", true)
	if err != nil || server == nil {
		return err
	}
	if !serverregistry.MutationsAllowed(server.ConnectionState) || server.LifecycleState != string(serverregistry.LifecycleActive) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The Guard is not connected", map[string]any{
			"reason": postureReasonNotReady, "guidance": "Wait until the server is connected, then repair again."})
	}
	agentID, err := h.postureStepUp(e)
	if err != nil {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, 4097))
	if readErr != nil || len(raw) > 4096 || !exactJSONObjectKeys(raw, postureRepairFields) {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	var request postureRepairRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	if admitErr := h.admitPostureRepairHost(e.Request.Context(), server); admitErr != nil {
		return writePostureRepairError(e, admitErr, h.now().UTC())
	}
	ownerID, _, _ := authenticatedUser(e)
	repair, repairErr := h.posture.RequestRepair(e.Request.Context(), guardposture.RepairRequest{
		Identity: identity, DisplayName: name, Controls: request.Controls, Mode: guardposture.RepairOperator, Actor: ownerID, ActingAgentID: agentID,
	})
	if repairErr != nil {
		return writePostureRepairError(e, repairErr, h.now().UTC())
	}
	slog.Warn("guard_security_repair_requested", "tenant_id", identity.TenantID, "worker_id", identity.WorkerID, "repair_id", repair.ID,
		"controls", strings.Join(repair.Controls, ","), "actor", ownerID, "agent_id", agentID)
	return httpx.Success(e, http.StatusAccepted, repair)
}

// writePostureRepairError maps a structured denial to a response the caller can
// act on: a state problem is a conflict, a bound is a rate limit with a retry
// time.
func writePostureRepairError(e *httpx.Event, err error, now time.Time) error {
	denial, ok := guardposture.IsRepairDenial(err)
	if !ok {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Security repair is unavailable", nil)
	}
	status := http.StatusConflict
	switch denial.Code {
	case guardposture.DenyCooldown, guardposture.DenyAttemptsExhausted, guardposture.DenyCircuitOpen:
		status = http.StatusTooManyRequests
	case guardposture.DenyUnavailable:
		status = http.StatusServiceUnavailable
	case guardposture.DenyControlUnknown:
		status = http.StatusBadRequest
	}
	details := map[string]any{"reason": denial.Code, "guidance": denial.Guidance}
	if denial.Control != "" {
		details["control"] = denial.Control
	}
	if denial.RetryAfter != nil {
		details["retry_after"] = denial.RetryAfter.UTC().Format(time.RFC3339)
		if seconds := int(denial.RetryAfter.Sub(now).Seconds()) + 1; seconds > 0 {
			e.Response.Header().Set("Retry-After", strconv.Itoa(seconds))
		}
	}
	return httpx.Error(e, status, ksapi.ErrCodeConflict, denial.Message, details)
}

func (h serverRuntimeHandlers) postureAutoRepair(e *httpx.Event) error {
	server, identity, _, err := h.postureServer(e, "homelab.servers.security.auto-repair", false)
	if err != nil || server == nil {
		return err
	}
	policy, err := h.posture.AutoRepair(e.Request.Context(), identity.TenantID, identity.WorkerID)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Automatic repair settings are unavailable", nil)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, autoRepairResponse(server.ID, policy, h.now().UTC()))
}

var postureAutoRepairFields = map[string]bool{"enabled": true, "controls": true, "expires_at": true}

type postureAutoRepairRequest struct {
	Enabled   bool      `json:"enabled"`
	Controls  []string  `json:"controls"`
	ExpiresAt time.Time `json:"expires_at"`
}

// postureSetAutoRepair records the owner's approval of automatic repair for a
// small safe set of controls, or withdraws it. The approval expires and never
// renews itself. Withdrawing by the owner in person is never gated on plan,
// step-up, or home setup state so safe revocation always succeeds.
func (h serverRuntimeHandlers) postureSetAutoRepair(e *httpx.Event) error {
	server, identity, _, err := h.postureServer(e, "homelab.servers.security.auto-repair.set", false)
	if err != nil || server == nil {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, 4097))
	if readErr != nil || len(raw) > 4096 {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	var request postureAutoRepairRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	if request.Enabled && !exactJSONObjectKeys(raw, postureAutoRepairFields) {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	ownerID, _, _ := authenticatedUser(e)
	agentID := ""
	if request.Enabled {
		if server.DecommissionedAt != nil || server.LifecycleState != string(serverregistry.LifecycleActive) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The Guard is not connected", map[string]any{
				"reason": postureReasonNotReady, "guidance": "Wait until the server is active, then enable automatic repair again."})
		}
		if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.store, inventoryScope{tenantID: server.TenantID, ownerID: ownerID}, server.ID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
		agentID, err = h.postureStepUp(e)
		if err != nil {
			return err
		}
		if admitErr := h.admitPostureRepairHost(e.Request.Context(), server); admitErr != nil {
			return writePostureRepairError(e, admitErr, h.now().UTC())
		}
	} else if !inventoryOwnerInPerson(e) {
		if err := authorizeOwnerServerOperate(e.Request.Context(), h.policy, h.store, inventoryScope{tenantID: server.TenantID, ownerID: ownerID}, server.ID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
		agentID, err = h.postureStepUp(e)
		if err != nil {
			return err
		}
	}
	policy, setErr := h.posture.SetAutoRepair(e.Request.Context(), identity.TenantID, identity.WorkerID, ownerID, request.Enabled, request.Controls, request.ExpiresAt)
	if setErr != nil {
		if _, isDenial := guardposture.IsRepairDenial(setErr); isDenial {
			return writePostureRepairError(e, setErr, h.now().UTC())
		}
		if errors.Is(setErr, guardposture.ErrAutoRepairInvalid) {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, setErr.Error(), map[string]any{"reason": "auto_repair_invalid", "allowed_controls": guardposture.AutoRepairSafeControls})
		}
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Automatic repair settings are unavailable", nil)
	}
	slog.Warn("guard_auto_repair_policy_set", "tenant_id", identity.TenantID, "worker_id", identity.WorkerID, "enabled", request.Enabled, "actor", ownerID, "agent_id", agentID)
	return httpx.Success(e, http.StatusOK, autoRepairResponse(server.ID, policy, h.now().UTC()))
}

func autoRepairResponse(serverID string, policy *guardposture.AutoRepairPolicy, now time.Time) map[string]any {
	controls := policy.Controls
	if controls == nil {
		controls = []string{}
	}
	allowed := append([]string(nil), guardposture.AutoRepairSafeControls...)
	sort.Strings(allowed)
	response := map[string]any{
		"server_id": serverID, "enabled": policy.Enabled, "active": policy.Active(now), "controls": controls,
		"expires_at": policy.ExpiresAt, "approved_by": policy.ApprovedBy, "approved_at": policy.ApprovedAt, "allowed_controls": allowed,
		"version": policy.Version,
	}
	// The registered policy version a Guard's local repair evidence must name;
	// a server that never had an approval has none.
	if policy.PolicyID != "" {
		response["policy_id"] = policy.PolicyID
	}
	return response
}
