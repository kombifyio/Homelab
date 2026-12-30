package nodeproof

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type proofDigests struct{ effect, receipt, lease string }

func verifyBindings(command *agentpb.StackKitCommand, id Identity, now time.Time, l lease, c claim, r receipt, f effect, digests proofDigests) (time.Time, error) {
	n := now.Unix()
	// The lease names exactly one executor-bound primitive with its own grant
	// scope; only that primitive's Guard operations are admitted (the effect
	// selects the exact one below).
	profile, known := primitives.Lookup(l.PrimitiveID)
	if !known || l.Scope != profile.GrantScope || !profile.AdmitsGuardOperation(command.Operation) {
		return time.Time{}, fmt.Errorf("lease authority invalid")
	}
	if !validLease(l, n) {
		return time.Time{}, fmt.Errorf("lease authority invalid")
	}
	if err := validateClaim(c, l, command.CommandId, c.Fence, digests.lease, n); err != nil {
		return time.Time{}, err
	}
	if c.EffectDigest != digests.effect || c.ReceiptDigest != digests.receipt {
		return time.Time{}, fmt.Errorf("claim evidence mismatch")
	}

	if !validDecision(r, now, l, digests, profile) {
		return time.Time{}, fmt.Errorf("decision binding invalid")
	}
	if !validEffect(f, l, profile) {
		return time.Time{}, fmt.Errorf("effect binding invalid")
	}
	if err := bindEffectToCommand(profile, f, command, id); err != nil {
		return time.Time{}, err
	}
	if !matchesIdentity(l, id, c, f) {
		return time.Time{}, fmt.Errorf("local identity mismatch")
	}
	return time.Unix(c.Exp, 0).UTC(), nil
}

func validLease(l lease, n int64) bool {
	return l.SchemaVersion == "kombify.ril-execution-lease.v1" &&
		l.Iss == "kombify-gateway" &&
		l.Aud == "stackkits" &&
		l.Purpose == "ril-execution" &&
		l.Executor == "homelab" &&
		l.Iat > 0 &&
		l.Nbf >= l.Iat &&
		l.Nbf <= n &&
		l.Exp > n &&
		l.Exp-l.Iat <= 900 &&
		validLeaseReferences(l)
}

func validLeaseReferences(l lease) bool {
	return l.CardRevision >= 1 &&
		l.LifecycleRevision >= 1 &&
		stableID.MatchString(l.LeaseID) &&
		stableID.MatchString(l.OperationID) &&
		stableID.MatchString(l.DecisionID) &&
		stableID.MatchString(l.CardID) &&
		shaDigest.MatchString(l.EffectDigest) &&
		shaDigest.MatchString(l.ReceiptDigest) &&
		l.Requester.ID != "" &&
		(l.Requester.Kind == "service" || l.Requester.Kind == "agent_instance")
}

func validDecision(r receipt, now time.Time, l lease, digests proofDigests, profile primitives.Profile) bool {
	issuedAt, issuedErr := time.Parse(time.RFC3339Nano, r.IssuedAt)
	return issuedErr == nil &&
		!issuedAt.After(now) &&
		stableID.MatchString(r.ReceiptID) &&
		l.EffectDigest == digests.effect &&
		l.ReceiptDigest == digests.receipt &&
		r.DecisionID == l.DecisionID &&
		r.OperationID == l.OperationID &&
		r.Outcome == "allowed" &&
		r.OptionKind == "allow_once" &&
		r.Lifetime.Scope == "once" &&
		equipmentAnswer(r, profile) &&
		shaDigest.MatchString(r.IntentDigest)
}

func validEffect(f effect, l lease, profile primitives.Profile) bool {
	return f.SchemaVersion == "kombify.ril-effect.v1" &&
		f.Audience == "stackkits" &&
		f.OperationID == l.OperationID &&
		f.CardID == l.CardID &&
		f.CardRevision == l.CardRevision &&
		f.Primitive.ID == profile.ID &&
		f.Primitive.OperationClass == profile.OperationClass &&
		shaDigest.MatchString(f.Primitive.ContractHash) &&
		shaDigest.MatchString(f.ResolvedPlanHash)
}

func matchesIdentity(l lease, id Identity, c claim, f effect) bool {
	return l.TenantID == id.TenantID &&
		l.ServerID == id.ServerID &&
		l.OwnerSubject != "" &&
		l.StackID != "" &&
		(id.OwnerID == "" || l.OwnerSubject == id.OwnerID) &&
		(id.StackID == "" || l.StackID == id.StackID) &&
		matchesLeaseIdentity(l, c, f)
}

func matchesLeaseIdentity(l lease, c claim, f effect) bool {
	return c.TenantID == l.TenantID &&
		c.OwnerSubject == l.OwnerSubject &&
		c.ServerID == l.ServerID &&
		c.StackID == l.StackID &&
		f.TenantID == l.TenantID &&
		f.OwnerSubject == l.OwnerSubject &&
		f.ServerID == l.ServerID &&
		f.StackID == l.StackID
}

