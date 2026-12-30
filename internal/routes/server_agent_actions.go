package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/apisurface"
	"github.com/kombifyio/homelab/internal/gocommon/apisurface/mcpbind"
	"github.com/kombifyio/homelab/internal/gocommon/mcporiginauth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kombifyio/homelab/internal/preenrollment"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/ril/actions"
)

// agentActionsMetadataKey holds the owner's per-server switch for changes that
// agents start, in the server runtime metadata. Absent or "on" admits them,
// "off" refuses them, and any other stored value counts as unreadable. A Guard
// cannot write it: the key is outside its observation authority.
const (
	agentActionsMetadataKey = "agent_actions"
	agentActionsOff         = "off"
	agentActionsOn          = "on"
)

// Closed reasons of the switch.
const (
	agentActionsReasonDisabled         = "agent_actions_disabled"
	agentActionsReasonStateUnavailable = "agent_actions_state_unavailable"
	agentActionsReasonNotSaved         = "agent_actions_not_saved"
)

// agentActionsBodyLimit bounds the request body the gate reads to find the
// server a change names. A longer body cannot be attributed and is refused
// while a server of the tenant is off.
const agentActionsBodyLimit = 4 << 20

// agentChangeScope says how the gate attributes one mutating operation.
type agentChangeScope int

const (
	// agentChangeReferenced: the operation names its server, stack, lease,
	// worker, service or action card. While a server is off, each of them must
	// resolve to a server that is on, and naming none is refused. This is the
	// default, so a new operation is never missed.
	agentChangeReferenced agentChangeScope = iota
	// agentChangeNoServer: records of the account, checks and previews, and
	// the Guard's own protocol. Nothing changes on a server.
	agentChangeNoServer
	// agentChangeOptionalTarget: setup and plan checks may have no target yet.
	// Any server or stack they do name must still resolve as above.
	agentChangeOptionalTarget
	// agentChangeUnattributed: reaches a server the request does not name (all
	// servers, a binding, the other end of a move); refused while any is off.
	agentChangeUnattributed
)

var agentChangeScopes = func() map[string]agentChangeScope {
	scopes := map[string]agentChangeScope{}
	for scope, operations := range map[agentChangeScope][]string{
		agentChangeNoServer: {
			"detectAddons", "claimBreakGlassAccount", "deleteCloudLink", "startCloudLink", "localAuthLogin", "verifyPortalSSO", "setupLocalAuth",
			"updateStackIdentity", "updateStackIdentityConditional", "syncStackIdentity", "enrichCatalogEntry",
			"issueClientPairingEnvelope", "redeemClientPairingEnvelope", "createV2HomeNodePairing", "discardCreationDraft", "putCreationDraft",
			"probeDeviceReadiness", "clearDiscoveryCache", "probeDevice", "startScan", "cancelScan", "enrichScan", "testSSH", "testWizardRemoteSsh",
			// Sends a Wallet token to the address it names, so the contract
			// declares it a write; it reads that instance and changes no server.
			"probeHomeAssistantService",
			"deleteDriftResult", "recordFailureOutcome", "renameHomelab", "markAllNotificationsRead", "dismissNotification", "markNotificationRead",
			"updateNotificationPreferences", "applyOnboardingAction", "resetOnboarding", "putOperatorSelfDisclosure",
			// A provider-native managed workload runs on no server.
			"executeIONOSManagedWorkloadCommand",
			"validateImport", "deletePairingToken", "createInstallCommand", "connectWizardRemoteServer", "validateTunnelUrl",
			"analyzeSpec", "generateIaC", "generateIaCDirect", "previewIaC", "rejectLayoutRecommendation", "snoozeLayoutRecommendation", "recommendLayout",
			"previewLayoutBlueprint", "forkLayoutBlueprint",
			"runPipeline", "previewPipeline", "validatePipeline", "unifySpec", "validateSpec",
			"createWalletItem", "deleteWalletItem", "updateWalletItem", "createWalletReauthProof", "revealWalletItem", "dismissWizardRun",
			// Guard protocol: a server reports and proves itself.
			"registerWorker", "verifyWorkerTenantHandoff", "heartbeatWorker", "bindWorkerIdentityKey", "rotateWorkerIdentityKey",
			"exchangeWorkerIdentityToken", "ingestWorkerInventory", "touchWorkerInventory", "reportWorkerPosture", "exchangeWorkerReach",
			"ingestWorkerTelemetry", "connectRILServer", "rotateRILServerCredential",
		},
		agentChangeOptionalTarget: {
			"prepareDeviceReadiness", "createStack", "importStack", "createWizardRun", "createHostPairing",
			// Both validate a supplied plan without deploying or removing a
			// container. A supplied stack_id still goes through the switch.
			"verifyMcpBundleActivation", "startMcpBundleTeardown",
		},
		agentChangeUnattributed: {
			"setSecurityUpdatePolicy", "installDependencies", "startTunnel", "stopTunnel", "resetSystemAccount",
			"backupHomeAssistantInstance", "restoreHomeAssistantInstance", "updateHomeAssistantInstance",
			// Their handlers admit only the owner's own sign-in in any case.
			"approveHomeAssistantBackup", "withdrawHomeAssistantBackupApproval", "downloadHomeAssistantBackup",
			"startHomeAssistantMigration", "confirmHomeAssistantMigration", "rollbackHomeAssistantMigration",
			"abortWorkloadRelocation", "resolveWorkloadRelocation", "unwindWorkloadRelocation",
		},
	} {
		for _, operation := range operations {
			scopes[operation] = scope
		}
	}
	return scopes
}()

