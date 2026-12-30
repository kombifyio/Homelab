package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/executioncustody"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/logger"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// localDeviceSessionDamper applies brute-force damping to the device-token
// check: after localDeviceSessionMaxFailures consecutive failures the route
// answers 429 until the cooldown elapses. A correct token resets the damper.
type localDeviceSessionDamper struct {
	mu           sync.Mutex
	failures     int
	blockedUntil time.Time
}

const (
	localDeviceSessionMaxFailures = 5
	localDeviceSessionCooldown    = time.Minute
)

var localDeviceSessionAttempts = &localDeviceSessionDamper{}

func (d *localDeviceSessionDamper) allow() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !time.Now().Before(d.blockedUntil)
}

func (d *localDeviceSessionDamper) fail() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failures++
	if d.failures >= localDeviceSessionMaxFailures {
		d.blockedUntil = time.Now().Add(localDeviceSessionCooldown)
		d.failures = 0
	}
}

func (d *localDeviceSessionDamper) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failures = 0
	d.blockedUntil = time.Time{}
}

func localDeviceTokenMatches(provided, expected string) bool {
	provided = strings.TrimSpace(provided)
	expected = strings.TrimSpace(expected)
	if provided == "" || expected == "" || len(provided) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

// Reads the same stored grants as the browser path for the exact signed OBO.
// Never bootstraps membership, rebinds a tenant or derives access from a tier.
// managedServersHeldCounter backs the Cloud budget-usage read with the same
// reservation count managed-runtime admission enforces. Without provider
// control there is no count, and the route answers 503 instead of zero.
func managedServersHeldCounter(database *sql.DB, authorities ...any) routes.ManagedServersHeldFunc {
	for _, authority := range authorities {
		if remote, ok := authority.(*executioncustody.Remote); ok {
			return remote.HeldManagedServers
		}
	}
	if database == nil {
		return nil
	}
	return func(ctx context.Context, tenantID, ownerSubjectID string) (int, error) {
		return providercontrol.HeldManagedRuntimeCapacity(ctx, database, tenantID, ownerSubjectID)
	}
}

func runtimeSummaryAuthorizationContext(store controlplane.AuthStore) func(context.Context, string, string) (context.Context, string, error) {
	return func(ctx context.Context, tenantID, subjectID string) (context.Context, string, error) {
		if store == nil {
			return nil, "", fmt.Errorf("runtime summary membership store unavailable")
		}
		personal := tenantID == canonicalOwnerTenantID(subjectID)
		// denied records why a signed Cloud principal holds no membership here,
		// without identifiers: the stage is what makes a 403 diagnosable.
		denied := func(cause string) (context.Context, string, error) {
			logger.Default().Warn("runtime_summary_membership_denied", "cause", cause, "personal_tenant", personal)
			return nil, "", routes.ErrInventoryAccessDenied
		}
		membership, err := store.GetMembership(ctx, tenantID, subjectID)
		if errors.Is(err, controlplane.ErrNotFound) && personal {
			return denied("no_membership")
		}
		if errors.Is(err, controlplane.ErrNotFound) {
			return denied("no_membership_in_signed_tenant")
		}
		if err != nil {
			return nil, "", err
		}
		resolvedTenant := strings.TrimSpace(membership.TenantID)
		if membership.UserID != subjectID || resolvedTenant == "" {
			return denied("membership_mismatch")
		}
		if !strings.EqualFold(strings.TrimSpace(membership.Status), "active") {
			return denied("membership_inactive")
		}
		if resolvedTenant != tenantID {
			return denied("tenant_mismatch")
		}
		return contextWithMembershipAuthorization(ctx, membership), resolvedTenant, nil
	}
}

// The connector read consumer reuses current inventory policy and stored
// membership grants; it never borrows Guard or completed-setup approval.
func applicationConnectorRefreshAuthorization(store controlplane.AuthStore, policy routes.InventoryPolicy, hosted bool) func(context.Context, string, string, string) error {
	return func(ctx context.Context, tenantID, ownerID, serverID string) error {
		if policy == nil {
			return routes.ErrInventoryAccessDenied
		}
		authorized := ctx
		if hosted {
			if store == nil {
				return routes.ErrInventoryAccessDenied
			}
			membership, err := store.GetMembership(ctx, tenantID, ownerID)
			if err != nil || membership == nil || membership.TenantID != tenantID || membership.UserID != ownerID || !strings.EqualFold(membership.Status, "active") {
				return routes.ErrInventoryAccessDenied
			}
			// A retained request grant cannot hide a current membership downgrade.
			grants := stringSliceFromAny(membership.Metadata["entitlements"])
			hasRead := false
			for _, grant := range grants {
				if grant == routes.InventoryEntitlementRead || grant == routes.InventoryEntitlementAdmin {
					hasRead = true
				}
			}
			if !hasRead {
				return routes.ErrInventoryAccessDenied
			}
			authorized = contextWithMembershipAuthorization(ctx, membership)
		}
		decision, err := policy.AuthorizeInventory(authorized, routes.InventoryAuthorization{TenantID: tenantID, SubjectID: ownerID, ResourceType: controlplane.InventoryReadTargetServer, ResourceID: serverID, Action: routes.InventoryActionRead})
		if err != nil {
			return err
		}
		if decision.ReadScope.TenantID() != tenantID || (decision.ReadScope.IsOwnerScoped() && decision.ReadScope.OwnerSubjectID() != ownerID) || !decision.ReadScope.AuthorizesTarget(controlplane.InventoryReadTargetServer, serverID) {
			return routes.ErrInventoryAccessDenied
		}
		return nil
	}
}

// serverWalletWithdrawer is the Wallet's withdraw of a detached server, or
// nil without a configured kombify Wallet.
func serverWalletWithdrawer(wallet *kombifywallet.Client) routes.ServerWalletWithdrawer {
	if !wallet.Enabled() {
		return nil
	}
	return wallet
}

// containerPackageReader reads a stacked application's package inventory
// through the typed Guard command channel; nil without one.
func containerPackageReader(deps routeDeps) routes.ContainerPackageReader {
	if dispatcher := jobs.NewHostOperationsDispatcher(deps.orch.StackKitCommander()); dispatcher != nil {
		return dispatcher
	}
	return nil
}

// terminalGatewayStreamBase is the public Gateway base of the Homelab API
// for the browser terminal's stream (the Gateway route /v1/homelab and its
// one WebSocket path, the terminal stream).
const terminalGatewayStreamBase = "wss://api.kombify.io/v1/homelab"

// saasOnly answers value in the hosted product and nothing otherwise.
func saasOnly(saas bool, value string) string {
	if !saas {
		return ""
	}
	return value
}

// maintenanceAlertSuppression freezes the runtime alerts of a server while the
// owner's maintenance window is active. A server that cannot be read is not
// suppressed: an alert is never silenced by a failed lookup.
func maintenanceAlertSuppression(servers interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}) func(ctx context.Context, tenantID, serverID string, at time.Time) bool {
	return func(ctx context.Context, tenantID, serverID string, at time.Time) bool {
		server, err := servers.GetServerRuntime(ctx, tenantID, serverID)
		if err != nil || server == nil {
			return false
		}
		_, active := controlplane.ServerMaintenanceWindowOf(*server, at)
		return active
	}
}

// serverBridge is the private-LAN bridge the servers of this Homelab connect
// to, or "" when the operator gave it an address servers reach themselves.
func serverBridge(deps routeDeps) (origin, pin string) {
	if public, err := url.Parse(config.PublicOriginFromEnv()); err == nil && public.Hostname() != "" {
		if ip := net.ParseIP(public.Hostname()); public.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", ""
		}
	}
	return deps.tunnel.LocalBridge()
}
