package main

import (
	"context"
	"errors"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// guardReachEnabledEnv switches kombify Guard reach on for a connected
	// (SaaS) deployment. It is off by default: reach publishes a server at a
	// kombify.me address, so a rollout is an explicit operator decision.
	guardReachEnabledEnv = "HOMELAB_GUARD_REACH_ENABLED"
	guardReachGatewayEnv = "HOMELAB_GUARD_REACH_GATEWAY_URL"
	guardReachSecretEnv  = "HOMELAB_GATEWAY_CONNECT_SERVICE_SECRET"
	guardReachRelayEnv   = "HOMELAB_GUARD_REACH_RELAY_URL"
	guardReachPollEnv    = "HOMELAB_GUARD_REACH_REVOCATION_POLL"
	// guardReachAnnounceMCPEnv registers the server's kombify.me route as its product MCP host with the Connect node
	// (Gateway ADR 0042). Off by default.
	guardReachAnnounceMCPEnv     = "HOMELAB_GUARD_REACH_ANNOUNCE_MCP_HOST"
	guardReachPaperworkEnv       = "HOMELAB_GUARD_REACH_VERIFY_PAPERWORK_ROUTE"
	guardReachPaperworkSignInEnv = "HOMELAB_LINKED_PAPERWORK_SIGN_IN_ENABLED"
	// guardReachServerKeyEnv has the name of the Gateway's own switch for the same way of pairing. Both are off by default.
	guardReachServerKeyEnv = "HOMELAB_SERVER_KEY_PAIRING_ENABLED"
)

// guardReachReusesSharedServiceSecret reports whether the dedicated Connect
// secret reuses the platform-wide shared secret or its staged rotation twin.
func guardReachReusesSharedServiceSecret(secret string) bool {
	if secret == "" {
		return false
	}
	if secret == strings.TrimSpace(os.Getenv("SERVICE_AUTH_SECRET")) {
		return true
	}
	return secret == strings.TrimSpace(os.Getenv("SERVICE_AUTH_SECRET_NEXT"))
}

// Maintenance authority is independent of optional tunnel publication and its
// kombify.me credential. Missing dedicated custody keeps delegated tools closed.
func bootMaintenanceOriginGateway(log *logger.Logger) *guardreach.Gateway {
	return bootDedicatedHomelabGateway(log, "maintenance_origin_disabled")
}

// ownerDecidesServiceActions reports a Homelab whose Owner decides a start,
// stop or restart of one app without the kombify Gateway: it is declared
// self-hosted and nothing of a Gateway link is set (config.OwnerDecides). A
// hosted installation never does, whatever its Gateway answers.
func ownerDecidesServiceActions(cfg *config.Config, log *logger.Logger) bool {
	decides, because := cfg.OwnerDecides()
	if !decides && cfg.DeploymentMode.IsSelfHosted() {
		log.Info("service_actions_ask_gateway", "because", strings.Join(because, ", "))
	}
	return decides
}

func bootProxmoxHomeGraphGateway(log *logger.Logger) *guardreach.Gateway {
	return bootDedicatedHomelabGateway(log, "proxmox_home_graph_disabled")
}

func bootDedicatedHomelabGateway(log *logger.Logger, disabledEvent string) *guardreach.Gateway {
	if err := serviceauth.Check(); err != nil {
		log.Warn(disabledEvent, "reason", "service_auth_ed25519_invalid")
		return nil
	}
	secret := strings.TrimSpace(os.Getenv(guardReachSecretEnv))
	if (secret == "" && !serviceauth.CanSign("")) || guardReachReusesSharedServiceSecret(secret) {
		log.Warn(disabledEvent, "reason", "dedicated_service_custody_unavailable")
		return nil
	}
	gateway, err := guardreach.NewGateway(guardreach.GatewayConfig{BaseURL: os.Getenv(guardReachGatewayEnv), Secret: secret})
	if err != nil {
		log.Warn(disabledEvent, "reason", "gateway_configuration_invalid")
		return nil
	}
	return gateway
}

// bootGuardReach composes the kombify Guard reach service for a connected
// edition. A self-managed installation, a deployment without the explicit
// enable flag and one missing either credential (the service-auth secret for
// Connect, the platform kombify.me key for the relay) run no reach at all;
// Guard enrollment and execution are unaffected either way.
// relayRevokingAccess revokes a Guard's access and disconnects its terminal
// relay, so a revocation through Connect ends its terminal sessions too.
type relayRevokingAccess struct {
	access interface {
		guardreach.AccessRevoker
		RevokeGuardAccess(ctx context.Context, tenantID, workerID string, now time.Time) error
	}
	relay *terminalrelay.Hub
}

