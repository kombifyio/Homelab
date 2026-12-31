package routes

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/internal/guardbootstrap"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/workerauth"
	"net/http"
	"strings"
	"time"
)

type workerRegistrationRequest struct {
	Token          string  `json:"token"`
	Hostname       string  `json:"hostname"`
	OS             string  `json:"os"`
	Arch           string  `json:"arch"`
	CPU            float64 `json:"cpu_cores"`
	RAMMB          float64 `json:"ram_mb"`
	DiskGB         float64 `json:"disk_gb"`
	DockerVersion  string  `json:"docker_version"`
	Type           string  `json:"type"`
	Provider       string  `json:"provider"`
	Tags           string  `json:"tags"`
	HasNVME        bool    `json:"has_nvme"`
	HasHWTranscode bool    `json:"has_hw_transcode"`
	GPU            string  `json:"gpu"`
	// GuardPublicKey and AttemptID bind the registering Guard's host key. Both
	// are optional for legacy installers and required together otherwise.
	GuardPublicKey json.RawMessage `json:"guard_public_key,omitempty"`
	AttemptID      string          `json:"attempt_id,omitempty"`
	// PriorCustody is what the Guard still holds of earlier bindings and the
	// handoffs it completed (Guard G04). Absent for a Guard that predates it.
	PriorCustody *guardbinding.PriorCustody `json:"prior_custody,omitempty"`
}

const workerRegistrationMaxBodyBytes int64 = 64 << 10

type workerHeartbeatRequest struct {
	InstalledUpdateSupport *stackkitcommand.InstalledUpdateSupport `json:"installed_update_support,omitempty"`
	SourceEpoch            string                                  `json:"source_epoch"`
	SourceSequence         int64                                   `json:"source_sequence"`
	ObservedAt             time.Time                               `json:"observed_at"`
	CPUPercent             float64                                 `json:"cpu_percent"`
	MemoryUsedBytes        int64                                   `json:"memory_used_bytes"`
	MemoryTotalBytes       int64                                   `json:"memory_total_bytes"`
	DiskUsedBytes          int64                                   `json:"disk_used_bytes"`
	DiskTotalBytes         int64                                   `json:"disk_total_bytes"`
	UptimeSeconds          float64                                 `json:"uptime_seconds"`
	RuntimeConvergence     *runtimeconvergence.Snapshot            `json:"runtime_convergence,omitempty"`
	StackKitCapabilities   []string                                `json:"stackkit_capabilities,omitempty"`
	// GuardJournal is the additive durable-operations health of a Guard that
	// journals command intent and outcome; its absence marks a legacy Guard.
	GuardJournal *guardbinding.JournalHealth `json:"guard_journal,omitempty"`
	// GuardPosture is how the Guard is isolated and how its latest update went.
	GuardPosture *guardbinding.Posture `json:"guard_posture,omitempty"`
	// GuardTenantRebindStaged acknowledges the id of the tenant rebind offer
	// the Guard stored (guardidentity.TenantRebindOffer).
	GuardTenantRebindStaged string `json:"guard_tenant_rebind_staged,omitempty"`
	// StackKitHome is the StackKits home the Guard found on its server. It is
	// kept as an observation of that server and binds nothing.
	StackKitHome *nodehome.Observation `json:"stackkit_home,omitempty"`
	hostMaintenanceFacts
}

func (h workerRouteHandlers) register(e *httpx.Event) error {
	req, validationErr, ok := readWorkerRegistrationRequest(e)
	if !ok {
		return httpx.BadRequest(e, validationErr, nil)
	}

	return h.registerWithStore(e, req)
}

