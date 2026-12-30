package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/workerauth"
)

type workerConnectRequest struct {
	ServerID       string `json:"server_id"`
	RuntimeAgentID string `json:"runtime_agent_id"`
	StackID        string `json:"stack_id"`
	LeaseID        string `json:"lease_id"`
	Hostname       string `json:"hostname"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	Mode           string `json:"mode"`
	ConnectionMode string `json:"connection_mode"`
	Provider       string `json:"provider"`
}

type workerConnectCommand struct {
	TenantID           string
	OwnerID            string
	Request            workerConnectRequest
	EnrollmentSource   string
	EnrollmentMetadata map[string]any
	IdempotencyKey     string
	CredentialPolicy   workerConnectCredentialPolicy
}

type workerConnectCredentialPolicy string

const (
	workerConnectCredentialStrict workerConnectCredentialPolicy = "strict"
	workerConnectCredentialEnsure workerConnectCredentialPolicy = "ensure"
	workerConnectCredentialDefer  workerConnectCredentialPolicy = "defer"

	workerCredentialIdempotencyDigestDomain = "kombify-homelab/worker-credential-idempotency/v1"
	workerCredentialCASAttempts             = 8
	workerIdempotencyKeyMinLength           = 8
	workerIdempotencyKeyMaxLength           = 256
)

type workerConnectResult struct {
	Enrollment       workerEnrollmentContext
	WorkerCreated    bool
	ServerCreated    bool
	CredentialIssued bool
}

func (h workerRouteHandlers) connectServer(e *httpx.Event) error {
	if h.wst == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Worker store is required for server connect", nil)
	}
	ownerID, authErr := requireWorkerOwner(e)
	if authErr != nil || ownerID == "" {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.connect")
	if tenantErr != nil {
		return tenantErr
	}
	req, decodeErr := readWorkerConnectRequest(e)
	if decodeErr != nil {
		return httpx.BadRequest(e, decodeErr.Error(), nil)
	}
	idempotencyKey, idempotencyErr := requiredWorkerIdempotencyKey(e.Request)
	if idempotencyErr != nil {
		return httpx.BadRequest(e, idempotencyErr.Error(), nil)
	}
	if finished, err := h.rejectForeignConnectServer(e, tenantID, ownerID, strings.TrimSpace(req.ServerID)); finished {
		return err
	}
	if finished, err := h.rejectForeignConnectWorker(e, tenantID, ownerID, strings.TrimSpace(req.RuntimeAgentID)); finished {
		return err
	}
	stackID := strings.TrimSpace(req.StackID)
	leaseID := strings.TrimSpace(req.LeaseID)
	if leaseID != "" && !h.validateManagedRuntimeLeaseForConnect(e, tenantID, ownerID, stackID, leaseID) {
		return nil
	}
	result, err := h.connectServerApplication(e.Request.Context(), workerConnectCommand{
		TenantID: tenantID, OwnerID: ownerID, Request: req,
		EnrollmentSource: "connect-request", IdempotencyKey: idempotencyKey,
		CredentialPolicy: workerConnectCredentialStrict,
	})
	if err != nil {
		if errors.Is(err, controlplane.ErrConflict) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Server enrollment conflicts with an existing runtime identity", nil)
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create server enrollment", nil)
	}
	h.enrollGuardReachFromConnect(e, result.Enrollment)
	captureServerConnected(ownerID, leaseID)
	return h.writeWorkerEnrollmentResponse(e, result.Enrollment)
}

// rejectForeignConnectServer answers a named server the caller does not own.
// finished reports that the request has been answered.
func (h workerRouteHandlers) rejectForeignConnectServer(e *httpx.Event, tenantID, ownerID, serverID string) (finished bool, _ error) {
	if serverID == "" {
		return false, nil
	}
	if h.serverStore == nil {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Server store is required for server connect", nil)
	}
	server, err := h.serverStore.GetServerRuntime(e.Request.Context(), tenantID, serverID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (server == nil || server.OwnerSubjectID != ownerID)) {
		return true, httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch server", nil)
	}
	return false, nil
}

// rejectForeignConnectWorker answers a named worker the caller does not own.
// finished reports that the request has been answered.
func (h workerRouteHandlers) rejectForeignConnectWorker(e *httpx.Event, tenantID, ownerID, workerID string) (finished bool, _ error) {
	if workerID == "" {
		return false, nil
	}
	worker, err := h.wst.GetWorker(e.Request.Context(), tenantID, workerID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (worker == nil || worker.OwnerSubjectID != ownerID)) {
		return true, httpx.NotFound(e, "Worker not found")
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch worker", nil)
	}
	return false, nil
}

// applyWorkerConnectCredential mints, ensures or only reports the worker
// credential, as the command's credential policy says.
func (h workerRouteHandlers) applyWorkerConnectCredential(
	ctx context.Context,
	command workerConnectCommand,
	identity workerConnectIdentity,
	worker *controlplane.Worker,
	result *workerConnectResult,
) error {
	tenantID, ownerID, stackID := identity.tenantID, identity.ownerID, identity.stackID
	serverID, runtimeAgentID, req := identity.serverID, identity.runtimeAgentID, identity.req
	policy := command.CredentialPolicy
	if policy == "" {
		policy = workerConnectCredentialStrict
	}
	if policy != workerConnectCredentialDefer {
		requestDigest, digestErr := workerConnectRequestDigest(
			tenantID, ownerID, serverID, runtimeAgentID, req,
		)
		if digestErr != nil {
			return digestErr
		}
		credential, credentialErr := h.ensureWorkerCredential(ctx, workerCredentialRequest{
			TenantID: tenantID, OwnerID: ownerID, StackID: stackID,
			ServerID: serverID, RuntimeAgentID: runtimeAgentID,
			IdempotencyKey: command.IdempotencyKey, RequestDigest: requestDigest,
			AllowExisting: policy == workerConnectCredentialEnsure,
		})
		if credentialErr != nil {
			return credentialErr
		}
		result.CredentialIssued = credential.Changed
		result.Enrollment.AgentToken = credential.Token
		result.Enrollment.CredentialGeneration = credential.Generation
	} else if worker != nil {
		state, stateErr := controlplane.WorkerCredentialStateFromWorker(*worker)
		if stateErr != nil {
			return stateErr
		}
		result.Enrollment.CredentialGeneration = state.Generation
	}
	return nil
}

type workerCredentialRequest struct {
	TenantID           string
	OwnerID            string
	StackID            string
	ServerID           string
	RuntimeAgentID     string
	IdempotencyKey     string
	RequestDigest      string
	ExpectedGeneration int64
	Rotate             bool
	AllowExisting      bool
}

type workerCredentialResult struct {
	Token      string
	Generation int64
	Changed    bool
}

func (h workerRouteHandlers) ensureWorkerCredential(ctx context.Context, request workerCredentialRequest) (workerCredentialResult, error) {
	var result workerCredentialResult
	idempotencyKey, err := validateWorkerIdempotencyKey(request.IdempotencyKey)
	if err != nil {
		return result, err
	}
	request.IdempotencyKey = idempotencyKey
	request.RequestDigest = strings.TrimSpace(request.RequestDigest)
	if request.RequestDigest == "" {
		return result, fmt.Errorf("%w: credential request digest is required", controlplane.ErrConflict)
	}
	secret := h.configuredWorkerCredentialSecret()
	idempotencyDigest, err := workerauth.KeyedDigest(
		secret, workerCredentialIdempotencyDigestDomain, idempotencyKey,
	)
	if err != nil {
		return result, err
	}
	store, ok := h.workerCredentialStore()
	if !ok {
		return result, errors.New("worker credential store is required")
	}
	for attempt := 0; attempt < workerCredentialCASAttempts; attempt++ {
		attempted, retry, attemptErr := h.attemptWorkerCredentialUpdate(ctx, store, secret, idempotencyDigest, request)
		if !retry {
			return attempted, attemptErr
		}
	}
	return result, fmt.Errorf("%w: concurrent worker credential update did not converge", controlplane.ErrConflict)
}

// attemptWorkerCredentialUpdate runs one compare-and-swap round. retry is true
// only when another writer changed the credential between read and swap.
func (h workerRouteHandlers) attemptWorkerCredentialUpdate(
	ctx context.Context,
	store controlplane.WorkerCredentialStore,
	secret []byte,
	idempotencyDigest string,
	request workerCredentialRequest,
) (result workerCredentialResult, retry bool, err error) {
	worker, getErr := h.wst.GetWorker(ctx, request.TenantID, request.RuntimeAgentID)
	if getErr != nil {
		return result, false, getErr
	}
	state, stateErr := controlplane.WorkerCredentialStateFromWorker(*worker)
	if stateErr != nil {
		return result, false, stateErr
	}
	replayed, finished, replayErr := replayWorkerCredential(secret, idempotencyDigest, request, state)
	if finished {
		return replayed, false, replayErr
	}
	if admitErr := admitWorkerCredentialAdvance(request, state); admitErr != nil {
		return result, false, admitErr
	}

	nextGeneration := state.Generation + 1
	token, deriveErr := deriveWorkerCredential(secret, request, nextGeneration)
	if deriveErr != nil {
		return result, false, deriveErr
	}
	next := controlplane.WorkerCredentialState{
		TokenSHA256: workerauth.SHA256Hex(token), IdempotencySHA256: idempotencyDigest,
		RequestSHA256: request.RequestDigest, Generation: nextGeneration,
	}
	_, casErr := store.CompareAndSwapWorkerCredential(ctx, controlplane.WorkerCredentialCAS{
		TenantID: request.TenantID, WorkerID: request.RuntimeAgentID,
		Expected: state, Next: next,
	})
	if casErr == nil {
		return workerCredentialResult{Token: token, Generation: nextGeneration, Changed: true}, false, nil
	}
	if !errors.Is(casErr, controlplane.ErrConflict) {
		return result, false, casErr
	}
	return result, true, nil
}

// replayWorkerCredential answers a request the active credential already
// satisfies. finished is false when the generation has to advance.
func replayWorkerCredential(
	secret []byte,
	idempotencyDigest string,
	request workerCredentialRequest,
	state controlplane.WorkerCredentialState,
) (result workerCredentialResult, finished bool, err error) {
	if state.TokenSHA256 != "" &&
		state.IdempotencySHA256 == idempotencyDigest &&
		state.RequestSHA256 != request.RequestDigest {
		return workerCredentialResult{}, true, fmt.Errorf("%w: idempotency key was already used for a different worker credential request", controlplane.ErrConflict)
	}
	if !request.Rotate && request.AllowExisting && state.TokenSHA256 != "" {
		return workerCredentialResult{Generation: state.Generation}, true, nil
	}
	if state.TokenSHA256 != "" &&
		state.IdempotencySHA256 == idempotencyDigest &&
		state.RequestSHA256 == request.RequestDigest {
		token, deriveErr := deriveWorkerCredential(secret, request, state.Generation)
		if deriveErr != nil {
			return workerCredentialResult{}, true, deriveErr
		}
		if workerauth.SHA256Hex(token) != state.TokenSHA256 {
			return workerCredentialResult{}, true, fmt.Errorf("%w: configured worker token secret cannot reproduce the active credential", controlplane.ErrConflict)
		}
		return workerCredentialResult{Token: token, Generation: state.Generation}, true, nil
	}
	return result, false, nil
}

// admitWorkerCredentialAdvance fences who may move to the next generation.
func admitWorkerCredentialAdvance(request workerCredentialRequest, state controlplane.WorkerCredentialState) error {
	if request.Rotate {
		if state.Generation != request.ExpectedGeneration {
			return fmt.Errorf("%w: stale worker credential generation", controlplane.ErrConflict)
		}
	} else if state.TokenSHA256 != "" {
		return fmt.Errorf("%w: idempotency key or request does not match the active worker credential", controlplane.ErrConflict)
	} else if state.Generation != 0 {
		return fmt.Errorf("%w: tokenless worker has non-zero credential generation", controlplane.ErrConflict)
	}
	return nil
}

func deriveWorkerCredential(secret []byte, request workerCredentialRequest, generation int64) (string, error) {
	return workerauth.DeriveOpaqueToken(secret, workerauth.OpaqueTokenContext{
		TenantID: request.TenantID, OwnerID: request.OwnerID, StackID: request.StackID,
		ServerID: request.ServerID, RuntimeAgentID: request.RuntimeAgentID,
		RequestDigest: request.RequestDigest, IdempotencyKey: request.IdempotencyKey,
		Generation: generation,
	})
}

func (h workerRouteHandlers) workerCredentialStore() (controlplane.WorkerCredentialStore, bool) {
	if h.credentialStore != nil {
		return h.credentialStore, true
	}
	store, ok := h.wst.(controlplane.WorkerCredentialStore)
	return store, ok
}

func (h workerRouteHandlers) workerEnrollmentStore() (controlplane.WorkerEnrollmentStore, bool) {
	if h.enrollmentStore != nil {
		return h.enrollmentStore, true
	}
	store, ok := h.wst.(controlplane.WorkerEnrollmentStore)
	return store, ok
}

func (h workerRouteHandlers) configuredWorkerCredentialSecret() []byte {
	if len(h.credentialSecret) > 0 {
		return append([]byte(nil), h.credentialSecret...)
	}
	return workerauth.SecretFromEnv()
}

func workerConnectRequestDigest(tenantID, ownerID, serverID, runtimeAgentID string, req workerConnectRequest) (string, error) {
	return workerCredentialRequestDigest(struct {
		Operation      string `json:"operation"`
		TenantID       string `json:"tenant_id"`
		OwnerID        string `json:"owner_id"`
		ServerID       string `json:"server_id"`
		RuntimeAgentID string `json:"runtime_agent_id"`
		StackID        string `json:"stack_id"`
		LeaseID        string `json:"lease_id"`
		Hostname       string `json:"hostname"`
		OS             string `json:"os"`
		Arch           string `json:"arch"`
		Mode           string `json:"mode"`
		ConnectionMode string `json:"connection_mode"`
		Provider       string `json:"provider"`
	}{
		Operation: "connect", TenantID: strings.TrimSpace(tenantID),
		OwnerID: strings.TrimSpace(ownerID), ServerID: strings.TrimSpace(serverID),
		RuntimeAgentID: strings.TrimSpace(runtimeAgentID), StackID: strings.TrimSpace(req.StackID),
		LeaseID:  strings.TrimSpace(req.LeaseID),
		Hostname: strings.ToLower(firstNonEmpty(req.Hostname, serverID)),
		OS:       strings.ToLower(strings.TrimSpace(req.OS)), Arch: strings.ToLower(strings.TrimSpace(req.Arch)),
		Mode:           strings.ToLower(firstNonEmpty(req.Mode, "advanced")),
		ConnectionMode: strings.ToLower(strings.TrimSpace(req.ConnectionMode)),
		Provider:       strings.ToLower(strings.TrimSpace(req.Provider)),
	})
}

func workerCredentialRequestDigest(value any) (string, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func requiredWorkerIdempotencyKey(request *http.Request) (string, error) {
	if request == nil {
		return "", errors.New("exactly one Idempotency-Key header is required")
	}
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", errors.New("exactly one Idempotency-Key header is required")
	}
	return validateWorkerIdempotencyKey(values[0])
}

func validateWorkerIdempotencyKey(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) < workerIdempotencyKeyMinLength || len(value) > workerIdempotencyKeyMaxLength {
		return "", fmt.Errorf("Idempotency-Key must contain %d to %d characters", workerIdempotencyKeyMinLength, workerIdempotencyKeyMaxLength)
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return "", errors.New("Idempotency-Key must contain visible ASCII characters only")
		}
	}
	return value, nil
}

type workerCredentialRotateRequest struct {
	ExpectedCredentialGeneration *int64 `json:"expected_credential_generation"`
}

func (h workerRouteHandlers) rotateServerCredential(e *httpx.Event) error {
	ownerID, authErr := requireWorkerOwner(e)
	if authErr != nil || ownerID == "" {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.credentials.rotate")
	if tenantErr != nil {
		return tenantErr
	}
	idempotencyKey, idempotencyErr := requiredWorkerIdempotencyKey(e.Request)
	if idempotencyErr != nil {
		return httpx.BadRequest(e, idempotencyErr.Error(), nil)
	}
	var req workerCredentialRotateRequest
	if decodeErr := json.NewDecoder(e.Request.Body).Decode(&req); decodeErr != nil {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	if req.ExpectedCredentialGeneration == nil || *req.ExpectedCredentialGeneration < 0 {
		return httpx.BadRequest(e, "expected_credential_generation must be a non-negative integer", nil)
	}
	serverID := strings.TrimSpace(e.Request.PathValue("id"))
	server, worker, finished, err := h.loadRotatableWorkerCredential(e, tenantID, ownerID, serverID)
	if finished {
		return err
	}
	requestDigest, digestErr := workerCredentialRotationRequestDigest(
		tenantID, ownerID, server.StackID, server.ID, server.WorkerID,
		*req.ExpectedCredentialGeneration,
	)
	if digestErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to bind credential recovery request", nil)
	}
	credential, credentialErr := h.ensureWorkerCredential(e.Request.Context(), workerCredentialRequest{
		TenantID: tenantID, OwnerID: ownerID, StackID: server.StackID,
		ServerID: server.ID, RuntimeAgentID: server.WorkerID,
		IdempotencyKey: idempotencyKey, RequestDigest: requestDigest,
		ExpectedGeneration: *req.ExpectedCredentialGeneration, Rotate: true,
	})
	if errors.Is(credentialErr, controlplane.ErrConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Worker credential generation or idempotency request conflicts with the active credential", nil)
	}
	if credentialErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to rotate runtime agent credential", nil)
	}
	// The rotated credential ends the Guard's terminal relay and its sessions
	// (identity_revoked); the Guard reconnects under the new credential.
	h.terminalRelay.DisconnectWorker(tenantID, server.WorkerID)
	return h.writeWorkerEnrollmentResponse(e, workerEnrollmentContext{
		WorkerID: server.WorkerID, ServerID: server.ID, RuntimeAgentID: server.WorkerID,
		TenantID: tenantID, OwnerID: ownerID, StackID: server.StackID,
		LeaseID: runtimeLeaseIDFromMetadata(worker.Capabilities), Accepted: true,
		AgentToken: credential.Token, CredentialGeneration: credential.Generation,
	})
}

func workerCredentialRotationRequestDigest(
	tenantID, ownerID, stackID, serverID, runtimeAgentID string,
	expectedGeneration int64,
) (string, error) {
	return workerCredentialRequestDigest(struct {
		Operation                    string `json:"operation"`
		TenantID                     string `json:"tenant_id"`
		OwnerID                      string `json:"owner_id"`
		StackID                      string `json:"stack_id"`
		ServerID                     string `json:"server_id"`
		RuntimeAgentID               string `json:"runtime_agent_id"`
		ExpectedCredentialGeneration int64  `json:"expected_credential_generation"`
	}{
		Operation: "rotate", TenantID: strings.TrimSpace(tenantID), OwnerID: strings.TrimSpace(ownerID),
		StackID: strings.TrimSpace(stackID), ServerID: strings.TrimSpace(serverID),
		RuntimeAgentID:               strings.TrimSpace(runtimeAgentID),
		ExpectedCredentialGeneration: expectedGeneration,
	})
}

// loadRotatableWorkerCredential loads the server and runtime agent whose
// credential the owner may rotate. finished reports that the request has been
// answered.
func (h workerRouteHandlers) loadRotatableWorkerCredential(
	e *httpx.Event,
	tenantID, ownerID, serverID string,
) (_ *controlplane.ServerRuntime, _ *controlplane.Worker, finished bool, _ error) {
	server, serverErr := h.serverStore.GetServerRuntime(e.Request.Context(), tenantID, serverID)
	if errors.Is(serverErr, controlplane.ErrNotFound) {
		return nil, nil, true, httpx.NotFound(e, "Server not found")
	}
	if serverErr != nil {
		return nil, nil, true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load server credential binding", nil)
	}
	if strings.TrimSpace(server.OwnerSubjectID) != ownerID {
		// Another owner's server answers exactly like a missing one
		// (platform-s95wlq).
		return nil, nil, true, httpx.NotFound(e, "Server not found")
	}
	if strings.TrimSpace(server.WorkerID) == "" {
		return nil, nil, true, httpx.Forbidden(e, "Not allowed")
	}
	if bindingErr := validateServerConnectBinding(
		*server, tenantID, ownerID, server.StackID, server.ID, server.WorkerID,
	); bindingErr != nil {
		return nil, nil, true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Server credential binding conflicts with runtime inventory", nil)
	}
	worker, workerErr := h.wst.GetWorker(e.Request.Context(), tenantID, server.WorkerID)
	if errors.Is(workerErr, controlplane.ErrNotFound) {
		return nil, nil, true, httpx.NotFound(e, "Runtime agent not found")
	}
	if workerErr != nil {
		return nil, nil, true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load runtime agent credential binding", nil)
	}
	if bindingErr := validateWorkerConnectBinding(
		*worker, tenantID, ownerID, server.StackID, server.ID, server.WorkerID,
	); bindingErr != nil {
		return nil, nil, true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Server credential binding conflicts with runtime inventory", nil)
	}
	return server, worker, false, nil
}

func readWorkerConnectRequest(e *httpx.Event) (workerConnectRequest, error) {
	var req workerConnectRequest
	if e == nil || e.Request == nil || e.Request.Body == nil {
		return req, nil
	}
	err := json.NewDecoder(e.Request.Body).Decode(&req)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		return req, err
	}
	return normalizeWorkerConnectRequest(req), nil
}

func normalizeWorkerConnectRequest(req workerConnectRequest) workerConnectRequest {
	req.ServerID = strings.TrimSpace(req.ServerID)
	req.RuntimeAgentID = strings.TrimSpace(req.RuntimeAgentID)
	req.StackID = strings.TrimSpace(req.StackID)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	req.Hostname = strings.TrimSpace(req.Hostname)
	req.OS = strings.TrimSpace(req.OS)
	req.Arch = strings.TrimSpace(req.Arch)
	req.Mode = strings.TrimSpace(req.Mode)
	req.ConnectionMode = strings.TrimSpace(req.ConnectionMode)
	req.Provider = strings.TrimSpace(req.Provider)
	return req
}