// agentChangeReferences are the arguments that name a server directly or
// through its home, lease or Guard.
var agentChangeReferences = map[string]bool{
	"server_id": true, "lease_id": true, "stack_id": true, "worker_id": true, "agent_id": true,
	"source_agent_id": true, "destination_agent_id": true, "destination_stack_id": true,
}

// AgentActionCardReader resolves the server of an action card.
type AgentActionCardReader interface {
	Get(ctx context.Context, tenantID, ownerID, cardID string) (*actions.GovernedCard, error)
}

// AgentActionGate refuses the changes an agent starts on a server whose owner
// turned them off, before a handler runs and so before anything is dispatched.
// REST requests pass it as the last global middleware, MCP tool calls around
// their operation handler, because those never pass the router; both take the
// same decision. A gate without stores can read no switch and refuses.
type AgentActionGate struct {
	servers    controlplane.ServerRuntimeStore
	services   controlplane.ServiceRuntimeStore
	cards      AgentActionCardReader
	operations map[string]*apisurface.Operation
}

// NewAgentActionGate builds the gate over the canonical stores.
func NewAgentActionGate(servers controlplane.ServerRuntimeStore, services controlplane.ServiceRuntimeStore, cards AgentActionCardReader) (*AgentActionGate, error) {
	contract, err := inventoryMCPSurface()
	if err != nil {
		return nil, fmt.Errorf("agent action gate: %w", err)
	}
	gate := &AgentActionGate{servers: servers, services: services, cards: cards, operations: map[string]*apisurface.Operation{}}
	for i := range contract.Operations {
		op := &contract.Operations[i]
		gate.operations[op.Method+" "+agentActionPathShape(op.Path)] = op
	}
	return gate, nil
}

func agentActionPathShape(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		if strings.HasPrefix(segment, "{") {
			segments[i] = "{}"
		}
	}
	return strings.Join(segments, "/")
}

// agentOriginated reports a request that is not the person's own: every MCP
// call, and everything the Gateway signed for anything but the person's own
// sign-in (an agent, an on-behalf-of exchange, a machine, a tool or API key).
// A request that passed no Gateway is the person's on their own Homelab.
func agentOriginated(ctx context.Context) bool {
	if preenrollment.AgentCall(ctx) {
		return true
	}
	if _, delegated := mcporiginauth.FromContext(ctx); delegated {
		return true
	}
	return middleware.IsEdgeAuthenticated(ctx) && !middleware.OwnerInPerson(ctx)
}

