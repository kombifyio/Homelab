package trust

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// One-click Home Node pairing (platform-cq9chd). The Windows Homelab client of a
// signed-in person mints the pairing token of its own WSL Home Node without
// the person copying one from "Add a device". Two bindings admit the mint:
//
//   - the person: the product session cookie pair of this origin (the session
//     the browser login and the device sign-in mint) and an active membership
//     of its tenant;
//   - the device: a DPoP proof of the device key, forwarded to the Gateway's
//     device sign-in route exactly as the device sign-in forwards it. Only a
//     Gateway answer for the same device record, for this program's client and
//     for the session's subject admits the mint.
//
// The token is minted through the same path as POST /api/v1/trust/pairing-tokens
// (no stack, install-command, local, ten minutes, single use) and leaves this
// process only in the 201 body. It is never logged.
const (
	// HomeNodePairingPath is the product (v2) route of the one-click pairing.
	HomeNodePairingPath = "/api/v2/home-node/pairing"

	homeNodePairingExpiryMinutes = 10
	homeNodeRequestLimit         = 1024
	homeNodeProofLimit           = 4096
	homeNodeTokenNamePrefix      = "Home Node · "
)

var homeNodeDeviceIDPattern = regexp.MustCompile(`^dvr_[0-9A-HJKMNP-TV-Z]{26}$`)

// HomeNodeSession is the verified person of one request.
type HomeNodeSession struct {
	Subject  string
	TenantID string
}

// HomeNodeDeviceAssertion is what the Gateway's 200 answer to a forwarded
// device proof check names: the device record, the client and the record's
// account.
type HomeNodeDeviceAssertion struct {
	DeviceID string
	ClientID string
	Subject  string
}

// DeviceGatewayRefusal is a Gateway answer other than 200 to a forwarded device
// proof. It is relayed unchanged (status, DPoP-Nonce, Retry-After, body), so
// the client runs the nonce, clock and class rules of the device sign-in.
type DeviceGatewayRefusal struct {
	Status     int
	DPoPNonce  string
	RetryAfter string
	Body       []byte
}

