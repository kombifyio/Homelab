package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"golang.org/x/crypto/ssh"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

const (
	// ServerAccessGatewayPath is the private, inventory-bound SSH target read.
	// The Gateway resolves the tuple from the person's inventory here instead
	// of taking a host, port or host key from a model.
	ServerAccessGatewayPath = "/api/v1/internal/servers/{serverId}/access"
	// ServerAccessGatewayScope is the one scope this route admits.
	ServerAccessGatewayScope = "servers:access:read"
	// serverAccessLookupLimit bounds the name resolution so a slow or hostile
	// answer cannot hold the request open.
	serverAccessLookupLimit = 5 * time.Second
)

var (
	observeAgentPattern   = regexp.MustCompile(`^[A-Za-z0-9._:|@/-]{1,256}$`)
	observeOutcomePattern = regexp.MustCompile(`^(succeeded|refused|failed|timed_out)$`)
	observeReasonPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,95}$`)
	observeItemPattern    = regexp.MustCompile(`^itm_[a-z2-7]{26}$`)
	observeVersionPattern = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	observeDigestPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// ServerAccessTuple is exactly what an off-host observe shell needs to dial one
// server and nothing else: no credential, no private or provider metadata, no
// user identity beyond the target host, and no addresses other than the checked
// one. ServerGeneration binds the tuple to the canonical server aggregate, so a
// consumer can refuse a tuple read before the server it names was re-created.
type ServerAccessTuple struct {
	TenantID           string    `json:"tenant_id"`
	Reachability       string    `json:"reachability"`
	Login              string    `json:"login"`
	HostPublicKey      string    `json:"host_public_key"`
	ObserveProfile     string    `json:"observe_profile"`
	ObservePrincipal   string    `json:"observe_principal"`
	ObservedAt         time.Time `json:"observed_at"`
	ExpiresAt          time.Time `json:"expires_at"`
	CAItemID           string    `json:"ca_item_id"`
	CAItemVersion      string    `json:"ca_item_version"`
	TargetDigest       string    `json:"target_digest"`
	OperationID        string    `json:"operation_id"`
	ServerID           string    `json:"server_id"`
	Host               string    `json:"host"`
	Port               int       `json:"port"`
	HostKeyFingerprint string    `json:"host_key_fingerprint"`
	ServerGeneration   int64     `json:"server_generation"`
	ResolvedAddress    string    `json:"resolved_address"`
}

// serverAccessRefusal is the only shape a refused tuple takes: a stable reason
// code, never the address, the row or the custody detail that produced it.
type serverAccessRefusal struct {
	Reason string `json:"reason"`
}

// registerGatewayAccessRoute exposes the SSH target tuple to the Gateway's
// independently authenticated, request-bound service identity. Only the
// Gateway is admitted, and the route is refused entirely when the stores it
// resolves from are absent.
func (h *serverTerminalHandlers) registerGatewayAccessRoute(r *httpx.Router) {
	if h == nil || h.servers == nil || h.targets == nil {
		return
	}
	r.POST(ServerAccessGatewayPath, h.gatewayAccess)
}

func (h *serverTerminalHandlers) gatewayAccess(e *httpx.Event) error {
	cfg, err := serviceauth.Apply(servicecall.Config{ServiceName: "homelab", Enabled: true, RequireEd25519: true, AllowedCallers: []string{"gateway"}})
	if err != nil || h == nil || h.servers == nil || h.targets == nil {
		http.Error(e.Response, "authority unavailable", http.StatusServiceUnavailable)
		return nil
	}
	cfg.Secret, cfg.SecretNext = "", ""
	servicecall.RequireBoundServiceAuth(servicecall.BoundRequestConfig{Config: cfg, RequiredScope: ServerAccessGatewayScope, MaxBodyBytes: 4096})(http.HandlerFunc(h.serveGatewayAccess)).ServeHTTP(e.Response, e.Request)
	return nil
}

func (h *serverTerminalHandlers) serveGatewayAccess(w http.ResponseWriter, request *http.Request) {
	caller := servicecall.FromContext(request.Context())
	if caller == nil || caller.Service != "gateway" || caller.ExpiresAt.Sub(caller.IssuedAt) <= 0 || caller.ExpiresAt.Sub(caller.IssuedAt) > time.Minute {
		writeServerAccessRefusal(w, http.StatusForbidden, "identity_denied")
		return
	}
	var body struct {
		OwnerSubject       string `json:"ownerSubject"`
		TenantID           string `json:"tenantId"`
		ServerID           string `json:"serverId"`
		Agent              string `json:"agent"`
		Phase              string `json:"phase"`
		OperationID        string `json:"operation_id"`
		TargetDigest       string `json:"target_digest"`
		CommandSHA256      string `json:"command_sha256"`
		Outcome            string `json:"outcome"`
		ReasonCode         string `json:"reason_code"`
		ExitCode           *int   `json:"exit_code"`
		Truncated          *bool  `json:"truncated"`
		SigningOperationID string `json:"signing_operation_id"`
		CertificateSerial  string `json:"certificate_serial"`
	}
	decoder := json.NewDecoder(io.LimitReader(request.Body, 4097))
	decoder.DisallowUnknownFields()
	pathServerID := strings.TrimSpace(request.PathValue("serverId"))
	// The path and the body must name one server: a request that says two
	// things is refused before any row is read.
	if decoder.Decode(&body) != nil || decoder.Decode(&struct{}{}) != io.EOF ||
		!validServerAccessSubject(body.OwnerSubject) || !validServerAccessToken(body.TenantID, 256) ||
		!validServerAccessToken(body.ServerID, 192) || pathServerID == "" || body.ServerID != pathServerID {
		writeServerAccessRefusal(w, http.StatusBadRequest, "invalid_request")
		return
	}
	owner, tenant := body.OwnerSubject, body.TenantID
	if !observeAgentPattern.MatchString(body.Agent) {
		writeServerAccessRefusal(w, http.StatusBadRequest, "invalid_request")
		return
	}
	receipts, ok := h.jobs.(controlplane.ObserveSessionStore)
	if !ok {
		writeServerAccessRefusal(w, http.StatusServiceUnavailable, "receipt_unavailable")
		return
	}
	if body.Phase == "finish" {
		if !observeOutcomePattern.MatchString(body.Outcome) || !observeReasonPattern.MatchString(body.ReasonCode) {
			writeServerAccessRefusal(w, http.StatusBadRequest, "invalid_request")
			return
		}
		details := map[string]any{"outcome": body.Outcome, "reason_code": body.ReasonCode}
		if body.ExitCode != nil {
			details["exit_code"] = *body.ExitCode
		}
		if body.Truncated != nil {
			details["truncated"] = *body.Truncated
		}
		receipt, err := receipts.ObserveSession(request.Context(), controlplane.ObserveSessionRequest{TenantID: tenant, ServerID: body.ServerID, Owner: owner, Agent: body.Agent, OperationID: body.OperationID, Phase: "finish", Details: details})
		if errors.Is(err, controlplane.ErrNotFound) {
			writeServerAccessRefusal(w, http.StatusNotFound, "receipt_not_found")
			return
		}
		if errors.Is(err, controlplane.ErrConflict) {
			writeServerAccessRefusal(w, http.StatusConflict, "observe_session_refused")
			return
		}
		if err != nil {
			writeServerAccessRefusal(w, http.StatusServiceUnavailable, "receipt_unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"receipt": receipt})
		return
	}
	server, err := h.servers.GetServerRuntime(request.Context(), tenant, pathServerID)
	// The row and its ownership are one answer: a caller that names another
	// owner's server, or a server of another tenant, learns only that this
	// route has nothing for it.
	if errors.Is(err, controlplane.ErrNotFound) ||
		(err == nil && (server == nil || server.DecommissionedAt != nil || server.Generation < 1 || strings.TrimSpace(server.TenantID) != tenant || !serverRuntimeOwnedBy(*server, owner))) {
		writeServerAccessRefusal(w, http.StatusNotFound, "server_not_found")
		return
	}
	if err != nil {
		writeServerAccessRefusal(w, http.StatusServiceUnavailable, "server_inventory_unavailable")
		return
	}
	// The Gateway observe route only serves managed remote SSH targets (never
	// Guard-relayed local/BYO servers without a managed SSH lease).
	if strings.TrimSpace(server.LeaseID) == "" {
		writeServerAccessRefusal(w, http.StatusConflict, "managed_access_unavailable")
		return
	}
	// The owner route's own resolution and its fail-closed reasons, reused as
	// they are: connection freshness, the managed lease, the shell identity,
	// a confirmed host key and SSH custody all refuse here identically.
	// The owner's browser terminal switch is not part of it: it governs the
	// browser terminals only (design 6.9).
	var access serverAccessResponse
	if reason := h.resolveManagedSSH(request.Context(), *server, owner, &access); reason != "" {
		writeServerAccessRefusal(w, http.StatusConflict, serverAccessReason(reason))
		return
	}
	if access.Port < 1 || access.Port > 65535 || strings.TrimSpace(access.HostKeyFingerprint) == "" {
		writeServerAccessRefusal(w, http.StatusConflict, "invalid_target")
		return
	}
	address, err := h.resolveServerAddress(request.Context(), access.Host)
	if err != nil {
		// Only the class of refusal is reported: the address itself is the
		// LAN or host fact an off-host caller must not be told.
		writeServerAccessRefusal(w, http.StatusConflict, "resolved_address_not_public")
		return
	}

	// Cloud placement is an affirmative inventory classification. Local and
	// unclassified rows never become remote merely because DNS has a public answer.
	if server.RuntimeTarget.EnvironmentClass != serverregistry.EnvironmentCloud || h.posture == nil {
		writeServerAccessRefusal(w, http.StatusConflict, "target_not_remote_ssh")
		return
	}
	if server.StackID == "" {
		writeServerAccessRefusal(w, http.StatusServiceUnavailable, "receipt_unavailable")
		return
	}
	posture, err := h.posture.Posture(request.Context(), tenant, server.WorkerID)
	if err != nil || posture == nil || !posture.GuardSigned || posture.ServerID != server.ID || posture.OwnerSubjectID != owner || posture.Security.Evidence == nil {
		writeServerAccessRefusal(w, http.StatusConflict, "observe_evidence_unavailable")
		return
	}
	evidence := posture.Security.Evidence
	now := h.now().UTC()
	endpoint := evidence.ObserveSSH
	if endpoint == nil || evidence.ObservedAt.After(now) || !now.Before(evidence.ExpiresAt) || endpoint.Profile != "stackkit.observe/v1" || endpoint.ConfiguredPort != access.Port {
		writeServerAccessRefusal(w, http.StatusConflict, "observe_evidence_unavailable")
		return
	}
	for _, id := range []string{"ssh.user_ca_trust", "ssh.observe_isolation"} {
		compliant := false
		for _, c := range evidence.Controls {
			if c.ID == id && c.State == "compliant" && c.Exception == nil {
				compliant = true
			}
		}
		if !compliant {
			writeServerAccessRefusal(w, http.StatusConflict, "observe_evidence_unavailable")
			return
		}
	}
	principalBytes, _ := json.Marshal([]string{"stackkit.observe/v1", tenant, server.ID, fmt.Sprint(server.Generation)})
	principalHash := sha256.Sum256(principalBytes)
	principal := "observe-" + hex.EncodeToString(principalHash[:])
	key, comment, opts, rest, keyErr := ssh.ParseAuthorizedKey([]byte(endpoint.HostPublicKey))
	if keyErr != nil || len(opts) > 0 || comment != "" || len(rest) > 0 || key.Type() != ssh.KeyAlgoED25519 || ssh.FingerprintSHA256(key) != endpoint.HostKeyFingerprint || endpoint.HostKeyFingerprint != access.HostKeyFingerprint || endpoint.Principal != principal || !observeItemPattern.MatchString(endpoint.CAItemID) || !observeVersionPattern.MatchString(endpoint.CAItemVersion) {
		writeServerAccessRefusal(w, http.StatusConflict, "observe_evidence_unavailable")
		return
	}
	tuple := ServerAccessTuple{TenantID: tenant, ServerID: server.ID, Host: access.Host, Port: access.Port, HostKeyFingerprint: endpoint.HostKeyFingerprint, ServerGeneration: server.Generation, ResolvedAddress: address.String(), Reachability: "remote_ssh", Login: "stackkit-observe", HostPublicKey: endpoint.HostPublicKey, ObserveProfile: endpoint.Profile, ObservePrincipal: principal, ObservedAt: evidence.ObservedAt.UTC(), ExpiresAt: evidence.ExpiresAt.UTC(), CAItemID: endpoint.CAItemID, CAItemVersion: endpoint.CAItemVersion}
	// Freshness timestamps are rechecked, but routine observations of the same
	// installed grant do not change the inventory identity being signed.
	binding, _ := json.Marshal([]any{tenant, server.ID, server.Generation, tuple.Host, tuple.Port, tuple.ResolvedAddress, tuple.HostPublicKey, principal, tuple.CAItemID, tuple.CAItemVersion})
	digest := sha256.Sum256(binding)
	tuple.TargetDigest = hex.EncodeToString(digest[:])
	operationID := body.OperationID
	if body.Phase == "start" {
		if !observeDigestPattern.MatchString(body.CommandSHA256) || operationID != "" {
			writeServerAccessRefusal(w, http.StatusBadRequest, "invalid_request")
			return
		}
		operationID = uuid.NewString()
	} else if body.TargetDigest != tuple.TargetDigest {
		writeServerAccessRefusal(w, http.StatusConflict, "target_generation_changed")
		return
	}
	details := map[string]any{}
	if body.Phase == "start" {
		details = map[string]any{"profile": tuple.ObserveProfile, "principal": principal, "host": tuple.Host, "port": tuple.Port, "host_key_fingerprint": tuple.HostKeyFingerprint, "server_generation": tuple.ServerGeneration, "command_sha256": body.CommandSHA256, "resolved_address": tuple.ResolvedAddress, "ca_item_id": tuple.CAItemID, "ca_item_version": tuple.CAItemVersion}
	}
	if body.Phase == "signed" {
		details = map[string]any{"signing_operation_id": body.SigningOperationID, "certificate_serial": body.CertificateSerial}
	}
	if _, err := receipts.ObserveSession(request.Context(), controlplane.ObserveSessionRequest{TenantID: tenant, ServerID: server.ID, StackID: server.StackID, Owner: owner, Agent: body.Agent, OperationID: operationID, Phase: body.Phase, TargetDigest: tuple.TargetDigest, Details: details}); err != nil {
		writeServerAccessRefusal(w, http.StatusConflict, "observe_session_refused")
		return
	}
	tuple.OperationID = operationID
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tuple)
}

// resolveServerAddress resolves the host the inventory produced and returns the
// one address a consumer may dial: the first publicly routable answer,
// preferring IPv4. A name that answers only with a private, loopback,
// link-local, carrier-grade NAT, documentation or otherwise non-public address —
// the metadata service, the LAN, the host itself — returns an error, so the
// route fails closed rather than handing out a target that works only from
// inside the network.
func (h *serverTerminalHandlers) resolveServerAddress(ctx context.Context, host string) (netip.Addr, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return netip.Addr{}, errors.New("target host missing")
	}
	if literal, err := netip.ParseAddr(host); err == nil {
		if !publicServerAddress(literal) {
			return netip.Addr{}, errors.New("resolved address is not public")
		}
		return literal, nil
	}
	lookup := h.resolveHost
	if lookup == nil {
		lookup = lookupServerAddresses
	}
	lookupCtx, cancel := context.WithTimeout(ctx, serverAccessLookupLimit)
	defer cancel()
	addresses, err := lookup(lookupCtx, host)
	if err != nil {
		return netip.Addr{}, err
	}
	// Every answer counts, the same rule the consuming tool applies: a name that still answers with a private,
	// loopback, link-local or mapped address keeps a path to it, so one such answer refuses the whole target.
	var chosen netip.Addr
	for _, address := range addresses {
		if !publicServerAddress(address) {
			return netip.Addr{}, errors.New("resolved address is not public")
		}
		// Prefer IPv4 so a dual-stack name dials the address a consumer can most often reach.
		if address.Is4() && (!chosen.IsValid() || !chosen.Is4()) {
			chosen = address
		}
		if !chosen.IsValid() {
			chosen = address
		}
	}
	if !chosen.IsValid() {
		return netip.Addr{}, errors.New("resolved address is not public")
	}
	return chosen, nil
}

func lookupServerAddresses(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// nonPublicServerPrefixes are the IANA special-purpose blocks the standard
// library predicates report as global unicast but that are not an address an
// off-host consumer can dial: this-network, carrier-grade NAT, the IETF
// protocol and documentation assignments, benchmarking, the reserved class E
// range, the IPv6 NAT64, benchmarking, documentation and SRv6 ranges, the
// deprecated site-local block and the IPv4-compatible ::/96 form.
var nonPublicServerPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("fec0::/10"),
}

// publicServerAddress is the one admission rule of a dialable tuple: a valid
// address that is publicly routable and in none of the non-public blocks. An
// IPv4-mapped IPv6 answer is refused, because the consumer would dial the
// mapped form of an address this rule never classified.
func publicServerAddress(address netip.Addr) bool {
	if !address.IsValid() || address.Is4In6() || !address.IsGlobalUnicast() ||
		address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() ||
		address.IsLinkLocalMulticast() || address.IsMulticast() || address.IsUnspecified() {
		return false
	}
	for _, prefix := range nonPublicServerPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

func writeServerAccessRefusal(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(serverAccessRefusal{Reason: reason})
}

func serverAccessReason(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return "access_unavailable"
	}
	return reason
}

func validServerAccessSubject(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && len(value) <= 256
}

func validServerAccessToken(value string, limit int) bool {
	return value != "" && strings.TrimSpace(value) == value && len(value) <= limit
}
