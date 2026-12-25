package routes

import (
	"context"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
)

// InventoryAction names an authorization decision without coupling routes to
// a concrete entitlement or relational FGA backend.
type InventoryAction string

const (
	// InventoryActionRead allows secret-free inventory observation.
	InventoryActionRead InventoryAction = "read"
	// InventoryActionRILRead allows the tenant-safe RIL availability view.
	InventoryActionRILRead InventoryAction = "ril_read"
	// InventoryActionOperate allows access-context and runtime operations.
	InventoryActionOperate InventoryAction = "operate"
	// InventoryActionProvision allows cost-bearing runtime operations that can
	// order billed servers. It is authorized like operate but needs its own
	// signed capability, so a destructive-operations grant never implies spend.
	InventoryActionProvision InventoryAction = "provision"
	// InventoryActionWrite allows reversible owner-scoped control-plane writes
	// such as renaming a server or the homelab. A granted write is the mandate;
	// the call needs no separate confirmation (workspace decision 2026-09-25).
	InventoryActionWrite InventoryAction = "write"
	// InventoryActionTransfer allows changing the responsible owner.
	InventoryActionTransfer InventoryAction = "transfer"
	// InventoryActionAdmin allows administrative inventory actions.
	InventoryActionAdmin InventoryAction = "admin"

	// InventoryEntitlementRead is the signed capability for read decisions.
	InventoryEntitlementRead = "homelab.inventory.read"
	// InventoryEntitlementRILRead is the paid RIL baseline capability. It grants
	// only the dedicated RIL summary route, never the general inventory API.
	InventoryEntitlementRILRead = "homelab.ril.read"
	// InventoryEntitlementOperate is the signed capability for operate decisions.
	InventoryEntitlementOperate = tenantguard.ChangeEntitlement
	// InventoryEntitlementProvision is the signed capability for cost-bearing
	// provision decisions.
	InventoryEntitlementProvision = "homelab.inventory.provision"
	// InventoryEntitlementWrite is the signed capability for write decisions.
	InventoryEntitlementWrite = "homelab.inventory.write"
	// InventoryEntitlementTransfer is the signed capability for transfer decisions.
	InventoryEntitlementTransfer = "homelab.inventory.transfer"
	// InventoryEntitlementAdmin is the signed capability that covers every action.
	InventoryEntitlementAdmin = "homelab.inventory.admin"
)

// ErrInventoryAccessDenied is returned for a definitive policy denial.
var ErrInventoryAccessDenied = tenantguard.ErrAccessDenied

// ErrInventoryPlanRequired is the denial of a server's own owner who lacks
// nothing but the plan. Every other caller keeps ErrInventoryAccessDenied.
var ErrInventoryPlanRequired = fmt.Errorf("%w: %w", ErrInventoryAccessDenied, tenantguard.ErrPlanRequired)

// InventoryAuthorization is the normalized subject, resource, and action sent
// to the injected policy for both REST and MCP calls.
type InventoryAuthorization struct {
	TenantID  string
	SubjectID string
	// HouseholdOwnerID names the owner whose homelab a household member acts
	// on; TenantID is that owner's personal tenant. Empty for everyone else.
	HouseholdOwnerID string
	ResourceType     string
	ResourceID       string
	Action           InventoryAction
	// OwnerVerified is set only by the server side, after an owner-scoped store
	// read confirmed that SubjectID owns the server in TenantID. A SaaS policy
	// then needs no per-server relationship grant for the owner's own server:
	// nothing provisions one, and ownership is the owner's right. Delegated
	// callers (household members, agents) never carry it and keep the grant.
	OwnerVerified bool
}

// InventoryDecision carries the immutable store scope produced by the policy.
// Application callers cannot provide or widen this scope themselves.
type InventoryDecision struct {
	ReadScope controlplane.InventoryReadScope
}

// InventoryPolicy is the shared authorization seam used by both REST and MCP.
// Hosted deployments compose signed entitlements with relational FGA; the
// owner-only implementation is reserved for self-hosted deployments, with one
// deliberate exception: the membership-verified Cloud Overview summary reads
// the owner's own collections (ownerInventoryReadPolicy).
type InventoryPolicy interface {
	AuthorizeInventory(ctx context.Context, authorization InventoryAuthorization) (InventoryDecision, error)
}

// InventoryPolicyFunc adapts a function into an InventoryPolicy.
type InventoryPolicyFunc func(context.Context, InventoryAuthorization) (InventoryDecision, error)

// AuthorizeInventory delegates the policy decision to fn.
func (fn InventoryPolicyFunc) AuthorizeInventory(ctx context.Context, authorization InventoryAuthorization) (InventoryDecision, error) {
	return fn(ctx, authorization)
}

type selfHostedInventoryPolicy struct{}

// NewSelfHostedInventoryPolicy returns the owner-scoped policy for an explicit
// self-hosted deployment. It must not be used as a hosted FGA fallback (the
// Cloud Overview's owner read is a separate, collection-only policy behind a
// verified membership).
func NewSelfHostedInventoryPolicy() InventoryPolicy {
	return selfHostedInventoryPolicy{}
}

func (selfHostedInventoryPolicy) AuthorizeInventory(_ context.Context, authorization InventoryAuthorization) (InventoryDecision, error) {
	if strings.TrimSpace(authorization.TenantID) == "" || strings.TrimSpace(authorization.SubjectID) == "" {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	if inventoryEntitlementForAction(authorization.Action) == "" || authorization.HouseholdOwnerID != "" {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	readScope, err := controlplane.NewOwnerInventoryReadScope(authorization.TenantID, authorization.SubjectID)
	if err != nil || !readScope.AuthorizesTarget(authorization.ResourceType, authorization.ResourceID) {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	return InventoryDecision{ReadScope: readScope}, nil
}

func inventoryEntitlementForAction(action InventoryAction) string {
	switch action {
	case InventoryActionRead:
		return InventoryEntitlementRead
	case InventoryActionRILRead:
		return InventoryEntitlementRILRead
	case InventoryActionOperate:
		return InventoryEntitlementOperate
	case InventoryActionProvision:
		return InventoryEntitlementProvision
	case InventoryActionWrite:
		return InventoryEntitlementWrite
	case InventoryActionTransfer:
		return InventoryEntitlementTransfer
	case InventoryActionAdmin:
		return InventoryEntitlementAdmin
	default:
		return ""
	}
}

type denyInventoryPolicy struct{}

func (denyInventoryPolicy) AuthorizeInventory(context.Context, InventoryAuthorization) (InventoryDecision, error) {
	return InventoryDecision{}, ErrInventoryAccessDenied
}
