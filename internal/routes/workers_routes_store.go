package routes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/workerauth"
	"io"
	"net/http"
	"strings"
	"time"
)

// storeWorkerContext carries the derived (non-payload) values needed to build a
// control-plane Worker, keeping buildStoreWorker within the argument budget.
type storeWorkerContext struct {
	workerID  string
	serverID  string
	tokenHash string
	agentHash string
	clientIP  string
	now       time.Time
}

// buildStoreWorker maps a validated pairing token plus registration payload into
// the control-plane Worker upserted on registration.
func buildStoreWorker(token controlplane.PairingToken, req workerRegistrationRequest, ctx storeWorkerContext) controlplane.Worker {
	rawTags := registrationTags(req.Tags, token.Metadata)
	metadata := workerRegistrationMetadata(token.Metadata, rawTags)
	workerType := strings.TrimSpace(req.Type)
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		workerType = nodehandoff.WorkerTypeForNodeRole(role)
	}
	// The stored tags are parsed again by stack operations and deploy payloads,
	// so they hold only what registration may supply plus the token's facts.
	tags := nodehandoff.MergeTags(rawTags, metadata)
	resources := workerRegistrationResources(metadata)
	if ctx.agentHash != "" {
		if resources == nil {
			resources = map[string]any{}
		}
		resources["agent_token_sha256"] = ctx.agentHash
	}
	capabilities := workerRegistrationCapabilities(metadata)
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	capabilities["server_id"] = firstNonEmpty(ctx.serverID, runtimeServerIDForWorker(ctx.workerID))
	capabilities["runtime_agent_id"] = ctx.workerID
	if leaseID := runtimeLeaseIDFromMetadata(metadata); leaseID != "" {
		capabilities[runtimeLeaseIDKey] = leaseID
		capabilities["server_id"] = runtimeidentity.LeaseServerID(leaseID)
	}
	// A stack-scoped pairing token is created by the stack owner
	// (createPairingTokenFromStore requires owning the stack) and is validated
	// active/unexpired/owner-bound before we reach here, so it IS the operator's
	// approval of a worker for that stack. Stamping the worker approved on the
	// spot puts the BYOS lane on par with the managed lane (which deploys off the
	// lease) — no redundant manual /approve click, no ErrNoAssignedWorkers. A
	// token without a stack scope stays pending: it cannot satisfy the
	// stack-assigned deploy filter anyway and must not be blanket-approved.
	status, approved, approvedAt := "pending", false, (*time.Time)(nil)
	if strings.TrimSpace(token.StackID) != "" {
		status, approved, approvedAt = "approved", true, &ctx.now
	}
	return controlplane.Worker{
		ID:             ctx.workerID,
		TenantID:       token.TenantID,
		InstanceID:     token.InstanceID,
		StackID:        token.StackID,
		Hostname:       req.Hostname,
		IP:             ctx.clientIP,
		OS:             req.OS,
		Arch:           req.Arch,
		TokenHash:      ctx.tokenHash,
		Status:         status,
		Approved:       approved,
		ApprovedAt:     approvedAt,
		LastSeenAt:     &ctx.now,
		CPUCores:       int(req.CPU),
		RAMMB:          int(req.RAMMB),
		DiskGB:         int(req.DiskGB),
		GPU:            req.GPU,
		HasNVME:        req.HasNVME,
		HasHWTranscode: req.HasHWTranscode,
		DockerVersion:  req.DockerVersion,
		Type:           workerType,
		Provider:       req.Provider,
		Tags:           map[string]any{"raw": tags},
		OwnerSubjectID: token.OwnerSubjectID,
		Capabilities:   capabilities,
		Resources:      resources,
	}
}

func workerRegistrationMetadata(tokenMetadata map[string]any, rawTags string) map[string]any {
	metadata := nodehandoff.MergeMetadata(tokenMetadata, nodehandoff.MetadataFromTags(registrationTags(rawTags, tokenMetadata)))
	// A hypervisor role is an owner-approved enrollment class, never a free-form tag.
	if nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole) == "substrate" && nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyServerNodeRole) != "substrate" {
		metadata[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyServerNodeRole))
	}
	// Hosting classification is owner-declared when the pairing token is minted;
	// an unauthenticated worker registration must never manufacture that evidence
	// through its free-form tags.
	if environmentClass := nodehandoff.StringFromMap(tokenMetadata, nodehandoff.KeyRuntimeEnvironmentClass); environmentClass != "" {
		metadata[nodehandoff.KeyRuntimeEnvironmentClass] = environmentClass
	} else {
		delete(metadata, nodehandoff.KeyRuntimeEnvironmentClass)
	}
	if len(metadata) == 0 {
		return nil
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		metadata[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(role)
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		metadata[nodehandoff.KeyRequestedServices] = services
	}
	return metadata
}