type agentActionRefusal struct {
	status          int
	code            ksapi.ErrorCode
	reason, message string
}

// agentActionsUnattributed refuses a change that is not shown to stay on
// servers where agents are allowed.
func agentActionsUnattributed() *agentActionRefusal {
	refusal := agentActionsDisabled()
	refusal.message = "The owner turned off changes by agents on a server, and this change names no server on which they are allowed. Reading still works. Tell the person; only they can turn agent changes back on."
	return refusal
}

func agentActionsDisabled() *agentActionRefusal {
	return &agentActionRefusal{
		status: http.StatusForbidden, code: ksapi.ErrCodeForbidden, reason: agentActionsReasonDisabled,
		message: "The owner turned off changes by agents on this server. Reading still works. Tell the person; only they can turn agent changes back on.",
	}
}

func agentActionsStateUnavailable(cause error) *agentActionRefusal {
	slog.Warn("agent_actions_state_unavailable", "error", cause)
	return &agentActionRefusal{
		status: http.StatusServiceUnavailable, code: ksapi.ErrCodeUnavailable, reason: agentActionsReasonStateUnavailable,
		message: "Homelab cannot read whether the owner allows changes by agents on this server, so the change was not started. Try again later.",
	}
}

// Middleware is the gate of the REST routes.
func (g *AgentActionGate) Middleware(e *httpx.Event) error {
	switch e.Request.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return e.Next()
	}
	if !agentOriginated(e.Request.Context()) {
		return e.Next()
	}
	pattern := e.Request.Pattern
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	change, gated := g.routeChange(e.Request, pattern)
	if !gated {
		return e.Next()
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		var scopeErr *inventoryError
		if errors.As(err, &scopeErr) && scopeErr.status == http.StatusUnauthorized {
			// The handler answers its own 401; it changes nothing for nobody.
			return e.Next()
		}
		return writeInventoryHTTPError(e, err)
	}
	if refusal := g.admit(e.Request.Context(), agentActionTenants(e, scope), scope.ownerID, change); refusal != nil {
		return httpx.Error(e, refusal.status, refusal.code, refusal.message, map[string]any{inventoryReasonCodeField: refusal.reason})
	}
	return e.Next()
}

// agentActionTenants are the tenants a handler can act in: the caller's own,
// which most handlers use whatever the request says, and the household owner's
// when the request names one, which the inventory and card handlers use.
func agentActionTenants(e *httpx.Event, scope inventoryScope) []string {
	tenants := []string{scope.tenantID}
	if e == nil || scope.householdOwnerID == "" {
		return tenants
	}
	if own := requestExplicitTenantID(e); own != "" && own != scope.tenantID {
		tenants = append(tenants, own)
	}
	return tenants
}

// tool puts the gate around one MCP operation handler.
func (g *AgentActionGate) tool(op *apisurface.Operation, next mcpbind.Handler) mcpbind.Handler {
	return func(ctx context.Context, request *mcpsdk.CallToolRequest, arguments map[string]any) (any, error) {
		caller, ok := inventoryMCPCallerFromContext(ctx)
		if !ok {
			return nil, inventoryMCPFailure(inventoryMCPAuthenticationRequired())
		}
		change := &agentChange{scope: agentChangeScopes[op.OperationID], op: op, path: op.Path, values: []any{arguments}}
		for _, argument := range op.Arguments {
			change.reference(argument.Name, arguments[argument.Name])
		}
		if refusal := g.admit(ctx, agentActionTenants(caller.event, caller.scope), caller.scope.ownerID, change); refusal != nil {
			return nil, &inventoryMCPToolFailure{message: refusal.message, payload: map[string]any{inventoryMCPErrorField: map[string]any{
				inventoryMCPCodeField: string(refusal.code), inventoryMCPStatusField: refusal.status,
				inventoryReasonCodeField: refusal.reason, routeMessageField: refusal.message,
			}}}
		}
		return next(ctx, request, arguments)
	}
}

