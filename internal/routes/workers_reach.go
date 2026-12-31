package routes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// workerReachMaxBody bounds one reach exchange: a host proof is at most 4 KiB.
const workerReachMaxBody = 16 << 10

// WorkerReach is the kombify Guard reach service as the worker routes use it.
type WorkerReach interface {
	Enroll(ctx context.Context, enrollment guardreach.Enrollment) error
	Exchange(ctx context.Context, tenantID, workerID string, request guardreach.ExchangeRequest) (*guardreach.Document, error)
	KeyContinuity(ctx context.Context, tenantID, workerID string, pairing, reset int64) (guardidentity.KeyContinuity, error)
	KeyContinuityTx(ctx context.Context, tx *sql.Tx, tenantID, workerID string, pairing, reset int64) (guardidentity.KeyContinuity, error)
	RecordKeySuccession(ctx context.Context, tx *sql.Tx, tenantID, workerID, next, statement string) error
}

// Reach document states a Guard receives when reach cannot apply to it.
const (
	reachStateDisabled     = "disabled"
	reachStateNeedsHostKey = "needs_host_key"
)

// keyContinuity is what the Guard of identity needs for a routine key renewal;
// without reach nothing at Connect depends on its key.
func (h workerRouteHandlers) keyContinuity(ctx context.Context, identity controlplane.WorkerIdentity) (guardidentity.KeyContinuity, error) {
	if h.reach == nil {
		return guardidentity.KeyContinuity{State: guardidentity.ContinuityNone}, nil
	}
	return h.reach.KeyContinuity(ctx, identity.TenantID, identity.WorkerID, identity.CredentialEpoch, identity.KeyReset)
}

var errKeyStays = errors.New("the Guard keeps its key")

// admitKeyRenewal refuses a routine renewal Connect could not follow: it would
// end the server's pairing. The statement of an admitted one is kept for kombify.me. It is asked in the transaction that replaces the key.
func (h workerRouteHandlers) admitKeyRenewal(statement, thumbprint string) func(context.Context, *sql.Tx, controlplane.WorkerIdentity) error {
	return func(ctx context.Context, tx *sql.Tx, current controlplane.WorkerIdentity) error {
		var continuity guardidentity.KeyContinuity
		var err error
		if h.reach != nil && tx != nil {
			continuity, err = h.reach.KeyContinuityTx(ctx, tx, current.TenantID, current.WorkerID, current.CredentialEpoch, current.KeyReset)
		} else {
			continuity, err = h.keyContinuity(ctx, current)
		}
		if err != nil {
			return err
		}
		if continuity.State == guardidentity.ContinuityWait || (continuity.State == guardidentity.ContinuityRequired &&
			!guardidentity.VerifyKeySuccession(statement, current.Thumbprint, thumbprint, continuity.SuccessionScope)) {
			return errKeyStays
		}
		if h.reach != nil && continuity.State == guardidentity.ContinuityRequired {
			return h.reach.RecordKeySuccession(ctx, tx, current.TenantID, current.WorkerID, thumbprint, statement)
		}
		return nil
	}
}

// enrollGuardReach records a key-bound Guard server for reach. It is best
// effort by design: a reach failure must never block or fail Guard enrollment
// or execution, so errors are logged and dropped.
func (h workerRouteHandlers) enrollGuardReach(ctx context.Context, authCtx runtimeAgentAuthContext) {
	if h.reach == nil || authCtx.Worker == nil {
		return
	}
	placement := "byo"
	if strings.TrimSpace(authCtx.LeaseID) != "" {
		placement = "managed"
	}
	if err := h.reach.Enroll(ctx, guardreach.Enrollment{
		TenantID: authCtx.TenantID, WorkerID: authCtx.RuntimeAgentID, ServerID: authCtx.ServerID,
		StackID: authCtx.StackID, OwnerSubjectID: authCtx.OwnerID, DisplayName: authCtx.Worker.Hostname,
		Placement: placement,
	}); err != nil {
		slog.Warn("guard_reach_enroll_failed", "runtime_agent_id", authCtx.RuntimeAgentID, "error", err.Error())
	}
}

