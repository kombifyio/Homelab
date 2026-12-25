package routes

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
)

const (
	inventoryFGARelationAccessor = "accessor"
	inventoryFGARelationCaller   = "caller"
)

var errInventoryPolicyUnavailable = errors.New("inventory policy unavailable")

// InventoryRelationshipChecker is the narrow fail-closed relation check used
// by the Inventory application service. Auth0 FGA and OpenFGA clients satisfy
// it without leaking their SDK types into route or MCP contracts.
type InventoryRelationshipChecker interface {
	Check(context.Context, string, string, string) (bool, error)
}

type fgaInventoryPolicy struct {
	checker InventoryRelationshipChecker
}

// NewInventoryFGAPolicy composes signed edge entitlements with a relational
// FGA decision. Both gates must allow the requested action. A nil checker is
// retained as a fail-closed unavailable policy so callers cannot accidentally
// fall back to owner equality in SaaS.
func NewInventoryFGAPolicy(checker InventoryRelationshipChecker) InventoryPolicy {
	return fgaInventoryPolicy{checker: checker}
}

func (p fgaInventoryPolicy) AuthorizeInventory(ctx context.Context, authorization InventoryAuthorization) (InventoryDecision, error) {
	if strings.TrimSpace(authorization.TenantID) == "" || strings.TrimSpace(authorization.SubjectID) == "" {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	household := strings.TrimSpace(authorization.HouseholdOwnerID)
	if household != "" && !householdActionAllowed(authorization, household) {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	relation := inventoryFGARelationForAuthorization(authorization)
	object, err := inventoryFGAObject(authorization)
	if relation == "" || err != nil {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	if !inventorySignedEntitlementAllows(ctx, authorization.Action) {
		if authorization.OwnerVerified && household == "" &&
			tenantguard.PlanMissing(ctx, authorization.TenantID, authorization.SubjectID, inventoryEntitlementForAction(authorization.Action)) {
			return InventoryDecision{}, ErrInventoryPlanRequired
		}
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	if authorization.OwnerVerified && household == "" && authorization.Action == InventoryActionOperate &&
		strings.TrimSpace(authorization.ResourceType) == controlplane.InventoryReadTargetServer && strings.TrimSpace(authorization.ResourceID) != "" {
		// The owner of the server operates it on the signed grant alone.
		readScope, scopeErr := inventoryReadScopeForAuthorization(authorization)
		if scopeErr != nil {
			return InventoryDecision{}, ErrInventoryAccessDenied
		}
		return InventoryDecision{ReadScope: readScope}, nil
	}
	if p.checker == nil {
		return InventoryDecision{}, errInventoryPolicyUnavailable
	}
	allowed, err := p.checker.Check(
		ctx,
		"user:"+strings.TrimSpace(authorization.SubjectID),
		relation,
		object,
	)
	if err != nil {
		return InventoryDecision{}, fmt.Errorf("%w: FGA check: %v", errInventoryPolicyUnavailable, err)
	}
	if !allowed {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	if household != "" {
		// FGA confirmed the member's grant on the owner's objects; the rows
		// stay predicate-bound to that one owner.
		readScope, err := controlplane.NewOwnerInventoryReadScope(authorization.TenantID, household)
		if err != nil || !readScope.AuthorizesTarget(authorization.ResourceType, authorization.ResourceID) {
			return InventoryDecision{}, ErrInventoryAccessDenied
		}
		return InventoryDecision{ReadScope: readScope}, nil
	}
	readScope, err := inventoryReadScopeForAuthorization(authorization)
	if err != nil {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	return InventoryDecision{ReadScope: readScope}, nil
}

func inventoryReadScopeForAuthorization(authorization InventoryAuthorization) (controlplane.InventoryReadScope, error) {
	tenantID := strings.TrimSpace(authorization.TenantID)
	resourceType, resourceID := strings.TrimSpace(authorization.ResourceType), strings.TrimSpace(authorization.ResourceID)
	switch resourceType {
	case controlplane.InventoryReadTargetServer, controlplane.InventoryReadTargetService:
		return controlplane.NewTenantInventoryObjectReadScope(tenantID, resourceType, resourceID)
	case controlplane.InventoryReadTargetServerCollection, controlplane.InventoryReadTargetServiceCollection, controlplane.InventoryReadTargetTools:
		// A successful collection read relation does not implicitly grant every
		// owner's rows. Regular read/operate decisions stay SQL owner-scoped;
		// only the explicit admin relation can issue a tenant collection scope.
		//
		// That admin branch is unreachable today, and deliberately so:
		// inventoryFGARelationForAuthorization returns no relation for
		// InventoryActionAdmin, so the action is denied before it can reach
		// FGA (TestInventoryFGAPolicyRejectsRelationsMissingFromThePinnedModel).
		// The relation is not in the pinned authorization model, and failing
		// closed is the point. The branch stays as the shape this takes once
		// the model carries it — it is not dead code to delete.
		if authorization.Action != InventoryActionAdmin {
			return controlplane.NewOwnerInventoryReadScope(tenantID, authorization.SubjectID)
		}
		return controlplane.NewTenantInventoryCollectionReadScope(tenantID, resourceType)
	default:
		return controlplane.InventoryReadScope{}, controlplane.ErrInvalidInventoryReadScope
	}
}

func inventorySignedEntitlementAllows(ctx context.Context, action InventoryAction) bool {
	// Inventory is the one surface that intentionally accepts the server-owned
	// membership fallback beside Edge-signed grants (see
	// contextWithMembershipAuthorization); Edge-signed grants always win.
	entitlements, source, ok := middleware.AuthorizedEntitlementsFromContext(ctx)
	if !ok {
		return false
	}
	// A write or a cost-bearing provision needs the Edge-signed grant; the
	// membership fallback is claim-derived and stays limited to reads and
	// operate.
	if (action == InventoryActionWrite || action == InventoryActionProvision) && source != middleware.EntitlementSourceSignedEdge {
		return false
	}
	// The customer MCP baseline includes secret-free inventory reads. The
	// signed grant still requires the same tenant surface FGA decision and
	// does not admit any write, provision, operate or RIL-only action.
	if action == InventoryActionRead && source == middleware.EntitlementSourceSignedEdge && entitlements.Has("mcp.customer.access") {
		return true
	}
	required := inventoryEntitlementForAction(action)
	return required != "" && (entitlements.Has(required) || entitlements.Has(InventoryEntitlementAdmin))
}

func inventoryFGARelationForAuthorization(authorization InventoryAuthorization) string {
	switch authorization.Action {
	case InventoryActionRead, InventoryActionRILRead:
		return inventoryFGARelationAccessor
	case InventoryActionOperate, InventoryActionProvision:
		// Provision is operate with its own cost-bearing entitlement; the
		// pinned model has no separate relation for it.
		switch strings.TrimSpace(authorization.ResourceType) {
		case controlplane.InventoryReadTargetServer:
			if strings.TrimSpace(authorization.ResourceID) != "" {
				return inventoryFGARelationCaller
			}
		case controlplane.InventoryReadTargetTools:
			// A route-invoked MCP operate tool is gated like the homelab write:
			// the tools-surface `accessor` beside the signed operate
			// entitlement; the invoked route still enforces its own
			// per-resource ownership.
			return inventoryFGARelationAccessor
		}
		return ""
	case InventoryActionWrite:
		// The pinned model has no write relation. A server write needs the
		// per-server `caller` relation that already gates operate; the homelab
		// has no FGA type, so its rename needs the tools-surface `accessor`
		// beside the signed write entitlement and the owner-bound store write.
		switch strings.TrimSpace(authorization.ResourceType) {
		case controlplane.InventoryReadTargetServer:
			if strings.TrimSpace(authorization.ResourceID) != "" {
				return inventoryFGARelationCaller
			}
		case controlplane.InventoryReadTargetTools:
			return inventoryFGARelationAccessor
		}
		return ""
	default:
		return ""
	}
}

func inventoryFGAObject(authorization InventoryAuthorization) (string, error) {
	tenantID := inventoryFGATenantSegment(authorization.TenantID)
	resourceID := strings.TrimSpace(authorization.ResourceID)
	if authorization.Action == InventoryActionRead || authorization.Action == InventoryActionRILRead {
		switch strings.TrimSpace(authorization.ResourceType) {
		case controlplane.InventoryReadTargetServer, controlplane.InventoryReadTargetServerCollection:
			return "surface:" + tenantID + "/inventory/servers", nil
		case controlplane.InventoryReadTargetService, controlplane.InventoryReadTargetServiceCollection:
			return "surface:" + tenantID + "/inventory/services", nil
		case controlplane.InventoryReadTargetTools:
			return "surface:" + tenantID + "/inventory/tools", nil
		default:
			return "", ErrInventoryAccessDenied
		}
	}
	mutation := authorization.Action == InventoryActionWrite || authorization.Action == InventoryActionOperate || authorization.Action == InventoryActionProvision
	if !mutation {
		return "", ErrInventoryAccessDenied
	}
	if strings.TrimSpace(authorization.ResourceType) == controlplane.InventoryReadTargetTools {
		return "surface:" + tenantID + "/inventory/tools", nil
	}
	switch strings.TrimSpace(authorization.ResourceType) {
	case controlplane.InventoryReadTargetServer:
		if resourceID == "" {
			return "", ErrInventoryAccessDenied
		}
		return "server:" + tenantID + "/" + resourceID, nil
	default:
		return "", ErrInventoryAccessDenied
	}
}

// inventoryFGATenantSegment preserves existing organization tuple IDs while
// encoding personal tenant IDs whose colon would otherwise be parsed as a
// second FGA type separator. The encoding is deterministic and reversible,
// without leaking the raw subject into the object identifier.
func inventoryFGATenantSegment(tenantID string) string {
	tenantID = strings.TrimSpace(tenantID)
	if !strings.ContainsAny(tenantID, ":#") {
		return tenantID
	}
	return "b64_" + base64.RawURLEncoding.EncodeToString([]byte(tenantID))
}

// householdOwnerHeader names the owner whose homelab a household member
// views or operates. It is a selector only: access still requires the FGA
// grant Administration projects for the member on that owner's objects.
const householdOwnerHeader = "X-Kombify-Household-Owner"

func householdOwnerFromEvent(e *httpx.Event) string {
	if e == nil || e.Request == nil {
		return ""
	}
	return strings.TrimSpace(e.Request.Header.Get(householdOwnerHeader))
}

func validHouseholdOwnerSubject(subject string) bool {
	if subject == "" || len(subject) > 255 {
		return false
	}
	for _, r := range subject {
		if r <= ' ' || r == 0x7f || r == '#' {
			return false
		}
	}
	return true
}

// householdOwnerTenantID is the owner's personal tenant (the Gateway "usr:"
// namespace), the same id the owner's own requests resolve to.
func householdOwnerTenantID(ownerSubject string) string {
	return "usr:" + strings.TrimSpace(ownerSubject)
}

// householdActionAllowed limits delegation to seeing the owner's servers and
// operating one named server; provisioning, writes, admin and RIL stay
// owner-only, and the tenant must be exactly the named owner's personal one.
func householdActionAllowed(authorization InventoryAuthorization, household string) bool {
	if strings.TrimSpace(authorization.TenantID) != householdOwnerTenantID(household) {
		return false
	}
	switch authorization.Action {
	case InventoryActionRead:
		return strings.TrimSpace(authorization.ResourceType) != controlplane.InventoryReadTargetTools
	case InventoryActionOperate:
		return strings.TrimSpace(authorization.ResourceType) == controlplane.InventoryReadTargetServer
	default:
		return false
	}
}