// agentChange is one mutating request as the gate reads it.
type agentChange struct {
	scope agentChangeScope
	// op is the contract operation; nil for a route outside the contract.
	op   *apisurface.Operation
	path string
	// named holds the declared server, stack, lease, worker and service
	// references; cards need a lookup.
	named, cards []string
	// values are all arguments. request still holds the body of a REST call,
	// which is read only once a server is known to be off.
	values  []any
	request *http.Request
}

func (c *agentChange) reference(name string, raw any) {
	value, _ := raw.(string)
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	switch {
	case agentChangeReferences[name], name == "service_id", name == "source_service_id",
		name == "id" && (strings.HasPrefix(c.path, "/api/v1/agents/") || strings.HasPrefix(c.path, "/api/v1/workers/")):
		c.named = append(c.named, value)
	case name == "card_id", name == "compensation_card_id":
		c.cards = append(c.cards, value)
	}
}

// readBody adds the JSON body of a REST call to the change.
func (c *agentChange) readBody() {
	if c.request == nil {
		return
	}
	body := agentActionBody(c.request)
	c.values = append(c.values, body...)
	if c.op == nil {
		return
	}
	for _, value := range body {
		object, _ := value.(map[string]any)
		for key, item := range object {
			for _, argument := range c.op.Arguments {
				// Handlers decode field names without regard to case.
				if argument.In == apisurface.InBody && strings.EqualFold(key, firstNonEmptyString(argument.WireName, argument.Name)) {
					c.reference(argument.Name, item)
				}
			}
		}
	}
}

// routeChange reads a REST request against its contract operation. A route
// outside the contract is gated when its path names a server, a service or an
// action card; the others are service-identity and Guard routes.
func (g *AgentActionGate) routeChange(request *http.Request, pattern string) (*agentChange, bool) {
	change := &agentChange{path: pattern, request: request, values: []any{map[string][]string(request.URL.Query())}}
	if g != nil {
		change.op = g.operations[request.Method+" "+agentActionPathShape(pattern)]
	}
	pathValues := map[string]string{}
	var template []string
	if change.op != nil {
		change.scope = agentChangeScopes[change.op.OperationID]
		template = strings.Split(change.op.Path, "/")
	}
	for i, segment := range strings.Split(pattern, "/") {
		if !strings.HasPrefix(segment, "{") {
			continue
		}
		name := strings.TrimSuffix(strings.Trim(segment, "{}"), "...")
		value := request.PathValue(name)
		change.values = append(change.values, value)
		if change.op != nil {
			pathValues[strings.Trim(template[i], "{}")] = value
			continue
		}
		switch name {
		case "serverId":
			change.reference("server_id", value)
		case "serviceId":
			change.reference("service_id", value)
		case "cardId":
			change.reference("card_id", value)
		}
	}
	if change.op == nil {
		return change, len(change.named)+len(change.cards) > 0
	}
	for _, argument := range change.op.Arguments {
		wire := firstNonEmptyString(argument.WireName, argument.Name)
		switch argument.In {
		case apisurface.InPath:
			change.reference(argument.Name, pathValues[wire])
		case apisurface.InQuery:
			change.reference(argument.Name, request.URL.Query().Get(wire))
		}
	}
	return change, change.op.Mutating && change.scope != agentChangeNoServer
}

// agentActionBody decodes the request body and leaves it readable for the
// handler. A body that is not JSON is returned as text; one that
// cannot be read whole counts as naming a server that is off.
func agentActionBody(request *http.Request) []any {
	if request.Body == nil || request.Body == http.NoBody {
		return nil
	}
	original := request.Body
	raw, err := io.ReadAll(io.LimitReader(original, agentActionsBodyLimit+1))
	request.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), original), original}
	if err != nil || len(raw) > agentActionsBodyLimit {
		return []any{errAgentActionBody}
	}
	var values []any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		var value any
		if err := decoder.Decode(&value); errors.Is(err, io.EOF) {
			return values
		} else if err != nil {
			return append(values, string(raw))
		}
		values = append(values, value)
	}
}

// errAgentActionBody stands for a body the gate could not read whole.
var errAgentActionBody = errors.New("request body cannot be attributed to a server")