func (a relayRevokingAccess) RevokeGuardAccess(ctx context.Context, tenantID, workerID string, now time.Time) error {
	if err := a.access.RevokeGuardAccess(ctx, tenantID, workerID, now); err != nil {
		return err
	}
	a.relay.DisconnectWorker(tenantID, workerID)
	return nil
}

// RevokeGuardPairing also closes the terminal relay of a later pairing, which it
// otherwise leaves alone; that Guard connects again.
func (a relayRevokingAccess) RevokeGuardPairing(ctx context.Context, tenantID, workerID string, pairing int64, now time.Time) error {
	if err := a.access.RevokeGuardPairing(ctx, tenantID, workerID, pairing, now); err != nil {
		return err
	}
	a.relay.DisconnectWorker(tenantID, workerID)
	return nil
}

func bootGuardReach(v2 *v2Boot, edition config.Edition, orch *orchestrator.Orchestrator, relay *terminalrelay.Hub, log *logger.Logger) *guardreach.Service {
	if !edition.IsSaaS() || !envBoolDefault(guardReachEnabledEnv, false) {
		return nil
	}
	store := controlPlanePostgresStore(v2)
	if store == nil {
		return nil
	}
	// The Connect routes accept only Homelab's own secret; the shared
	// SERVICE_AUTH_SECRET / SERVICE_AUTH_SECRET_NEXT are never used here, not
	// even as a fallback.
	secret := strings.TrimSpace(os.Getenv(guardReachSecretEnv))
	meConfig := kombifyme.DefaultConfigFromEnv()
	switch {
	case serviceauth.Check() != nil:
		log.Warn("guard_reach_disabled", "reason", "service_auth_ed25519_invalid")
		return nil
	case secret == "" && !serviceauth.CanSign(""):
		log.Warn("guard_reach_disabled", "reason", guardReachSecretEnv+" and the Ed25519 service key missing")
		return nil
	case guardReachReusesSharedServiceSecret(secret):
		log.Warn("guard_reach_disabled", "reason", guardReachSecretEnv+" must differ from SERVICE_AUTH_SECRET and SERVICE_AUTH_SECRET_NEXT")
		return nil
	case !strings.HasPrefix(strings.TrimSpace(meConfig.APIKey), "kbi_"):
		log.Warn("guard_reach_disabled", "reason", "platform kombify.me key (KOMBIFY_ME_API_KEY) missing")
		return nil
	}
	reachStore, err := guardreach.NewPostgresStore(v2.db.DB)
	if err != nil {
		log.Warn("guard_reach_disabled", "reason", err.Error())
		return nil
	}
	gateway, err := guardreach.NewGateway(guardreach.GatewayConfig{BaseURL: os.Getenv(guardReachGatewayEnv), Secret: secret})
	if err != nil {
		log.Warn("guard_reach_disabled", "reason", err.Error())
		return nil
	}
	poll, _ := time.ParseDuration(strings.TrimSpace(os.Getenv(guardReachPollEnv)))
	meConfig.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	var agentLinks guardreach.AgentLinkDelivery
	if orch != nil {
		agentLinks = guardReachAgentLinks{orch: orch, links: store}
	}
	me := guardreach.NewMe(kombifyme.NewClient(meConfig))
	var paperworkRoutes guardreach.PaperworkRouteVerifier
	if envBoolDefault(guardReachPaperworkEnv, false) {
		paperworkRoutes = me
	}
	service, err := guardreach.New(guardreach.Config{
		Store: reachStore, Me: me, Connect: gateway,
		Identities: guardreach.ControlPlane{Workers: store, Identities: store, Servers: store}, Access: relayRevokingAccess{access: store, relay: relay},
		AgentLinks:       agentLinks,
		AnnounceMCPHost:  os.Getenv(guardReachAnnounceMCPEnv) == "true",
		InstallZones:     kombifyme.InstallZonesEnabled(),
		StackDomains:     guardreach.ControlPlaneStacks{Stacks: store},
		SignInOrigins:    guardreach.ControlPlaneSignInOrigins{Stacks: store, Workers: store, Homelabs: store},
		PaperworkRoutes:  paperworkRoutes,
		PaperworkSignIn:  envBoolDefault(guardReachPaperworkSignInEnv, false),
		ServerKeyPairing: envBoolDefault(guardReachServerKeyEnv, false),
		RelayURL:         os.Getenv(guardReachRelayEnv),
		RevocationPoll:   poll, Logger: log.Logger,
	})
	if err != nil {
		log.Warn("guard_reach_disabled", "reason", err.Error())
		return nil
	}
	log.Info("guard_reach_ready")
	return service
}

