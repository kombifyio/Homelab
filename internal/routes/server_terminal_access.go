package routes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/executionchannel"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
)

func (h *serverTerminalHandlers) access(e *httpx.Event) error {
	server, ownerID, err := h.ownedServer(e, "homelab.servers.access")
	if err != nil || server == nil {
		return err
	}
	access := h.resolveAccess(e.Request.Context(), *server, ownerID)
	return httpx.Success(e, http.StatusOK, access)
}

func serverTerminalDemoRestricted(ctx context.Context, tenantID, ownerID string) bool {
	if demoguard.IsDemoSubject(tenantID, ownerID) {
		return true
	}
	// Only the verified v7 context binds principal type; client headers are not authority.
	claims, verified := middleware.VerifiedStepUpFromContext(ctx)
	return verified && strings.TrimSpace(claims.PrincipalType) == "demo"
}

func (h *serverTerminalHandlers) validReauth(ctx context.Context, ownerID, resourceID, timestamp, signature string) bool {
	if verifySessionReauth(ctx, h.now(), ownerID, terminalReauthPurpose, resourceID) == nil {
		return true
	}
	secret := walletReauthSecret()
	if secret == "" {
		return false
	}
	return verifyWalletSignature(ownerID, resourceID, timestamp, signature, secret, terminalReauthPurpose, h.now()) == nil ||
		verifyWalletSignature(ownerID, resourceID, timestamp, signature, secret, walletPlatformReauthAssertionPurpose, h.now()) == nil
}

// edgeSignInFresh is the re-authentication of a terminal opened through the
// Gateway (blocker (a)): the person's own sign-in time (Auth0 auth_time) that
// the edge signed into a v7 or v9 envelope, no older than the same window as
// the session's own re-authentication, from the server's owner as a person
// in the server's tenant. Agents, delegated users, demo and machine
// principals, a v2 envelope and any unsigned header never qualify.
func (h *serverTerminalHandlers) edgeSignInFresh(e *httpx.Event, server controlplane.ServerRuntime, ownerID string) bool {
	caller := terminalSwitchCallerOf(e, server, ownerID)
	if !caller.edge || !caller.ownerBrowserSession(server.TenantID) || caller.stepUp.AuthTime.IsZero() {
		return false
	}
	// A device sign-in family renews with no person present, and its renewed
	// token can carry the exchange as auth_time: that is no sign-in here.
	if slices.Contains(caller.stepUp.AMR, "custom_authentication") {
		return false
	}
	age := h.now().UTC().Sub(caller.stepUp.AuthTime.UTC())
	return age >= -sessionReauthSkew && age <= walletReauthWindow
}

// resolveAccess answers the managed SSH identity of a server and its two
// terminal facts (design 9.2).
func (h *serverTerminalHandlers) resolveAccess(ctx context.Context, server controlplane.ServerRuntime, ownerID string) serverAccessResponse {
	result := serverAccessResponse{ServerID: server.ID, AgentLogins: agentLogins(server)}
	sshReason := h.resolveManagedSSH(ctx, server, ownerID, &result)
	if !h.relayEnabled(ctx, ownerID) {
		// Flag off: one fact, exactly as before the Guard terminal existed.
		// A stored off (written only with the flag on) still holds: every
		// open honors it whatever the flag reads.
		result.HostTerminal = baseTerminalFact(sshReason)
		if storedTurnedOff(server) {
			result.HostTerminal = refusedTerminal(terminalReasonTurnedOff)
		}
		result.ApplicationTerminal = result.HostTerminal
		return result
	}
	result.HostTerminal = hostTerminalFact(server, storedTurnedOff(server), sshReason)
	result.ApplicationTerminal = h.applicationTerminalFact(ctx, server, func() string { return sshReason })
	return result
}