// admit takes the one decision for REST and MCP over every server of the
// tenants the handler can act in.
func (g *AgentActionGate) admit(ctx context.Context, tenants []string, ownerID string, change *agentChange) *agentActionRefusal {
	if change.scope == agentChangeNoServer {
		return nil
	}
	if g == nil || g.servers == nil || g.services == nil {
		return agentActionsStateUnavailable(errors.New("server store unavailable"))
	}
	on, off, unreadable := agentActionServers{}, agentActionServers{}, agentActionServers{}
	for _, tenantID := range tenants {
		servers, err := g.servers.ListServerRuntimesByTenant(ctx, tenantID, "")
		if err != nil {
			return agentActionsStateUnavailable(err)
		}
		for _, server := range servers {
			if server.DecommissionedAt != nil {
				continue
			}
			switch enabled, stateErr := agentActionsEnabled(server); {
			case stateErr != nil:
				unreadable.add(server)
			case enabled:
				on.add(server)
			default:
				off.add(server)
			}
		}
	}
	if len(off.placed)+len(unreadable.placed) == 0 {
		return nil
	}
	unattributed := func() *agentActionRefusal {
		if len(off.placed) == 0 {
			return agentActionsStateUnavailable(errors.New("a server has an unknown agent actions state and the change names no other"))
		}
		return agentActionsUnattributed()
	}
	if change.scope == agentChangeUnattributed {
		return unattributed()
	}
	for _, tenantID := range tenants {
		services, err := g.services.ListServiceRuntimes(ctx, tenantID, "", "")
		if err != nil {
			return agentActionsStateUnavailable(err)
		}
		for _, service := range services {
			for _, group := range []*agentActionServers{&on, &off, &unreadable} {
				group.place(service)
			}
		}
	}
	names := func(value any) *agentActionRefusal {
		if len(off.placed) > 0 && agentActionNames(off.identifiers, value) {
			return agentActionsDisabled()
		}
		if len(unreadable.placed) > 0 && agentActionNames(unreadable.identifiers, value) {
			return agentActionsStateUnavailable(errors.New("the server has an unknown agent actions state"))
		}
		return nil
	}
	change.readBody()
	if refusal := names(change.values); refusal != nil {
		return refusal
	}
	for _, reference := range change.named {
		if !on.identifiers[strings.ToLower(reference)] {
			return unattributed()
		}
	}
	for _, cardID := range change.cards {
		card, err := g.card(ctx, tenants, ownerID, cardID)
		if err != nil {
			return agentActionsStateUnavailable(err)
		}
		if card == nil {
			// The handler answers its own 404: no card, no change.
			continue
		}
		if refusal := names(card.ServerID); refusal != nil {
			return refusal
		}
		if !on.identifiers[strings.ToLower(strings.TrimSpace(card.ServerID))] {
			return unattributed()
		}
	}
	if len(change.named)+len(change.cards) == 0 && change.scope != agentChangeOptionalTarget {
		return unattributed()
	}
	return nil
}

// card reads an action card where the handler can find it; nil without one.
func (g *AgentActionGate) card(ctx context.Context, tenants []string, ownerID, cardID string) (*actions.GovernedCard, error) {
	if g.cards == nil {
		return nil, errors.New("action card store unavailable")
	}
	for _, tenantID := range tenants {
		card, err := g.cards.Get(ctx, tenantID, ownerID, cardID)
		if errors.Is(err, actions.ErrCardNotFound) {
			continue
		}
		if err != nil || card != nil {
			return card, err
		}
	}
	return nil, nil
}

// agentActionServers are the servers of one switch state: placed holds their
// server and node ids, identifiers every name a change can use for them (ids,
// Guards, leases, homes, services and addresses).
type agentActionServers struct {
	placed, identifiers map[string]bool
}

func (s *agentActionServers) name(set *map[string]bool, values ...string) {
	if *set == nil {
		*set = map[string]bool{}
	}
	for _, value := range values {
		if value = strings.ToLower(strings.TrimSpace(value)); value != "" {
			(*set)[value] = true
		}
	}
}

