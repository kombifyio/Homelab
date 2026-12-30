package homeassistant

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/kombifyio/homelab/internal/managedstackkit"
	"github.com/kombifyio/stackkits/contracts/runtimeexecutor"
)

// OwnerBinding is retained during authenticated enrollment of the exact
// CLI-validated target. Hashes are not learned from an incoming operation.
type OwnerBinding struct {
	OwnerID, RecoveryBindingRef       string
	TenantID, StackID, RuntimeAgentID string
	Target                            runtimeexecutor.RuntimeTarget
	Health                            []runtimeexecutor.HealthTarget
	Instance                          *InstanceBinding
}

type OwnerOperations struct {
	Enrollments *EnrollmentStore
	Bindings    []OwnerBinding
	Fallback    interface {
		Execute(context.Context, managedstackkit.OperationsRequest) (runtimeexecutor.ExecutionOutcome, error)
	}
}

func (o *OwnerOperations) Execute(ctx context.Context, input managedstackkit.OperationsRequest) (runtimeexecutor.ExecutionOutcome, error) {
	empty := runtimeexecutor.ExecutionOutcome{}
	r := input.Request
	if err := r.Validate(); err != nil {
		return empty, err
	}
	if len(r.RuntimeTargets) != 1 {
		return empty, ErrUnauthorized
	}
	t := r.RuntimeTargets[0]
	if t.ProviderRef != "stackkits-home-assistant-appliance" {
		if o.Fallback != nil {
			return o.Fallback.Execute(ctx, input)
		}
		return empty, ErrUnauthorized
	}
	return o.executeAppliance(ctx, input, t)
}

// executeAppliance reconciles the baseline of the one enrolled Home Assistant
// instance the request names and reports what was observed there.
func (o *OwnerOperations) executeAppliance(ctx context.Context, input managedstackkit.OperationsRequest, t runtimeexecutor.RuntimeTarget) (runtimeexecutor.ExecutionOutcome, error) {
	empty := runtimeexecutor.ExecutionOutcome{}
	r := input.Request
	binding, err := o.retainedBinding(input, t)
	if err != nil {
		return empty, err
	}
	if binding != nil {
		// Disconnected here, an observed operator-file entry fails closed: DB-backed
		// observed tokens are no longer permitted to stand in for it.
		if err = o.Enrollments.Admit(ctx, binding); err != nil {
			return empty, err
		}
	}
	i, err := admittedInstance(r, t)
	if err != nil {
		return empty, err
	}
	if binding == nil && o.Enrollments != nil {
		binding, err = o.Enrollments.Resolve(ctx, input, i.InstanceOrigin, i.ManagementScope)
		if err != nil {
			return empty, err
		}
		defer binding.Instance.Core.Close()
		if binding.Instance.Supervisor != nil {
			defer binding.Instance.Supervisor.Close()
		}
	}
	if binding == nil || binding.Instance == nil || i.InstanceOrigin != binding.Instance.Origin || i.ManagementScope != binding.Instance.ManagementScope {
		return empty, ErrUnauthorized
	}
	observation, err := binding.Instance.ReconcileBaseline(ctx)
	if err != nil {
		if errors.Is(err, ErrVersionUnsupported) {
			return empty, managedstackkit.RejectConflict(ReasonVersionUnsupported, false, UnsupportedVersionMessage, err)
		}
		return empty, err
	}
	for _, gap := range observation.Gaps {
		if gap != "companion_connector_authorization" {
			return empty, errors.New("home Assistant baseline requires authenticated TLS access and verified off-instance recovery")
		}
	}
	raw, _ := json.Marshal(observation)
	return observedOutcome(r, t, raw)
}

// retainedBinding returns the one retained binding of the exact target, nil
// when there is none, and refuses an ambiguous match.
func (o *OwnerOperations) retainedBinding(input managedstackkit.OperationsRequest, t runtimeexecutor.RuntimeTarget) (*OwnerBinding, error) {
	var binding *OwnerBinding
	for i := range o.Bindings {
		b := &o.Bindings[i]
		if b.TenantID == input.TenantID && b.StackID == input.StackID && b.RuntimeAgentID == input.RuntimeAgentID && reflect.DeepEqual(b.Target, t) && reflect.DeepEqual(b.Health, input.Request.HealthTargets) {
			if binding != nil {
				return nil, ErrUnauthorized
			}
			binding = b
		}
	}
	return binding, nil
}