// resolveManagedSSH fills the managed SSH identity of a leased server and
// returns why its SSH terminal cannot open, empty when it can.
func (h *serverTerminalHandlers) resolveManagedSSH(ctx context.Context, server controlplane.ServerRuntime, ownerID string, result *serverAccessResponse) string {
	connection := strings.ToLower(strings.TrimSpace(server.ConnectionState))
	if !terminalServerConnected(server) {
		return "server_" + firstNonEmptyString(connection, "unavailable")
	}
	if strings.TrimSpace(server.LeaseID) == "" {
		result.OwnerSSHAccess = executionchannel.OwnerSSHAccessDisabled
		if strings.TrimSpace(server.WorkerID) != "" {
			return terminalReasonGuardUnavailable
		}
		return "managed_access_unavailable"
	}
	target, err := h.resolveTarget(ctx, server, ownerID)
	if err != nil {
		return "managed_access_unavailable"
	}
	result.Host, result.User, result.Port = safeShellIdentity(target.Host), safeShellIdentity(target.SSHUser), target.SSHPort
	if result.Host == "" || result.User == "" {
		return "invalid_access_identity"
	}
	commandHost := result.Host
	if strings.Contains(commandHost, ":") && !strings.HasPrefix(commandHost, "[") {
		commandHost = "[" + commandHost + "]"
	}
	result.SSHCommand = fmt.Sprintf("ssh -o StrictHostKeyChecking=ask -p %d %s@%s", result.Port, result.User, commandHost)
	result.ManualCommandAvailable = true
	result.UserKeyFingerprint = strings.TrimSpace(stringFromAnyMap(server.Metadata, "user_ssh_key_fingerprint"))
	result.ConnectReady = result.UserKeyFingerprint != ""
	result.OwnerSSHAccess = executionchannel.OwnerSSHAccessEnabled
	if !executionchannel.OwnerSSHAccessFromMetadata(server.Metadata).Enabled() {
		result.OwnerSSHAccess = executionchannel.OwnerSSHAccessDisabled
		result.ManualCommandAvailable = false
		result.ConnectReady = false
	}
	fingerprint, _, _, keyErr := executionchannel.PinnedHostKey(target.SSHHostKey)
	if keyErr != nil {
		return "confirmed_host_key_required"
	}
	result.HostKeyFingerprint = fingerprint
	if !executionchannel.HasCredential(target) {
		return "managed_ssh_custody_unavailable"
	}
	return ""
}

func (h *serverTerminalHandlers) resolveTarget(ctx context.Context, server controlplane.ServerRuntime, ownerID string) (*jobs.ManagedRuntimeTarget, error) {
	if strings.TrimSpace(server.LeaseID) == "" || h.targets == nil {
		return nil, errors.New("managed lease access unavailable")
	}
	target, err := h.targets.ResolveManagedRuntimeTarget(ctx, jobs.ManagedRuntimeTargetRequest{
		StackID: server.StackID, StackName: server.Name, TenantID: server.TenantID,
		OwnerID: ownerID, LeaseID: server.LeaseID, Provider: server.ProviderRef,
	})
	if err != nil || target == nil {
		return target, err
	}
	copy := *target
	if strings.TrimSpace(copy.SSHHostKey) == "" {
		copy.SSHHostKey = executionchannel.GuardInventoryHostKey(server.Metadata)
	}
	return &copy, nil
}

func (h *serverTerminalHandlers) ownedServer(e *httpx.Event, capability string) (*controlplane.ServerRuntime, string, error) {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return nil, "", httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, err := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if err != nil {
		return nil, "", err
	}
	serverID := strings.TrimSpace(e.Request.PathValue("serverId"))
	server, err := h.servers.GetServerRuntime(e.Request.Context(), tenantID, serverID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (server == nil || !serverRuntimeOwnedBy(*server, ownerID))) {
		return nil, "", httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return nil, "", httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	return server, ownerID, nil
}

// managedContainer reports whether container names a service the Homelab
// manages on this server for its owner (serviceTerminalTarget). The request
// never names anything else that reaches the server.
func (h *serverTerminalHandlers) managedContainer(ctx context.Context, server controlplane.ServerRuntime, ownerID, container string) bool {
	if h.services == nil || !containerNamePattern.MatchString(container) {
		return false
	}
	services, err := h.services.ListServiceRuntimes(ctx, server.TenantID, "", server.ID)
	if err != nil {
		return false
	}
	for _, service := range services {
		if name, ok := serviceTerminalTarget(service, &server, ownerID); ok && name == container {
			return true
		}
	}
	return false
}

func safeShellIdentity(value string) string {
	value = strings.TrimSpace(value)
	if !shellIdentityPattern.MatchString(value) {
		return ""
	}
	return value
}