func (s *agentActionServers) add(server controlplane.ServerRuntime) {
	s.name(&s.placed, server.ID, server.NodeID)
	s.name(&s.identifiers, server.ID, server.NodeID, server.WorkerID, server.LeaseID, server.StackID)
	host, _ := server.Metadata["host"].(map[string]any)
	addresses := inventoryAddressesFromMetadata(server.Metadata, host)
	for _, address := range append(append(addresses.PublicIPs, addresses.PrivateIPs...), addresses.LocalIPs...) {
		if ip := net.ParseIP(address); ip != nil && !ip.IsLoopback() {
			s.name(&s.identifiers, ip.String())
		}
	}
	s.name(&s.identifiers, addresses.Domains...)
}

// place adds a service whose recorded server is one of these, and its home. A
// service without a recorded server, or with one that is gone, resolves to
// nothing and is refused as a reference.
func (s *agentActionServers) place(service controlplane.ServiceRuntime) {
	if s.placed[strings.ToLower(strings.TrimSpace(service.ServerID))] {
		s.name(&s.identifiers, service.ID, service.StackID)
	}
}

// agentActionNames reports whether any text in value, map keys included, is or
// contains one of the identifiers. Text that carries a document (a stack spec)
// or a URL is compared word by word.
func agentActionNames(identifiers map[string]bool, value any) bool {
	switch typed := value.(type) {
	case error:
		return true
	case string:
		text := strings.ToLower(strings.TrimSpace(typed))
		if identifiers[text] || identifiers[strings.Trim(text, "[]")] {
			return true
		}
		if parsed, err := url.Parse(text); err == nil && identifiers[parsed.Hostname()] {
			return true
		}
		for _, word := range strings.FieldsFunc(text, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-'
		}) {
			if identifiers[word] || identifiers[strings.Trim(word, ".")] {
				return true
			}
		}
		return agentActionNamesIPv6(identifiers, text)
	case []any:
		for _, item := range typed {
			if agentActionNames(identifiers, item) {
				return true
			}
		}
	case map[string][]string:
		for _, items := range typed {
			for _, item := range items {
				if agentActionNames(identifiers, item) {
					return true
				}
			}
		}
	case map[string]any:
		for key, item := range typed {
			if agentActionNames(identifiers, key) || agentActionNames(identifiers, item) {
				return true
			}
		}
	}
	return false
}

// agentActionNamesIPv6 finds an IPv6 address in lower-case text in any of its
// written forms, also in brackets, with a prefix length, zone or port after it,
// or directly behind a "key:".
func agentActionNamesIPv6(identifiers map[string]bool, text string) bool {
	for _, word := range strings.FieldsFunc(text, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != ':' && r != '.'
	}) {
		word = strings.Trim(word, ".")
		if strings.Count(word, ":") < 2 {
			continue
		}
		for _, candidate := range []string{word, strings.TrimSuffix(word, ":")} {
			for candidate != "" {
				if ip := net.ParseIP(candidate); ip != nil && identifiers[ip.String()] {
					return true
				}
				_, rest, found := strings.Cut(candidate, ":")
				if !found || strings.HasPrefix(rest, ":") {
					break
				}
				candidate = rest
			}
		}
	}
	return false
}

// agentActionsEnabled reads the stored switch of one server.
func agentActionsEnabled(server controlplane.ServerRuntime) (bool, error) {
	stored, present := server.Metadata[agentActionsMetadataKey]
	if !present {
		return true, nil
	}
	switch stored {
	case agentActionsOn:
		return true, nil
	case agentActionsOff:
		return false, nil
	}
	return false, fmt.Errorf("server %s has an unknown agent actions state", server.ID)
}

type serverAgentActionsResponse struct {
	ServerID string `json:"server_id"`
	Enabled  bool   `json:"enabled"`
}

type setServerAgentActionsRequest struct {
	Enabled *bool `json:"enabled"`
}