// householdRefsByOwner is the D10 reference read the agent link needs.
type householdRefsByOwner interface {
	ListHouseholdRefsByOwner(ctx context.Context, tenantID, ownerSubjectID string) ([]controlplane.HomelabIdentityRef, error)
}

// guardReachAgentLinks delivers the homelab identity agent link of a reach row
// to its node: the owner-approved StackKit identity operation on the row's own
// Guard worker (the identity runtime of the row's stack), and the D10 members
// of that stack whose Pocket ID link is verified. Homelab, the D10 link
// authority, delivers member changes under a pinned key on its own; a new key
// or owner is approved by the Owner with a passkey step-up on the node, never
// by this assertion alone. The node binds the link to its own Guard enrollment
// and Owner custody.
type guardReachAgentLinks struct {
	orch  *orchestrator.Orchestrator
	links householdRefsByOwner
}

func (a guardReachAgentLinks) LinkedMembers(ctx context.Context, row guardreach.Row) ([]guardreach.AgentLinkMember, error) {
	refs, err := a.links.ListHouseholdRefsByOwner(ctx, row.TenantID, row.OwnerSubjectID)
	if err != nil {
		return nil, err
	}
	members := make([]guardreach.AgentLinkMember, 0, len(refs))
	for _, ref := range refs {
		if ref.StackID != row.StackID || ref.Status != controlplane.HouseholdLinkLinked || ref.IdP != controlplane.HouseholdIdPPocketID {
			continue
		}
		members = append(members, guardreach.AgentLinkMember{CloudSubject: ref.CloudSubject, Username: ref.Username})
	}
	return members, nil
}

// Install hands the link to the node. A new key or owner waits there for the
// Owner's passkey step-up; the node answers pending until then.
func (a guardReachAgentLinks) Install(ctx context.Context, row guardreach.Row, request []byte) (bool, error) {
	result, err := a.run(ctx, row, agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL, request)
	if err == nil && stackkitcommand.AgentLinkResultPending(result) {
		return false, guardreach.ErrAgentLinkOwnerPending
	}
	if err != nil {
		return false, agentLinkError(err)
	}
	return stackkitcommand.AgentLinkResultMoreRights(result), nil
}

// agentLinkError keeps the fixed code of a failure and nothing of its text.
func agentLinkError(err error) error {
	var refused *orchestrator.IdentityOperationError
	var missing *agentcontrol.MissingCapabilityError
	switch {
	case errors.As(err, &refused):
		switch refused.ReasonCode {
		case stackkitcommand.AgentLinkConfirmationExpired, stackkitcommand.AgentLinkAttemptSuperseded:
			return guardreach.ErrAgentLinkOwnerExpired
		}
		return &guardreach.AgentLinkFailure{ReasonCode: refused.ReasonCode, Answered: true}
	case errors.Is(err, orchestrator.ErrIdentityServerOffline):
		return &guardreach.AgentLinkFailure{ReasonCode: guardreach.ReasonAgentLinkOffline}
	case errors.As(err, &missing):
		return &guardreach.AgentLinkFailure{ReasonCode: guardreach.ReasonAgentLinkUpdate}
	}
	return &guardreach.AgentLinkFailure{}
}

// AnswersAttempts reads what the node's Guard last reported; it asks no server.
func (a guardReachAgentLinks) AnswersAttempts(ctx context.Context, row guardreach.Row) (bool, error) {
	numbered, err := a.orch.SupportsAgentLinkAttempts(ctx, row.TenantID, row.OwnerSubjectID, row.StackID)
	if err != nil {
		return false, agentLinkError(err)
	}
	return numbered, nil
}

func (a guardReachAgentLinks) Remove(ctx context.Context, row guardreach.Row, request []byte) error {
	if _, err := a.run(ctx, row, agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_REMOVE, request); err != nil {
		return agentLinkError(err)
	}
	return nil
}

func (a guardReachAgentLinks) run(ctx context.Context, row guardreach.Row, operation agentpb.StackKitOperation, request []byte) (*agentpb.StackKitResult, error) {
	return a.orch.RunStackKitIdentityCommand(ctx, orchestrator.StackKitIdentityCommandRequest{
		TenantID: row.TenantID, OwnerID: row.OwnerSubjectID, DeploymentID: row.StackID,
		Operation: operation, OwnerApproved: true, ExpectedAgentID: row.WorkerID, AgentLinkRequest: request,
	})
}