func (h workerRouteHandlers) registerWithStore(e *httpx.Event, req workerRegistrationRequest) error {
	now := time.Now().UTC()
	guard, guardProblem, guardOK := parseGuardRegistration(req)
	if !guardOK {
		return httpx.BadRequest(e, guardProblem, nil)
	}
	if guard != nil {
		if h.identityStore == nil {
			denyGuard(e, guardidentity.CodeIdentityUnavailable, "")
			return nil
		}
		// The key is bound only after its holder proves possession of it for
		// exactly this capability: a stolen capability cannot enrol a key the
		// thief does not hold the private half of (threat model F3).
		if !verifyGuardRegistrationProof(e, req.Token, guard, now) {
			return nil
		}
		// The same capability, attempt and key repeat a redemption whose
		// response was lost: replace the unconfirmed credential atomically.
		if handled, err := h.repeatGuardRegistration(e, req, *guard, now); handled {
			return err
		}
	}
	// Check the declared machine class before consuming the owner's capability.
	resolved, _, resolveErr := h.resolveStorePairingToken(e, req.Token)
	if resolveErr != nil || resolved == nil {
		return resolveErr
	}
	// A hypervisor pairing token admits only a Proxmox host. An ordinary
	// install-command token pasted into a Proxmox shell admits that host as a
	// substrate too: the owner minted the capability for this machine, and the
	// substrate class narrows what it may run (no StackKit commands) while
	// provider execution still waits for the owner's substrate binding.
	tokenSubstrate := nodehandoff.StringFromMap(resolved.Metadata, nodehandoff.KeyServerNodeRole) == "substrate"
	isSubstrate := req.Type == "substrate"
	if (tokenSubstrate && !isSubstrate) || (isSubstrate && (req.Provider != "proxmox" || req.OS != "linux" || runtimeLeaseIDFromMetadata(resolved.Metadata) != "")) {
		return httpx.BadRequest(e, "The machine class does not match the approved Node connection", nil)
	}
	// A server that still holds another tenant's command evidence, or presents
	// a handoff receipt, is checked before the owner's capability is consumed.
	keyThumbprint := ""
	if guard != nil {
		keyThumbprint = guard.thumbprint
	}
	handoffReceipts, admitted := h.admitPriorCustody(e, req.PriorCustody, resolved.TenantID, keyThumbprint)
	if !admitted {
		return nil
	}
	token, tokenHash, tokErr := h.claimStorePairingToken(e, req.Token, now)
	if tokErr != nil || token == nil {
		return tokErr
	}
	if isSubstrate && !tokenSubstrate {
		hostDeclared := hostDeclaredSubstratePairing(*token)
		token = &hostDeclared
	}

	// The pairing capability is single-use, but a failure that never issued an
	// enrollment credential must not burn it: a transient persistence or CA
	// failure releases the claim so the owner can retry the same token.
	enrollmentIssued := false
	defer func() {
		if enrollmentIssued || token == nil {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if releaseErr := h.wst.ReleasePairingTokenClaim(releaseCtx, token.TenantID, tokenHash); releaseErr != nil {
			logger.Default().Warn("worker_pairing_token_release_failed",
				"error", releaseErr,
				"tenant_id", token.TenantID,
				"stack_id", token.StackID,
			)
		}
	}()

	leaseID := runtimeLeaseIDFromMetadata(token.Metadata)
	workerID := workerStoreID(token.TenantID, tokenHash, req.Hostname)
	if leaseID != "" {
		workerID = workerStoreIDForLease(token.TenantID, leaseID)
	}
	if ownerErr := h.ensureStoreWorkerOwnership(e, *token, workerID); ownerErr != nil {
		return ownerErr
	}
	serverID := firstNonEmpty(runtimeidentity.LeaseServerID(leaseID), runtimeServerIDForWorker(workerID))
	if leaseID == "" && !isSubstrate {
		serverID = firstNonEmpty(
			plannedServerIDFromPairingToken(*token),
			h.plannedServerIDForStack(e.Request.Context(), token.TenantID, token.OwnerSubjectID, token.StackID, true),
			serverID,
		)
		workerID = h.existingPairingWorkerID(e.Request.Context(), *token, serverID, workerID)
		if guard != nil && plannedServerIDFromPairingToken(*token) == "" {
			if interrupted := h.interruptedGuardWorker(e.Request.Context(), *token, guard.thumbprint); interrupted != nil {
				workerID = interrupted.ID
				serverID = firstNonEmpty(stringFromAny(interrupted.Capabilities[workerFieldServerID]), serverID)
			}
		}
	}
	agentToken, agentTokenErr := h.issueRuntimeAgentToken()
	if agentTokenErr != nil || strings.TrimSpace(agentToken) == "" {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create runtime agent credential", nil)
	}

	handoffDigests, consumed := h.consumeHandoffReceipts(e, handoffReceipts, token.TenantID, workerID, keyThumbprint, now)
	if !consumed {
		return nil
	}
	registering := buildStoreWorker(*token, req, storeWorkerContext{
		workerID:  workerID,
		serverID:  serverID,
		tokenHash: tokenHash,
		agentHash: workerauth.SHA256Hex(agentToken),
		clientIP:  getClientIP(e),
		now:       now,
	})
	if len(handoffDigests) > 0 {
		if registering.Capabilities == nil {
			registering.Capabilities = map[string]any{}
		}
		registering.Capabilities[workerFieldTenantHandoffReceipts] = handoffDigests
	}
	worker, err := h.enrollRegisteringWorker(e.Request.Context(), registering, serverID, leaseID, now)
	if err != nil {
		httpx.RecordDependencyFailure(e, "workers.register.persist", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist worker enrollment", nil)
	}
	var guardIdentity *guardEnrollmentIdentity
	if guard != nil {
		// The key is bound together with the credential that was just stored:
		// the worker row may predate this redemption and keep an older hash.
		issued, issueErr := h.identityStore.IssueWorkerIdentity(e.Request.Context(), controlplane.WorkerIdentityIssue{
			TenantID: worker.TenantID, WorkerID: worker.ID, AttemptID: guard.attemptID,
			PairingTokenHash: tokenHash, Thumbprint: guard.thumbprint, PublicKeyJWK: guard.publicKeyJWK,
			CredentialSHA256: workerauth.SHA256Hex(agentToken), IssuedAt: now,
		})
		if issueErr != nil {
			httpx.RecordDependencyFailure(e, "workers.register.guard_identity", issueErr)
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to bind the Guard identity key", nil)
		}
		guardIdentity = &guardEnrollmentIdentity{State: issued.State, AttemptID: issued.AttemptID, Thumbprint: issued.Thumbprint, Enrollment: issued.CredentialEpoch}
	}
	var issuedIdentity *grpcserver.IssuedIdentity
	if h.agentIdentityIssuer != nil {
		commandClasses := []string{"health_check", "get_logs", "stackkit"}
		if isSubstrate {
			commandClasses = []string{"health_check", "get_logs"}
		}
		issuedIdentity, err = h.agentIdentityIssuer.IssueAgentIdentity(e.Request.Context(), grpcserver.IssueRequest{
			TenantID:              worker.TenantID,
			AgentID:               worker.ID,
			AllowedCommandClasses: commandClasses,
			EnrolledBy:            "pairing-redemption",
		})
		if err != nil {
			httpx.RecordDependencyFailure(e, "workers.register.agent_identity", err)
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to issue runtime agent identity", nil)
		}
	}
	accepted := worker.Approved && worker.Status == "approved"
	// The worker row and its agent identity are persisted: the redemption is
	// complete and the single-use claim must never be released from here on.
	enrollmentIssued = true
	if !isSubstrate {
		captureServerConnected(worker.OwnerSubjectID, leaseID)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return h.writeWorkerEnrollmentResponse(e, workerEnrollmentContext{
		WorkerID:       worker.ID,
		GuardRole:      worker.Type,
		ServerID:       serverID,
		RuntimeAgentID: worker.ID,
		TenantID:       worker.TenantID,
		OwnerID:        worker.OwnerSubjectID,
		StackID:        worker.StackID,
		LeaseID:        leaseID,
		Accepted:       accepted,
		AgentToken:     agentToken,
		GRPCIdentity:   issuedIdentity,
		GuardIdentity:  guardIdentity,
	})
}

// repeatGuardRegistration answers a repeated redemption of a pairing capability
// whose key binding is still unconfirmed. It reports handled=false when the
// capability has no binding yet, so the ordinary first redemption proceeds.
func (h workerRouteHandlers) repeatGuardRegistration(e *httpx.Event, req workerRegistrationRequest, guard guardRegistration, now time.Time) (bool, error) {
	parsed, parseErr := pairingtoken.Parse(req.Token)
	if parseErr != nil || parsed.Legacy || parsed.TenantID == "" {
		return false, nil
	}
	ctx := e.Request.Context()
	identity, err := h.identityStore.GetWorkerIdentityByPairing(ctx, parsed.TenantID, parsed.TokenHash)
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		httpx.RecordDependencyFailure(e, "workers.register.pairing_identity", err)
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to validate pairing token", nil)
	}
	if identity.State != controlplane.WorkerIdentityIssuedUnconfirmed ||
		identity.AttemptID != guard.attemptID || identity.Thumbprint != guard.thumbprint {
		return true, httpx.Unauthorized(e, "Token already used")
	}
	deadline := identity.IssuedAt.Add(controlplane.WorkerIdentityRedemptionWindow)
	if token, tokenErr := h.wst.GetPairingTokenByHash(ctx, parsed.TenantID, parsed.TokenHash); tokenErr == nil && token != nil &&
		token.ExpiresAt != nil && token.ExpiresAt.Before(deadline) {
		deadline = *token.ExpiresAt
	}
	worker, workerErr := h.wst.GetWorker(ctx, parsed.TenantID, identity.WorkerID)
	if workerErr != nil || worker == nil {
		httpx.RecordDependencyFailure(e, "workers.register.reissue_worker", workerErr)
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist worker enrollment", nil)
	}
	agentToken, tokenErr := h.issueRuntimeAgentToken()
	if tokenErr != nil || strings.TrimSpace(agentToken) == "" {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create runtime agent credential", nil)
	}
	reissued, reissueErr := h.identityStore.ReissueUnconfirmedWorkerIdentity(ctx, controlplane.WorkerIdentityReissue{
		TenantID: parsed.TenantID, WorkerID: identity.WorkerID, AttemptID: guard.attemptID,
		PairingTokenHash: parsed.TokenHash, Thumbprint: guard.thumbprint,
		NewCredentialSHA256: workerauth.SHA256Hex(agentToken), Now: now, Deadline: deadline,
	})
	switch {
	case errors.Is(reissueErr, controlplane.ErrWorkerIdentityWindowClosed):
		return true, httpx.Unauthorized(e, "Token expired")
	case errors.Is(reissueErr, controlplane.ErrConflict), errors.Is(reissueErr, controlplane.ErrNotFound):
		return true, httpx.Unauthorized(e, "Token already used")
	case reissueErr != nil:
		httpx.RecordDependencyFailure(e, "workers.register.reissue_identity", reissueErr)
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to persist worker enrollment", nil)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return true, h.writeWorkerEnrollmentResponse(e, workerEnrollmentContext{
		WorkerID: worker.ID, GuardRole: worker.Type, ServerID: stringFromAny(worker.Capabilities[workerFieldServerID]),
		RuntimeAgentID: worker.ID, TenantID: worker.TenantID, OwnerID: worker.OwnerSubjectID, StackID: worker.StackID,
		LeaseID: runtimeLeaseIDFromMetadata(worker.Capabilities), Accepted: worker.Approved,
		AgentToken: agentToken,
		GuardIdentity: &guardEnrollmentIdentity{
			State: reissued.State, AttemptID: reissued.AttemptID, Thumbprint: reissued.Thumbprint,
			Enrollment: reissued.CredentialEpoch,
		},
	})
}

// existingPairingWorkerID keeps a repeated owner-approved pairing bound to the
// worker identity already attached to the planned server. Pairing-token hashes
// are intentionally one-use and therefore cannot be the identity authority for
// re-enrollment; tenant, owner, stack and server bindings remain fail-closed.
func (h workerRouteHandlers) existingPairingWorkerID(ctx context.Context, token controlplane.PairingToken, serverID, fallback string) string {
	if h.serverStore == nil || strings.TrimSpace(serverID) == "" {
		return fallback
	}
	server, err := h.serverStore.GetServerRuntime(ctx, token.TenantID, serverID)
	if err != nil || server == nil || strings.TrimSpace(server.WorkerID) == "" ||
		server.TenantID != token.TenantID || server.OwnerSubjectID != token.OwnerSubjectID || server.StackID != token.StackID {
		return fallback
	}
	return strings.TrimSpace(server.WorkerID)
}

// resolveStorePairingToken resolves the pairing capability within the tenant
// encoded by current tokens. Retired opaque tokens retain a bounded global
// fallback for legacy stores; FORCE RLS intentionally makes that fallback miss
// in the canonical Postgres runtime, so the UI must issue a fresh current token.
func (h workerRouteHandlers) resolveStorePairingToken(e *httpx.Event, rawToken string) (*controlplane.PairingToken, string, error) {
	parsed, parseErr := pairingtoken.Parse(rawToken)
	if parseErr != nil {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	token, err := h.wst.GetPairingTokenByHash(e.Request.Context(), parsed.TenantID, parsed.TokenHash)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	if err != nil || token == nil {
		httpx.RecordDependencyFailure(e, "workers.register.pairing_lookup", err)
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to validate pairing token", nil)
	}
	if parsed.TenantID != "" && token.TenantID != parsed.TenantID {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	if token.Status != "active" || token.UsedAt != nil {
		return nil, "", httpx.Unauthorized(e, "Token already used")
	}
	if token.ExpiresAt != nil && !token.ExpiresAt.After(time.Now().UTC()) {
		return nil, "", httpx.Unauthorized(e, "Token expired")
	}
	if token.OwnerSubjectID == "" {
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Token missing user", nil)
	}
	return token, parsed.TokenHash, nil
}

// claimStorePairingToken is the authorization boundary for enrollment. Current
// tokens carry the tenant scope needed for the store's atomic compare-and-swap;
// retired opaque tokens must be replaced through the UI before registration.
func (h workerRouteHandlers) claimStorePairingToken(e *httpx.Event, rawToken string, claimedAt time.Time) (*controlplane.PairingToken, string, error) {
	parsed, parseErr := pairingtoken.Parse(rawToken)
	if parseErr != nil || parsed.Legacy {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	token, err := h.wst.ClaimPairingToken(e.Request.Context(), parsed.TenantID, parsed.TokenHash, claimedAt)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, "", httpx.Unauthorized(e, "Invalid or expired token")
	}
	if err != nil || token == nil {
		httpx.RecordDependencyFailure(e, "workers.register.pairing_claim", err)
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to claim pairing token", nil)
	}
	if token.TenantID != parsed.TenantID || token.TokenHash != parsed.TokenHash || token.Status != "used" || token.UsedAt == nil {
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to claim pairing token", nil)
	}
	if token.OwnerSubjectID == "" {
		return nil, "", httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Token missing user", nil)
	}
	return token, parsed.TokenHash, nil
}

// ensureStoreWorkerOwnership rejects re-registration of an existing worker that
// is already claimed by a different owner. A missing worker is not an error.
func (h workerRouteHandlers) ensureStoreWorkerOwnership(e *httpx.Event, token controlplane.PairingToken, workerID string) error {
	existing, err := h.wst.GetWorker(e.Request.Context(), token.TenantID, workerID)
	if err != nil {
		return nil
	}
	if existing.OwnerSubjectID != "" && existing.OwnerSubjectID != token.OwnerSubjectID {
		return httpx.Forbidden(e, "Not allowed")
	}
	return nil
}

var tokenOnlyRegistrationKeys = []string{
	runtimeLeaseIDKey, "runtime_lease_id", "planned_server_id", "spec_node_id",
	"provider_operation_id", guardbootstrap.MetadataOperationID, guardbootstrap.MetadataCloudInitSHA256,
}

var substrateOmittedRegistrationKeys = []string{
	nodehandoff.KeyRequestedServices, "stackkit_foundation",
	nodehandoff.KeyServerRemoteHost, nodehandoff.KeyServerRemoteUser, nodehandoff.KeyServerRemotePort,
	nodehandoff.KeyServerRemoteAuthMethod, nodehandoff.KeyServerRemoteCredential,
	nodehandoff.KeyServerRemoteSSHKey, nodehandoff.KeyServerRemoteUseSudo,
}

// registrationTags drops the free-form registration tags a host may not
// supply. Lease, planned-server, managed-bootstrap and hosting facts are
// written only when the owner's capability is minted; a hypervisor runs no
// StackKit and is never provisioned over SSH, so its tags cannot reintroduce
// the services or SSH facts its pairing omits.
func registrationTags(raw string, tokenMetadata map[string]any) string {
	refused := map[string]bool{nodehandoff.KeyRuntimeEnvironmentClass: true}
	for _, key := range tokenOnlyRegistrationKeys {
		refused[key] = true
	}
	if nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyServerNodeRole) == "substrate" {
		for _, key := range substrateOmittedRegistrationKeys {
			refused[key] = true
		}
	}
	kept := []string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, _, _ := strings.Cut(part, "=")
		if refused[strings.TrimSpace(key)] {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, ",")
}

// hostDeclaredSubstratePairing turns an ordinary pairing token redeemed by a
// Proxmox host into the same enrollment a hypervisor pairing token produces:
// no StackKit, no requested services, no planned stack server and no stack
// scope, so the host can never be selected as a StackKit target and stays
// pending like every hypervisor until the owner binds it.
func hostDeclaredSubstratePairing(token controlplane.PairingToken) controlplane.PairingToken {
	metadata := make(map[string]any, len(token.Metadata)+1)
	for key, value := range token.Metadata {
		metadata[key] = value
	}
	for _, key := range append([]string{"spec_node_id", "planned_server_id"}, substrateOmittedRegistrationKeys...) {
		delete(metadata, key)
	}
	metadata[nodehandoff.KeyServerNodeRole] = "substrate"
	metadata[nodehandoff.KeyRequestedServices] = []string{}
	token.Metadata = metadata
	token.StackID = ""
	return token
}