// equipmentAnswer is the one admitted Decision answer for an executor-bound
// primitive: the acting agent's equipment policy for exactly this primitive's
// grant scope (D-2026-10-23-06). A person answer is not accepted.
func equipmentAnswer(r receipt, profile primitives.Profile) bool {
	return r.AnsweredBy.Kind == "policy" && r.AnsweredBy.ID == profile.EquipmentPolicyID() && r.Assurance == "L0" && r.Surface == "equipment"
}

// effectInputs decodes the effect inputs strictly into the shared contract
// shape; every input must be a required opaque reference.
func effectInputs(raw []json.RawMessage) ([]rilaction.Input, error) {
	if raw == nil {
		return nil, fmt.Errorf("effect binding invalid")
	}
	out := make([]rilaction.Input, 0, len(raw))
	for _, item := range raw {
		var in effectInput
		if strict(item, &in) != nil {
			return nil, fmt.Errorf("effect binding invalid")
		}
		out = append(out, rilaction.Input{ID: in.ID, Type: rilaction.InputType(in.Type), OpaqueRef: in.OpaqueRef})
	}
	return out, nil
}

// bindEffectToCommand checks the effect target and inputs exactly against
// the primitive profile and binds them to the typed command and the locally
// enrolled identity, so one primitive's proof never admits another command.
func bindEffectToCommand(profile primitives.Profile, f effect, command *agentpb.StackKitCommand, id Identity) error {
	inputs, err := effectInputs(f.Inputs)
	if err != nil {
		return err
	}
	target := rilaction.TargetBinding{Scope: rilaction.TargetScope(f.Target.Scope), SiteRef: f.Target.SiteRef, NodeRef: f.Target.NodeRef, ModuleInstanceRef: f.Target.ModuleInstanceRef, RuntimeInstanceRef: f.Target.RuntimeInstanceRef, ExecutionChannelRef: f.Target.ExecutionChannelRef}
	if !profile.Admits(target, inputs) {
		return fmt.Errorf("effect binding invalid")
	}
	if err := validateEffectTarget(profile, f, command); err != nil {
		return err
	}
	// The effect selects the one typed command: application control for an
	// adopted application (application-ref), otherwise the profile's Guard
	// operation.
	if command.Operation != profile.GuardOperationFor(inputs) {
		return fmt.Errorf("command binding invalid")
	}
	return validateCommandInputs(profile, f, command, id, inputs)
}

func validateEffectTarget(profile primitives.Profile, f effect, command *agentpb.StackKitCommand) error {
	t := f.Target
	switch profile.TargetScope {
	case rilaction.TargetScopeStack:
		if t.SiteRef != "" || t.NodeRef != "" || t.ModuleInstanceRef != "" || t.RuntimeInstanceRef != "" || t.ExecutionChannelRef != "" {
			return fmt.Errorf("effect binding invalid")
		}
	case rilaction.TargetScopeRuntimeInstance:
		return validateRuntimeTarget(f, command)
	case rilaction.TargetScopeModuleInstance:
		return validateModuleTarget(f)
	default:
		return fmt.Errorf("effect target invalid")
	}
	return nil
}

func validateRuntimeTarget(f effect, command *agentpb.StackKitCommand) error {
	t := f.Target
	// The node ref is the one the typed service command addresses; the
	// worker id (runtime instance == execution channel) is admitted by
	// Homelab against its current inventory.
	if !stableID.MatchString(t.SiteRef) || !stableID.MatchString(t.NodeRef) || !stableID.MatchString(t.RuntimeInstanceRef) || !stableID.MatchString(t.ExecutionChannelRef) || t.ModuleInstanceRef != "" ||
		t.RuntimeInstanceRef != t.ExecutionChannelRef || t.SiteRef != f.ServerID || t.NodeRef != command.LocalNodeRef {
		return fmt.Errorf("effect target invalid")
	}
	return nil
}

func validateModuleTarget(f effect) error {
	t := f.Target
	if !stableID.MatchString(t.SiteRef) || !stableID.MatchString(t.ModuleInstanceRef) || t.NodeRef != "" || t.RuntimeInstanceRef != "" || t.ExecutionChannelRef != "" ||
		t.SiteRef != f.ServerID {
		return fmt.Errorf("effect target invalid")
	}
	return nil
}

func validateCommandInputs(profile primitives.Profile, f effect, command *agentpb.StackKitCommand, id Identity, inputs []rilaction.Input) error {
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		if f.ResolvedPlanHash != command.ExpectedPlanHash {
			return fmt.Errorf("command binding invalid")
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START, agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		return validateServiceInputs(f, command, inputs)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL:
		return validateApplicationInputs(profile, command, inputs)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return validateUpgradeInputs(command, inputs)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION, agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION:
		return validateHostInputs(profile, command, inputs)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS, agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		return validateBackupInputs(f, id, inputs)
	default:
		return fmt.Errorf("command binding invalid")
	}
	return nil
}