func workerRegistrationCapabilities(metadata map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range managedBootstrapBinding(metadata) {
		out[key] = value
	}
	if environmentClass := strings.ToLower(nodehandoff.StringFromMap(metadata, nodehandoff.KeyRuntimeEnvironmentClass)); environmentClass != "" {
		out[nodehandoff.KeyRuntimeEnvironmentClass] = environmentClass
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		out[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(role)
		out["node_role"] = nodehandoff.NormalizeNodeRole(role)
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		out[nodehandoff.KeyRequestedServices] = services
		out["services"] = services
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func workerRegistrationResources(metadata map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{
		nodehandoff.KeyServerRemoteHost,
		nodehandoff.KeyServerRemoteUser,
		nodehandoff.KeyServerRemoteAuthMethod,
		nodehandoff.KeyServerRemoteCredential,
		nodehandoff.KeyServerRemoteSSHKey,
	} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			out[key] = value
		}
	}
	if port := nodehandoff.IntFromMap(metadata, nodehandoff.KeyServerRemotePort); port > 0 {
		out[nodehandoff.KeyServerRemotePort] = port
	}
	if nodehandoff.BoolFromMap(metadata, nodehandoff.KeyServerRemoteUseSudo) {
		out[nodehandoff.KeyServerRemoteUseSudo] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func workerStoreID(tenantID, tokenHash, hostname string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(tenantID),
		strings.TrimSpace(tokenHash),
		strings.ToLower(strings.TrimSpace(hostname)),
	}, "\x00")))
	return "worker_" + hex.EncodeToString(sum[:])[:24]
}

func workerStoreIDForLease(tenantID, leaseID string) string {
	return runtimeidentity.LeaseRuntimeAgentID(tenantID, leaseID)
}

func readWorkerRegistrationRequest(e *httpx.Event) (workerRegistrationRequest, string, bool) {
	var req workerRegistrationRequest
	body, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, workerRegistrationMaxBodyBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return req, "Request body too large", false
		}
		return req, "Invalid request body", false
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return req, "Invalid request body", false
	}
	req.Token = strings.TrimSpace(req.Token)
	req.Hostname = strings.TrimSpace(req.Hostname)
	req.OS = strings.TrimSpace(req.OS)
	req.Arch = strings.TrimSpace(req.Arch)
	req.DockerVersion = strings.TrimSpace(req.DockerVersion)
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))
	req.Provider = strings.TrimSpace(req.Provider)
	req.Tags = strings.TrimSpace(req.Tags)
	req.GPU = strings.TrimSpace(req.GPU)
	if req.Token == "" {
		return req, "token is required", false
	}
	if req.Hostname == "" {
		return req, "hostname is required", false
	}
	return req, "", true
}

// approve approves a worker through the control-plane store.
func (h workerRouteHandlers) approve(e *httpx.Event) error {
	ownerID, authErr := requireWorkerOwner(e)
	if authErr != nil || ownerID == "" {
		return authErr
	}
	id := e.Request.PathValue("id")
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.approve")
	if tenantErr != nil {
		return tenantErr
	}
	_, err := h.wst.ApproveWorker(e.Request.Context(), tenantID, id, ownerID, time.Now().UTC())
	if err != nil {
		if err == controlplane.ErrNotFound {
			return httpx.NotFound(e, "Worker not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to approve worker", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{routeMessageField: "Worker approved"})
}

func requireWorkerOwner(e *httpx.Event) (string, error) {
	ownerID, err := requireAuth(e)
	if err != nil || ownerID == "" {
		return "", err
	}
	return ownerID, nil
}

// requireBindingKey is the strict-mode boot gate for Guard command-binding
// signing (threat model F1).
func requireBindingKey(strict, haveKey bool) error {
	if strict && !haveKey {
		return errors.New(workerauth.StrictSecretEnv + " requires " + auth.EncryptionKeyEnvVar + " so Guard command bindings are signed")
	}
	return nil
}
