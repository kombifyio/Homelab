package routes

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"golang.org/x/crypto/ssh"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/secrets"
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
	// maxAgentCommand bounds the command, maxServerAccessBody its JSON form.
	maxAgentCommand     = 4096
	maxServerAccessBody = 32 << 10
	// The two purposes of an agent's command; an empty one is diagnosis.
	agentPurposeDiagnose = "diagnose"
	agentPurposeRepair   = "repair"
	// agentPhaseStart opens a session: it writes the receipt and names the purpose.
	agentPhaseStart = "start"
	agentPhaseSign  = "sign"
	// agentPhaseResolve proves the target as a start does and writes no receipt:
	// the Gateway reads the agent's right on the CA it names before a session starts.
	agentPhaseResolve = "resolve"
	// agentCommandNotShowable is the reason of a command that carries a credential
	// as text, which its receipt would have to show.
	agentCommandNotShowable = "command_not_showable"
)

var (
	observeAgentPattern   = regexp.MustCompile(`^[A-Za-z0-9._:|@/-]{1,256}$`)
	observeOutcomePattern = regexp.MustCompile(`^(succeeded|refused|failed|timed_out)$`)
	observeReasonPattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,95}$`)
	observeItemPattern    = regexp.MustCompile(`^itm_[a-z2-7]{26}$`)
	observeVersionPattern = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	observeDigestPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// agentSSHProfile is one host profile an agent's SSH command runs under. The
// host proves each with its own control, principal and endpoint, so a server can
// offer diagnosis without repair.
type agentSSHProfile struct {
	purpose, name, login, prefix, control, unavailable string
	endpoint                                           func(*guardposture.Evidence) *guardposture.ObserveSSH
}

var (
	diagnoseProfile = agentSSHProfile{
		purpose: agentPurposeDiagnose, name: "stackkit.observe/v1", login: "stackkit-observe", prefix: "observe-",
		control: "ssh.observe_isolation", unavailable: "observe_evidence_unavailable",
		endpoint: func(e *guardposture.Evidence) *guardposture.ObserveSSH { return e.ObserveSSH },
	}
	repairProfile = agentSSHProfile{
		purpose: agentPurposeRepair, name: "stackkit.operate/v1", login: "stackkit-operate", prefix: "operate-",
		control: "ssh.operate_fence", unavailable: "operate_evidence_unavailable",
		endpoint: func(e *guardposture.Evidence) *guardposture.ObserveSSH { return e.OperateSSH },
	}
	agentSSHProfiles = []agentSSHProfile{diagnoseProfile, repairProfile}
)

// principal is the certificate principal of this profile on one generation of
// one server. The host accepts exactly this name.
func (p agentSSHProfile) principal(tenantID, serverID string, generation int64) string {
	bound, _ := json.Marshal([]string{p.name, tenantID, serverID, strconv.FormatInt(generation, 10)})
	digest := sha256.Sum256(bound)
	return p.prefix + hex.EncodeToString(digest[:])
}

// agentLogins are the principals the owner's SSH CA trust gives the two agent
// logins of a managed cloud server. Any other server gets none.
func agentLogins(server controlplane.ServerRuntime) map[string][]string {
	if strings.TrimSpace(server.LeaseID) == "" || server.Generation < 1 || server.RuntimeTarget.EnvironmentClass != serverregistry.EnvironmentCloud {
		return nil
	}
	logins := map[string][]string{}
	for _, profile := range agentSSHProfiles {
		logins[profile.login] = []string{profile.principal(strings.TrimSpace(server.TenantID), server.ID, server.Generation)}
	}
	return logins
}

// ServerAccessTuple is exactly what an off-host observe shell needs to dial one
// server and nothing else: no credential, no private or provider metadata, no
// user identity beyond the target host, and no addresses other than the checked
// one. ServerGeneration binds the tuple to the canonical server aggregate, so a
// consumer can refuse a tuple read before the server it names was re-created.
// The observe_* names are the wire names of both profiles.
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
	// CommandSHA256 is the digest in the receipt; only the sign phase answers it.
	CommandSHA256 string `json:"command_sha256,omitempty"`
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
	servicecall.RequireBoundServiceAuth(servicecall.BoundRequestConfig{Config: cfg, RequiredScope: ServerAccessGatewayScope, MaxBodyBytes: maxServerAccessBody})(http.HandlerFunc(h.serveGatewayAccess)).ServeHTTP(e.Response, e.Request)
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
		Command            string `json:"command"`
		Purpose            string `json:"purpose"`
		Outcome            string `json:"outcome"`
		ReasonCode         string `json:"reason_code"`
		ExitCode           *int   `json:"exit_code"`
		Truncated          *bool  `json:"truncated"`
		SigningOperationID string `json:"signing_operation_id"`
		CertificateSerial  string `json:"certificate_serial"`
	}
	decoder := json.NewDecoder(io.LimitReader(request.Body, maxServerAccessBody+1))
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
	evidence, now := posture.Security.Evidence, h.now().UTC()
	resolve := func(profile agentSSHProfile) (ServerAccessTuple, bool) {
		return agentAccessTuple(profile, *server, tenant, access, address, evidence, now)
	}
	var tuple ServerAccessTuple
	if body.Phase == agentPhaseStart || body.Phase == agentPhaseResolve {
		index := slices.IndexFunc(agentSSHProfiles, func(p agentSSHProfile) bool { return p.purpose == cmp.Or(body.Purpose, agentPurposeDiagnose) })
		if index < 0 {
			writeServerAccessRefusal(w, http.StatusBadRequest, "invalid_request")
			return
		}
		var proven bool
		if tuple, proven = resolve(agentSSHProfiles[index]); !proven {
			writeServerAccessRefusal(w, http.StatusConflict, agentSSHProfiles[index].unavailable)
			return
		}
	} else {
		// The digest binds the principal, so it names the profile the session
		// started with; no later phase can choose another.
		matched := false
		for _, profile := range agentSSHProfiles {
			if candidate, proven := resolve(profile); proven && candidate.TargetDigest == body.TargetDigest {
				tuple, matched = candidate, true
			}
		}
		if !matched {
			writeServerAccessRefusal(w, http.StatusConflict, "target_generation_changed")
			return
		}
	}
	// A repair is a change an agent starts, so the owner's switch for them holds
	// here too, at every step up to the dial; looking at the server goes on.
	if tuple.Login == stackkitcommand.RepairLogin {
		if enabled, stateErr := agentActionsEnabled(*server); stateErr != nil {
			writeServerAccessRefusal(w, http.StatusServiceUnavailable, agentActionsReasonStateUnavailable)
			return
		} else if !enabled {
			writeServerAccessRefusal(w, http.StatusConflict, agentActionsReasonDisabled)
			return
		}
	}
	operationID := body.OperationID
	if body.Phase == agentPhaseResolve {
		if operationID != "" || body.Command != "" || body.CommandSHA256 != "" {
			writeServerAccessRefusal(w, http.StatusBadRequest, "invalid_request")
			return
		}
		writeServerAccessTuple(w, tuple)
		return
	}
	details := map[string]any{}
	if body.Phase == agentPhaseStart {
		if operationID != "" || !validAgentCommandReceipt(body.Command, body.CommandSHA256) {
			writeServerAccessRefusal(w, http.StatusBadRequest, "invalid_request")
			return
		}
		// The receipt shows the command exactly as it runs, so one that carries a
		// credential as text does not start.
		shown, refused := secrets.ReceiptCommand(body.Command)
		if refused != nil {
			writeServerAccessRefusal(w, http.StatusConflict, agentCommandNotShowable)
			return
		}
		operationID = uuid.NewString()
		details = map[string]any{"profile": tuple.ObserveProfile, "principal": tuple.ObservePrincipal, workerInventoryHostKey: tuple.Host, "port": tuple.Port, "host_key_fingerprint": tuple.HostKeyFingerprint, "server_generation": tuple.ServerGeneration, "command_sha256": body.CommandSHA256, "purpose": cmp.Or(body.Purpose, agentPurposeDiagnose), "resolved_address": tuple.ResolvedAddress, "ca_item_id": tuple.CAItemID, "ca_item_version": tuple.CAItemVersion}
		details["command"] = shown
	}
	if body.Phase == "signed" {
		details = map[string]any{"signing_operation_id": body.SigningOperationID, "certificate_serial": body.CertificateSerial}
	}
	receipt, err := receipts.ObserveSession(request.Context(), controlplane.ObserveSessionRequest{TenantID: tenant, ServerID: server.ID, StackID: server.StackID, Owner: owner, Agent: body.Agent, OperationID: operationID, Phase: body.Phase, TargetDigest: tuple.TargetDigest, Details: details})
	if err != nil {
		writeServerAccessRefusal(w, http.StatusConflict, "observe_session_refused")
		return
	}
	if body.Phase == agentPhaseSign {
		// The signer binds the certificate to what this receipt recorded, never to
		// a digest its caller names.
		digest, _ := receipt["command_sha256"].(string)
		if !observeDigestPattern.MatchString(digest) {
			writeServerAccessRefusal(w, http.StatusServiceUnavailable, "receipt_unavailable")
			return
		}
		tuple.CommandSHA256 = digest
	}
	tuple.OperationID = operationID
	writeServerAccessTuple(w, tuple)
}

func writeServerAccessTuple(w http.ResponseWriter, tuple ServerAccessTuple) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tuple)
}

// agentAccessTuple is the target of one profile, or false when the signed host
// evidence does not prove exactly this profile for exactly this server.
func agentAccessTuple(profile agentSSHProfile, server controlplane.ServerRuntime, tenant string, access serverAccessResponse, address netip.Addr, evidence *guardposture.Evidence, now time.Time) (ServerAccessTuple, bool) {
	endpoint := profile.endpoint(evidence)
	if endpoint == nil || evidence.ObservedAt.After(now) || !now.Before(evidence.ExpiresAt) || endpoint.Profile != profile.name || endpoint.ConfiguredPort != access.Port {
		return ServerAccessTuple{}, false
	}
	for _, id := range []string{"ssh.user_ca_trust", profile.control} {
		if !slices.ContainsFunc(evidence.Controls, func(c guardposture.Control) bool {
			return c.ID == id && c.State == guardposture.StateCompliant && c.Exception == nil
		}) {
			return ServerAccessTuple{}, false
		}
	}
	principal := profile.principal(tenant, server.ID, server.Generation)
	if !pinnedAgentHostKey(endpoint.HostPublicKey, endpoint.HostKeyFingerprint) || endpoint.HostKeyFingerprint != access.HostKeyFingerprint ||
		endpoint.Principal != principal || !observeItemPattern.MatchString(endpoint.CAItemID) || !observeVersionPattern.MatchString(endpoint.CAItemVersion) {
		return ServerAccessTuple{}, false
	}
	tuple := ServerAccessTuple{TenantID: tenant, ServerID: server.ID, Host: access.Host, Port: access.Port, HostKeyFingerprint: endpoint.HostKeyFingerprint, ServerGeneration: server.Generation, ResolvedAddress: address.String(), Reachability: "remote_ssh", Login: profile.login, HostPublicKey: endpoint.HostPublicKey, ObserveProfile: endpoint.Profile, ObservePrincipal: principal, ObservedAt: evidence.ObservedAt.UTC(), ExpiresAt: evidence.ExpiresAt.UTC(), CAItemID: endpoint.CAItemID, CAItemVersion: endpoint.CAItemVersion}
	// Freshness timestamps are rechecked, but routine observations of the same
	// installed grant do not change the inventory identity being signed.
	binding, _ := json.Marshal([]any{tenant, server.ID, server.Generation, tuple.Host, tuple.Port, tuple.ResolvedAddress, tuple.HostPublicKey, principal, tuple.CAItemID, tuple.CAItemVersion})
	digest := sha256.Sum256(binding)
	tuple.TargetDigest = hex.EncodeToString(digest[:])
	return tuple, true
}

// pinnedAgentHostKey reports one raw Ed25519 key line that the fingerprint names.
func pinnedAgentHostKey(line, fingerprint string) bool {
	key, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	return err == nil && len(options) == 0 && comment == "" && len(rest) == 0 && key.Type() == ssh.KeyAlgoED25519 && ssh.FingerprintSHA256(key) == fingerprint
}

// validAgentCommandReceipt admits a command only when it is what the digest
// names. A digest alone starts nothing, because its receipt would show nothing.
func validAgentCommandReceipt(command, digest string) bool {
	sum := sha256.Sum256([]byte(command))
	return strings.TrimSpace(command) != "" && len(command) <= maxAgentCommand && !strings.ContainsRune(command, 0) && hex.EncodeToString(sum[:]) == digest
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