// Write relays the refusal.
func (r *DeviceGatewayRefusal) Write(w http.ResponseWriter) {
	if r.DPoPNonce != "" {
		w.Header().Set("DPoP-Nonce", r.DPoPNonce)
	}
	if r.RetryAfter != "" {
		w.Header().Set("Retry-After", r.RetryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.Status)
	_, _ = w.Write(r.Body)
}

// DeviceProofForwarder forwards one device proof to the Gateway as this
// program's server. A non-nil refusal is the Gateway's own answer; an error is
// a transport or answer fault (transient).
type DeviceProofForwarder interface {
	ForwardDeviceProof(ctx context.Context, deviceID, proof string) (HomeNodeDeviceAssertion, *DeviceGatewayRefusal, error)
}

// MembershipReader reads one membership of the control plane.
type MembershipReader interface {
	GetMembership(ctx context.Context, tenantID, userID string) (*controlplane.Membership, error)
}

// ActiveCloudMembership is the admission of the native browser login and the
// device sign-in: the identity is an active cloud member of its tenant.
// Absence is a definite refusal (false, nil); a store fault returns the error,
// so the caller answers transient instead of refusing.
func ActiveCloudMembership(ctx context.Context, store MembershipReader, tenantID, subject string) (bool, error) {
	if subject == "" || tenantID == "" || store == nil {
		return false, nil
	}
	m, err := store.GetMembership(ctx, tenantID, subject)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return m != nil && m.Status == "active" && m.TenantID == tenantID &&
		m.UserID == subject && m.ProviderKey == "cloud" && m.SubjectID == subject, nil
}

// HomeNodePairingConfig wires the one-click pairing route.
type HomeNodePairingConfig struct {
	// Origin is this product's public origin; a request naming another is refused.
	Origin string
	// ClientID is the Auth0 client the Gateway's assertion must be issued for.
	ClientID string
	// Session verifies the request's product session cookie pair.
	Session func(*http.Request) (HomeNodeSession, error)
	Gateway DeviceProofForwarder
	// Memberships reads the session's membership.
	Memberships MembershipReader
	// Stores returns the pairing-token stores at request time.
	Stores func() RouteStores
	// GuardBinaryPins resolves the verified HOMELAB_BINARY_SHA256 pin string
	// ("amd64=<sha256>,arm64=<sha256>") from the canonical signed-release
	// authority in package routes, avoiding a package cycle without duplicating
	// verification logic. When configured, minting fails closed if the signed
	// Guard release cannot be verified.
	GuardBinaryPins func() (string, error)
	// Log receives refusal codes only; nil uses slog.Default().
	Log *slog.Logger
}

type homeNodePairing struct {
	cfg HomeNodePairingConfig
	log *slog.Logger
}

// NewHomeNodePairingHandler returns the one-click pairing route, or nil when
// any binding it needs is missing (the route then does not exist).
func NewHomeNodePairingHandler(cfg HomeNodePairingConfig) http.Handler {
	if strings.TrimSpace(cfg.Origin) == "" || strings.TrimSpace(cfg.ClientID) == "" || cfg.Session == nil ||
		cfg.Gateway == nil || cfg.Memberships == nil || cfg.Stores == nil {
		return nil
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &homeNodePairing{cfg: cfg, log: log}
}

// homeNodeRefusal has the shape of the device sign-in's refusals (v2 §11), so
// the Windows client reads one shape from either route and from the Gateway.
type homeNodeRefusal struct {
	Error     string `json:"error"`
	Class     string `json:"class"`
	Retryable bool   `json:"retryable"`
	Ask       bool   `json:"ask"`
}

func writeHomeNodeRefusal(w http.ResponseWriter, status int, refusal homeNodeRefusal) {
	if refusal.Class == "transient" {
		w.Header().Set("Retry-After", "5")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(refusal)
}

// Every non-transient refusal is 4xx: the Windows client retries every 5xx.
var (
	homeNodeOriginRefused  = homeNodeRefusal{Error: "origin_refused", Class: "definite"}
	homeNodeJSONRequired   = homeNodeRefusal{Error: "json_required", Class: "configuration"}
	homeNodeSessionMissing = homeNodeRefusal{Error: "session_required", Class: "definite", Ask: true}
	homeNodeRequestInvalid = homeNodeRefusal{Error: "device_request_invalid", Class: "configuration"}
	homeNodeNotMember      = homeNodeRefusal{Error: "membership_required", Class: "definite"}
	homeNodeClientMismatch = homeNodeRefusal{Error: "device_client_mismatch", Class: "definite"}
	homeNodeOtherAccount   = homeNodeRefusal{Error: "device_account_mismatch", Class: "definite"}
	homeNodeUnavailable    = homeNodeRefusal{Error: "home_node_pairing_unavailable", Class: "transient", Retryable: true}
)

func (h *homeNodePairing) refuse(w http.ResponseWriter, status int, refusal homeNodeRefusal) {
	h.log.Warn("home_node_pairing_refused", "code", refusal.Error, "status", status)
	writeHomeNodeRefusal(w, status, refusal)
}

func (h *homeNodePairing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != h.cfg.Origin {
		h.refuse(w, http.StatusForbidden, homeNodeOriginRefused)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		h.refuse(w, http.StatusUnsupportedMediaType, homeNodeJSONRequired)
		return
	}
	// The person first: an anonymous caller never reaches the Gateway's nonce budget.
	session, err := h.cfg.Session(r)
	session.Subject, session.TenantID = strings.TrimSpace(session.Subject), strings.TrimSpace(session.TenantID)
	if err != nil || session.Subject == "" || session.TenantID == "" {
		h.refuse(w, http.StatusUnauthorized, homeNodeSessionMissing)
		return
	}
	var input struct {
		DeviceID string `json:"device_id"`
	}
	proofs := r.Header.Values("DPoP")
	if r.ContentLength > homeNodeRequestLimit ||
		json.NewDecoder(http.MaxBytesReader(w, r.Body, homeNodeRequestLimit)).Decode(&input) != nil ||
		!homeNodeDeviceIDPattern.MatchString(input.DeviceID) || len(proofs) != 1 {
		h.refuse(w, http.StatusBadRequest, homeNodeRequestInvalid)
		return
	}
	proof := strings.TrimSpace(proofs[0])
	if proof == "" || len(proof) > homeNodeProofLimit {
		h.refuse(w, http.StatusBadRequest, homeNodeRequestInvalid)
		return
	}
	active, err := ActiveCloudMembership(r.Context(), h.cfg.Memberships, session.TenantID, session.Subject)
	if err != nil {
		h.refuse(w, http.StatusServiceUnavailable, homeNodeUnavailable)
		return
	}
	if !active {
		h.refuse(w, http.StatusForbidden, homeNodeNotMember)
		return
	}

	// The device: the Gateway decides the proof; its refusal is relayed unchanged.
	assertion, refusal, err := h.cfg.Gateway.ForwardDeviceProof(r.Context(), input.DeviceID, proof)
	if err != nil {
		h.refuse(w, http.StatusServiceUnavailable, homeNodeUnavailable)
		return
	}
	if refusal != nil {
		h.log.Info("home_node_pairing_gateway_refused", "status", refusal.Status)
		refusal.Write(w)
		return
	}
	if assertion.DeviceID != input.DeviceID || assertion.ClientID != h.cfg.ClientID {
		h.refuse(w, http.StatusForbidden, homeNodeClientMismatch)
		return
	}
	// The answer comes over the authenticated service call; its subject is the
	// device record's account and must be the session's person.
	if subject := strings.TrimSpace(assertion.Subject); subject == "" || subject != session.Subject {
		h.refuse(w, http.StatusForbidden, homeNodeOtherAccount)
		return
	}

	stores := h.cfg.Stores()
	if stores.Workers == nil {
		h.refuse(w, http.StatusServiceUnavailable, homeNodeUnavailable)
		return
	}
	binaryPins := ""
	if h.cfg.GuardBinaryPins != nil {
		var pinErr error
		binaryPins, pinErr = h.cfg.GuardBinaryPins()
		binaryPins = strings.TrimSpace(binaryPins)
		if pinErr != nil || binaryPins == "" {
			h.refuse(w, http.StatusServiceUnavailable, homeNodeUnavailable)
			return
		}
	}
	expiry := homeNodePairingExpiryMinutes
	minted, err := MintStackPairingToken(r.Context(), stores, session.TenantID, session.Subject, nil, PairingTokenParams{
		Name:                   homeNodeTokenNamePrefix + input.DeviceID,
		ExpiryMinutes:          &expiry,
		ServerProvisioningMode: "install-command",
		EnvironmentClass:       "local",
	})
	if err != nil {
		h.refuse(w, http.StatusServiceUnavailable, homeNodeUnavailable)
		return
	}
	h.log.Info("home_node_pairing_minted", "token_id", minted.TokenID, "device_id", input.DeviceID)
	payload := map[string]any{
		"id":         minted.TokenID,
		"token":      minted.Token,
		"expires_at": minted.ExpiresAt,
	}
	if binaryPins != "" {
		payload["binary_pins"] = binaryPins
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(payload)
}
