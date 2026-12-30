package routes

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/trust"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/discovery"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/remoteguard"
	"github.com/kombifyio/homelab/pkg/tunnel"
)

// remoteServerConnectTimeout bounds one connection over SSH: the installer
// loads the Guard and the server registers itself.
const remoteServerConnectTimeout = 10 * time.Minute

// RemoteServerConnector installs the Guard on a server over SSH and answers the
// ID of the server that registered itself.
type RemoteServerConnector func(ctx context.Context, tenantID, ownerID string, credentials remoteguard.Credentials) (serverID string, err error)

// NewRemoteServerConnector is "Connect server" over SSH: the same connect-only
// pairing as the command a person runs by hand. It creates no homelab.
func NewRemoteServerConnector(resolver *tunnel.RegistryURLResolver, pairing trust.RouteStores) RemoteServerConnector {
	if resolver == nil || pairing.Workers == nil {
		return nil
	}
	return func(ctx context.Context, tenantID, ownerID string, credentials remoteguard.Credentials) (string, error) {
		origin, err := connectAddress(ctx, resolver)
		if err != nil {
			return "", err
		}
		if resolver.AddressMissing(origin) {
			return "", errRemoteConnectAddressMissing
		}
		binaryPins, err := VerifiedGuardBinaryPins(time.Now().UTC())
		if err != nil {
			return "", err
		}
		minted, err := trust.MintStackPairingTokenOnly(ctx, pairing, tenantID, ownerID, nil, trust.PairingTokenParams{Name: "Connect server"})
		if err != nil {
			return "", err
		}
		enroller := remoteguard.NewEnroller(remoteguard.Config{
			Timeout: remoteServerConnectTimeout, HostKeys: discovery.NewHostKeyStore(""), Workers: pairing.Workers,
		})
		if err := enroller.Enroll(ctx, tenantID, remoteguard.Request{
			Credentials: credentials, ControlPlaneURL: origin, LANPin: resolver.LocalBridgePin(origin), BinaryPins: binaryPins, PairingToken: minted.Token,
		}, nil); err != nil {
			return "", err
		}
		return pairedServerID(ctx, pairing, tenantID, ownerID, minted.Token)
	}
}

var errRemoteConnectAddressMissing = errors.New("this Homelab has no address a server could reach")

// pairedServerID names the server that redeemed a pairing token.
func pairedServerID(ctx context.Context, pairing trust.RouteStores, tenantID, ownerID, rawToken string) (string, error) {
	parsed, err := pairingtoken.Parse(rawToken)
	if err != nil {
		return "", err
	}
	workers, err := pairing.Workers.ListWorkersByTenant(ctx, tenantID)
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(workers, func(worker controlplane.Worker) bool {
		return worker.OwnerSubjectID == ownerID && worker.TokenHash == parsed.TokenHash
	})
	if at < 0 {
		return "", errors.New("the connected server is not registered")
	}
	return workerServerID(workers[at], ""), nil
}

// connectRemoteServer connects the server of the wizard before its homelab is
// created, so that the server can ask for its own kombify.me address first.
func (h wizardRouteHandlers) connectRemoteServer(e *httpx.Event) error {
	ownerID, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	// The person's own decision: an agent creates a homelab through a run.
	if preenrollment.AgentCall(e.Request.Context()) {
		return preenrollment.Refuse(e)
	}
	if h.cfg.ConnectServer == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Connecting a server over SSH is not configured", map[string]any{
			inventoryReasonCodeField: "wizard_remote_connect_unavailable", managedRuntimeDetailsRetryableKey: true,
		})
	}
	login, handled, err := h.readRemoteSSHLogin(e, ownerID, "homelab.wizard.remote.connect")
	if handled {
		return err
	}
	_ = httpx.ExtendWriteDeadline(e.Response, remoteServerConnectTimeout+time.Minute)
	serverID, err := h.cfg.ConnectServer(e.Request.Context(), login.tenantID, ownerID, login.credentials)
	if err != nil {
		reason, message := "remote_connect_address_missing", err.Error()
		if errors.Is(err, ErrGuardReleasePinsUnavailable) {
			reason, message = "guard_release_unavailable", "The signed Guard release is temporarily unavailable."
		} else if !errors.Is(err, errRemoteConnectAddressMissing) {
			reason, message, _ = remoteguard.ClassifyEnrollmentError(err)
			if reason == remoteguard.ReasonHostKey {
				// It names the file that keeps the old key.
				message = err.Error()
			}
		}
		return httpx.Success(e, http.StatusOK, map[string]any{
			routeSuccessField: false, inventoryReasonCodeField: reason, routeErrorField: strings.TrimSpace(message),
		})
	}
	return httpx.Success(e, http.StatusOK, map[string]any{routeSuccessField: true, workerFieldServerID: serverID})
}