// enrollGuardReachFromConnect records the server the owner just paired. The
// owner session is only present here, so this is where the owner's Connect
// tenant is captured.
func (h workerRouteHandlers) enrollGuardReachFromConnect(e *httpx.Event, enrollment workerEnrollmentContext) {
	if h.reach == nil || strings.TrimSpace(enrollment.OwnerID) == "" {
		return
	}
	connectTenant := ""
	if id := identity.FromContext(e.Request.Context()); id != nil {
		// Gateway scopes Connect by the owner's org id, else usr:<subject>; the
		// request that arrived through Gateway carries exactly that org id.
		if connectTenant = strings.TrimSpace(id.OrgID); connectTenant == "" && strings.TrimSpace(id.UserID) != "" {
			connectTenant = "usr:" + strings.TrimSpace(id.UserID)
		}
	}
	placement := "byo"
	if strings.TrimSpace(enrollment.LeaseID) != "" {
		placement = "managed"
	}
	if err := h.reach.Enroll(e.Request.Context(), guardreach.Enrollment{
		TenantID: enrollment.TenantID, WorkerID: firstNonEmpty(enrollment.RuntimeAgentID, enrollment.WorkerID),
		ServerID: enrollment.ServerID, StackID: enrollment.StackID, OwnerSubjectID: enrollment.OwnerID,
		Placement: placement, ConnectTenantID: connectTenant,
	}); err != nil {
		slog.Warn("guard_reach_enroll_failed", "runtime_agent_id", enrollment.RuntimeAgentID, "error", err.Error())
	}
}

// workerReach is the Guard's reach exchange. A Guard with a bound host key
// reports its relay state and hands over any host proof the control plane
// requested; the answer says where and as whom to connect its relay. Legacy
// bearer Guards have no key to prove and receive needs_host_key.
func (h workerRouteHandlers) workerReach(e *httpx.Event) error {
	id := strings.TrimSpace(e.Request.PathValue("id"))
	var request guardreach.ExchangeRequest
	body, readErr := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, workerReachMaxBody))
	if readErr != nil || (len(body) > 0 && json.Unmarshal(body, &request) != nil) {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	authCtx, ok := h.authenticateRuntimeAgent(e, id, workerInventoryRequest{RuntimeAgentID: id})
	if !ok {
		return nil
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	if h.reach == nil {
		return httpx.Success(e, http.StatusOK, map[string]any{"reach": guardreach.Document{State: reachStateDisabled}})
	}
	if authCtx.IdentityBinding != controlplane.IdentityBindingHostKey {
		return httpx.Success(e, http.StatusOK, map[string]any{"reach": guardreach.Document{State: reachStateNeedsHostKey}})
	}
	request.Identity = authCtx.Identity
	document, err := h.reach.Exchange(e.Request.Context(), authCtx.TenantID, authCtx.RuntimeAgentID, request)
	if err == nil && document.State == guardreach.StateNotEnrolled {
		// A Guard paired before reach existed: record it once, then answer.
		h.enrollGuardReach(e.Request.Context(), authCtx)
		document, err = h.reach.Exchange(e.Request.Context(), authCtx.TenantID, authCtx.RuntimeAgentID, request)
	}
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Guard reach is unavailable", nil)
	}
	h.signConnectorPairing(e.Request.Context(), authCtx, document)
	return httpx.Success(e, http.StatusOK, map[string]any{"reach": document})
}

// signConnectorPairing adds the statement the Guard's privileged half needs.
// Without a signature the server is not told to ask at all.
func (h workerRouteHandlers) signConnectorPairing(ctx context.Context, authCtx runtimeAgentAuthContext, document *guardreach.Document) {
	if document.ConnectorPairing == nil {
		return
	}
	task := document.ConnectorPairing
	document.ConnectorPairing = nil
	signer, err := h.bindingSignerFor(ctx, authCtx.TenantID, authCtx.RuntimeAgentID)
	pairing, ok := signer.(interface {
		SignConnectorPairing(*guardbinding.ConnectorPairingGrant) error
	})
	if err != nil || !ok || strings.TrimSpace(authCtx.ServerID) == "" || h.identityStore == nil {
		slog.Warn("guard_connector_pairing_unsigned", "runtime_agent_id", authCtx.RuntimeAgentID)
		return
	}
	identity, err := h.identityStore.GetWorkerIdentity(ctx, authCtx.TenantID, authCtx.RuntimeAgentID)
	if err != nil || identity == nil {
		slog.Warn("guard_connector_pairing_unsigned", "runtime_agent_id", authCtx.RuntimeAgentID)
		return
	}
	grant := guardbinding.NewConnectorPairingGrant(authCtx.TenantID, authCtx.RuntimeAgentID, authCtx.ServerID, identity.CredentialEpoch, time.Now())
	if err := pairing.SignConnectorPairing(&grant); err != nil {
		slog.Warn("guard_connector_pairing_unsigned", "runtime_agent_id", authCtx.RuntimeAgentID)
		return
	}
	task.Grant = &grant
	document.ConnectorPairing = task
}