// agentActionsRead answers the owner's switch. Agents may read it.
func (h serverRuntimeHandlers) agentActionsRead(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.agent-actions")
	if err != nil || server == nil {
		return err
	}
	enabled, stateErr := agentActionsEnabled(*server)
	if stateErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The agent actions switch cannot be read; changes by agents are refused", map[string]any{inventoryReasonCodeField: agentActionsReasonStateUnavailable})
	}
	return httpx.Success(e, http.StatusOK, serverAgentActionsResponse{ServerID: server.ID, Enabled: enabled})
}

// agentActionsSet is the owner's own switch. No agent, on-behalf-of token,
// machine or tool key can set it, in either direction.
func (h serverRuntimeHandlers) agentActionsSet(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.agent-actions")
	if err != nil || server == nil {
		return err
	}
	var request setServerAgentActionsRequest
	valid := e.BindBody(&request) == nil && request.Enabled != nil
	ownerID, _, _ := authenticatedUser(e)
	if !agentActionsSwitchAdmitted(e, *server, ownerID, valid && !*request.Enabled) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Changes by agents are the owner's own switch", map[string]any{inventoryReasonCodeField: terminalReasonOwnerSessionRequired})
	}
	if !valid {
		return httpx.BadRequest(e, "Send enabled as true or false", nil)
	}
	value := agentActionsOff
	if *request.Enabled {
		value = agentActionsOn
	}
	updated, persistErr := persistServerMetadata(e.Request.Context(), h.store, h.now, *server, map[string]any{agentActionsMetadataKey: value})
	if persistErr != nil {
		httpx.RecordDependencyFailure(e, "servers.agent-actions.set", persistErr)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The agent actions switch could not be saved", map[string]any{inventoryReasonCodeField: agentActionsReasonNotSaved})
	}
	slog.Warn("server_agent_actions_changed", "tenant_id", server.TenantID, "server_id", server.ID, "enabled", *request.Enabled, "actor", ownerID)
	return httpx.Success(e, http.StatusOK, serverAgentActionsResponse{ServerID: updated.ID, Enabled: *request.Enabled})
}

// agentActionsSwitchAdmitted admits the person: through the Gateway their own
// sign-in (console or CLI), on the Homelab itself its browser session. A bearer
// token presented to the Homelab directly may be one an agent holds, so it can
// only turn agent changes off.
func agentActionsSwitchAdmitted(e *httpx.Event, server controlplane.ServerRuntime, ownerID string, turningOff bool) bool {
	caller := terminalSwitchCallerOf(e, server, ownerID)
	if agentOriginated(e.Request.Context()) || caller.demo || caller.tenant == "" || caller.tenant != server.TenantID {
		return false
	}
	return caller.edge || caller.session || (caller.bearer && turningOff)
}

// persistServerMetadata merges metadata into the canonical server row through
// its event store and returns the row after the write.
func persistServerMetadata(ctx context.Context, servers controlplane.ServerRuntimeStore, now func() time.Time, server controlplane.ServerRuntime, metadata map[string]any) (*controlplane.ServerRuntime, error) {
	events, ok := servers.(controlplane.ServerEventStore)
	if !ok {
		return nil, errors.New("canonical server event store unavailable")
	}
	for attempt := 0; attempt < 2; attempt++ {
		current, err := servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || current == nil {
			return nil, firstNonNilError(err, controlplane.ErrNotFound)
		}
		_, err = events.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID: current.TenantID, ServerID: current.ID, ExpectedRevision: current.Revision,
			Generation: current.Generation, Authority: controlplane.ServerEventAuthorityControlPlane,
			Source: "server-access", SourceID: "server-access", ObservedAt: now().UTC(),
			Runtime: controlplane.ServerRuntime{Metadata: metadata},
		})
		if errors.Is(err, controlplane.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		updated, err := servers.GetServerRuntime(ctx, server.TenantID, server.ID)
		if err != nil || updated == nil {
			return nil, firstNonNilError(err, controlplane.ErrNotFound)
		}
		return updated, nil
	}
	return nil, controlplane.ErrConflict
}
