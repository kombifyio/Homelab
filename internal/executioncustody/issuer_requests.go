package executioncustody

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/google/uuid"
)

// remoteIssuer answers the authenticated requests of the admitted callers.
type remoteIssuer struct {
	issuer   *Issuer
	provider *Provider
	callers  callerRegistry
}

func (h *remoteIssuer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	caller := servicecall.FromContext(r.Context())
	if caller == nil {
		http.Error(w, "issuer caller required", http.StatusUnauthorized)
		return
	}
	grant, ok := h.callers.byCaller[caller.Service]
	id, err := uuid.Parse(caller.RequestID)
	if !ok || err != nil || id == uuid.Nil || id.String() != caller.RequestID {
		http.Error(w, "issuer request denied", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method denied", http.StatusMethodNotAllowed)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, remotePath)
	if action == "issue" && id.Version() != 7 {
		http.Error(w, "capability request requires UUIDv7", http.StatusBadRequest)
		return
	}
	if mutates(action) && !h.claimRequest(w, r, grant, caller.RequestID) {
		return
	}
	h.dispatch(w, r, grant, id, action)
}

// claimRequest admits a mutating request once and answers a refused one.
func (h *remoteIssuer) claimRequest(w http.ResponseWriter, r *http.Request, grant CallerGrant, requestID string) bool {
	err := h.provider.claimRequest(r.Context(), grant, requestID, r.URL.Path)
	if err == nil {
		return true
	}
	status := http.StatusServiceUnavailable
	if errors.Is(err, errRequestReplay) {
		status = http.StatusConflict
	}
	http.Error(w, "execution request admission denied", status)
	return false
}

func (h *remoteIssuer) dispatch(w http.ResponseWriter, r *http.Request, grant CallerGrant, id uuid.UUID, action string) {
	switch action {
	case "worker-binding/pins", "worker-binding/sign", "worker-binding/local-grant", "worker-binding/predecessor-recovery", "worker-binding/connector-pairing":
		var request workerBindingRequest
		if !decodeIssuerRequest(w, r, &request) {
			return
		}
		h.provider.serveWorkerBinding(w, r, grant, request)
	case "metadata":
		if !decodeIssuerRequest(w, r, &struct{}{}) {
			return
		}
		respondIssuer(w, Metadata{IssuerID: h.issuer.IssuerID(), KeyID: h.issuer.KeyID(), Bundle: h.issuer.TrustBundle(), CallerKeyID: h.callers.kidByCaller[grant.Caller], Grant: grant}, nil)
	case "binding":
		h.serveBinding(w, r, grant)
	case "bind":
		h.serveBind(w, r, grant)
	case "issue":
		h.serveIssue(w, r, grant, id)
	default:
		h.provider.serve(w, r, grant)
	}
}

// serveBinding returns the recorded trust binding of an admitted deployment.
func (h *remoteIssuer) serveBinding(w http.ResponseWriter, r *http.Request, grant CallerGrant) {
	var request TrustBinding
	if !decodeIssuerRequest(w, r, &request) {
		return
	}
	if !h.admitted(r, grant, request.TenantID, request.DeploymentID, "") {
		http.Error(w, "issuer scope denied", http.StatusForbidden)
		return
	}
	binding, err := h.issuer.TrustBindingFor(r.Context(), request.TenantID, request.DeploymentID)
	if err == nil && grant.OwnerRef != "" && binding.OwnerRef != grant.OwnerRef {
		http.Error(w, "issuer owner denied", http.StatusForbidden)
		return
	}
	respondIssuer(w, binding, err)
}

// serveBind records a trust binding once the host's own import evidence holds.
func (h *remoteIssuer) serveBind(w http.ResponseWriter, r *http.Request, grant CallerGrant) {
	var binding TrustBinding
	if !decodeIssuerRequest(w, r, &binding) {
		return
	}
	if !h.admitted(r, grant, binding.TenantID, binding.DeploymentID, binding.OwnerRef) {
		http.Error(w, "issuer scope denied", http.StatusForbidden)
		return
	}
	if err := h.provider.verifyTrustImport(r.Context(), grant, binding); err != nil {
		http.Error(w, "authenticated host trust-import evidence required", http.StatusForbidden)
		return
	}
	respondIssuer(w, struct{}{}, h.issuer.RecordTrustBinding(r.Context(), binding))
}

// serveIssue issues a capability only against the binding this issuer's
// current key and trust bundle recorded.
func (h *remoteIssuer) serveIssue(w http.ResponseWriter, r *http.Request, grant CallerGrant, id uuid.UUID) {
	var request Request
	if !decodeIssuerRequest(w, r, &request) {
		return
	}
	if !h.admitted(r, grant, request.TenantID, request.DeploymentID, request.OwnerRef) || request.TTL < 0 || request.TTL > DefaultTTL {
		http.Error(w, "issuer scope denied", http.StatusForbidden)
		return
	}
	binding, err := h.issuer.TrustBindingFor(r.Context(), request.TenantID, request.DeploymentID)
	if err != nil {
		respondIssuer(w, nil, err)
		return
	}
	if binding.OwnerRef != request.OwnerRef || binding.StackID != request.StackID || binding.IssuerID != h.issuer.IssuerID() || binding.KeyID != h.issuer.KeyID() || binding.BundleSHA256 != h.issuer.TrustBundleSHA256() {
		http.Error(w, "issuer trust binding denied", http.StatusForbidden)
		return
	}
	capability, err := h.issuer.IssueBoundRequest(r.Context(), request, id)
	respondIssuer(w, capability, err)
}

// admitted reports whether the grant covers the named tenant, deployment and
// host Owner.
func (h *remoteIssuer) admitted(r *http.Request, grant CallerGrant, tenant, deployment, owner string) bool {
	if tenant != grant.TenantID || owner != "" && grant.OwnerRef != "" && owner != grant.OwnerRef {
		return false
	}
	if grant.DeploymentAdmission == "owned-records" {
		return h.provider.scopeDeployment(r.Context(), grant, tenant, deployment, grant.OwnerID) == nil
	}
	for _, allowed := range grant.DeploymentIDs {
		if allowed == deployment {
			return true
		}
	}
	return false
}

// decodeIssuerRequest reads exactly one closed JSON value and answers any
// other body.
func decodeIssuerRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(value) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "issuer request invalid", http.StatusBadRequest)
		return false
	}
	return true
}

func respondIssuer(w http.ResponseWriter, value any, err error) {
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, ErrTrustBindingMissing) {
			status = http.StatusNotFound
		}
		http.Error(w, "issuer operation denied", status)
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}