func validateServiceInputs(f effect, command *agentpb.StackKitCommand, inputs []rilaction.Input) error {
	service := primitives.InputValue(inputs, primitives.InputRuntimeInstanceRef)
	if !serviceKeyValue.MatchString(service) || command.ServiceKey != service {
		return fmt.Errorf("command binding invalid")
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART &&
		command.ExpectedPlanHash != "" && f.ResolvedPlanHash != command.ExpectedPlanHash {
		return fmt.Errorf("command binding invalid")
	}
	return nil
}

func validateApplicationInputs(profile primitives.Profile, command *agentpb.StackKitCommand, inputs []rilaction.Input) error {
	// The adopted application's exact container and the primitive's
	// own power action. The runtime-instance-ref is Homelab's
	// inventory reference of that application, which no node command
	// field carries.
	container := primitives.InputValue(inputs, primitives.InputApplicationRef)
	if !containerValue.MatchString(container) || command.ApplicationContainerId != container ||
		profile.ApplicationAction == "" || command.ApplicationAction != profile.ApplicationAction {
		return fmt.Errorf("command binding invalid")
	}
	return nil
}

func validateUpgradeInputs(command *agentpb.StackKitCommand, inputs []rilaction.Input) error {
	service := primitives.InputValue(inputs, primitives.InputRuntimeInstanceRef)
	release := primitives.InputValue(inputs, primitives.InputTargetReleaseRef)
	if !serviceKeyValue.MatchString(service) || !releaseValue.MatchString(release) || command.TargetRelease != release || command.DryRun {
		return fmt.Errorf("command binding invalid")
	}
	return nil
}

func validateHostInputs(profile primitives.Profile, command *agentpb.StackKitCommand, inputs []rilaction.Input) error {
	// A host primitive binds exactly one verb and one object: the
	// command's host target is the effect's host-container-ref or
	// host-unit-ref value and its action the primitive's own verb. A
	// protected unit or container is refused here as well as by the
	// control plane and again by the Guard before it acts.
	object := primitives.InputValue(inputs, profile.HostInput())
	valid := stackkitcommand.ValidHostContainerRef(object) && !stackkitcommand.ProtectedHostContainer(object)
	if profile.HostObject == "unit" {
		valid = stackkitcommand.ValidHostUnit(object) && !stackkitcommand.ProtectedHostUnit(object)
	}
	if !profile.IsHost() || !valid || command.HostTarget != object || command.HostAction != profile.HostAction || command.OwnerApproved {
		return fmt.Errorf("command binding invalid")
	}
	return nil
}

func validateBackupInputs(f effect, id Identity, inputs []rilaction.Input) error {
	stack := primitives.InputValue(inputs, primitives.InputBackupContractRef)
	if !stableID.MatchString(stack) || id.StackID == "" || stack != id.StackID || stack != f.StackID || f.Target.ModuleInstanceRef != "backup."+stack {
		return fmt.Errorf("command binding invalid")
	}
	return nil
}

func validateClaim(c claim, l lease, executionID, fence, leaseDigest string, now int64) error {
	if !validClaimWindow(c, l, now) || !claimMatchesLease(c, l, executionID, fence, leaseDigest) {
		return fmt.Errorf("claim authority invalid")
	}
	return nil
}

func validClaimWindow(c claim, l lease, now int64) bool {
	return c.SchemaVersion == "kombify.ril-execution-claim.v1" &&
		c.Iss == "kombify-gateway" &&
		c.Aud == "stackkits" &&
		c.Purpose == "ril-execution-claim" &&
		c.Iat > 0 &&
		c.Iat >= l.Nbf &&
		c.Iat <= now &&
		c.Exp > now &&
		c.Exp-c.Iat <= 30 &&
		c.Exp <= l.Exp &&
		c.Exp <= c.RuntimeLeaseExpiresAt
}

func claimMatchesLease(c claim, l lease, executionID, fence, leaseDigest string) bool {
	return stableID.MatchString(c.Fence) &&
		c.Fence == fence &&
		c.ExecutionID == executionID &&
		c.DecisionID == l.DecisionID &&
		c.LeaseID == l.LeaseID &&
		c.LifecycleRevision == l.LifecycleRevision &&
		c.EffectDigest == l.EffectDigest &&
		c.ReceiptDigest == l.ReceiptDigest &&
		c.LeaseDigest == leaseDigest &&
		c.TenantID == l.TenantID &&
		c.OwnerSubject == l.OwnerSubject &&
		c.ServerID == l.ServerID &&
		c.StackID == l.StackID
}
