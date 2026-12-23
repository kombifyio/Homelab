package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// IsModernStack reports a Modern Homelab. Its later desired-state changes run
// as one Modern rollout (DispatchModernChange), never as Advanced change sets
// per node: the Cloud member holds no Owner key and no Advanced trust.
func (o *Orchestrator) IsModernStack(ctx context.Context, tenantID, ownerID, stackID string) (bool, error) {
	if o == nil {
		return false, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return false, err
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID {
		return false, ErrStackKitLifecycleUnavailable
	}
	kit := strings.TrimSpace(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)))
	return strings.EqualFold(kit, modernHomelabKit), nil
}

// DispatchModernChange enqueues the Modern rollout of the saved candidate for
// an accepted wizard change. The job id derives from the wizard run, so a
// retry with the same Idempotency-Key finds the same job.
func (o *Orchestrator) DispatchModernChange(ctx context.Context, tenantID, ownerID, stackID string, change jobs.ModernChange) (string, error) {
	if err := change.Validate(); err != nil {
		return "", err
	}
	if o == nil {
		return "", errors.New("the orchestrator is not available")
	}
	return o.DeployStackWithOptions(stackID, ProvisionStackOptions{
		RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID,
		IdempotencyKey: modernChangeIdempotencyKey(change.RunID), modernChange: &change,
	})
}

// ModernChangeJobID is the job id DispatchModernChange gives the change of
// wizard run runID.
func (o *Orchestrator) ModernChangeJobID(ctx context.Context, tenantID, ownerID, stackID, runID string) (string, error) {
	if o == nil {
		return "", errors.New("the orchestrator is not available")
	}
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return "", err
	}
	idempotency, err := newDeployIdempotency(stack, modernChangeIdempotencyKey(runID))
	if err != nil {
		return "", err
	}
	return idempotency.jobID, nil
}

func modernChangeIdempotencyKey(runID string) string { return "modern-change-" + runID }

// ErrModernChangeUnfinished refuses a deploy of a Modern Homelab while the
// last change failed and is not the change this deploy retries.
var ErrModernChangeUnfinished = errors.New("modern_change_unfinished: the last change of this homelab must be finished first")

// ModernChangeUnfinished reports a Modern stack whose latest deploy carried a
// later change and did not complete. Such a change may have retired
// applications on one server and not the other, and only its own rollout,
// finished by its retry, knows which; no other change may start before it. A
// homelab whose first setup failed has no such deploy and stays correctable.
func (o *Orchestrator) ModernChangeUnfinished(ctx context.Context, tenantID, ownerID, stackID string) (bool, error) {
	if o == nil {
		return false, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return false, err
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID {
		return false, ErrStackKitLifecycleUnavailable
	}
	change, err := o.unfinishedModernChange(ctx, stack)
	return change != nil, err
}

// unfinishedModernChange returns the change of a Modern stack's latest deploy
// when that deploy did not complete; nil for other kits and when the latest
// deploy completed or carried no change. Only the newest deploy counts, read
// directly: a StackKits update, a backup or any other job is no deploy and
// cannot hide it. A change that cannot be read counts as unfinished.
func (o *Orchestrator) unfinishedModernChange(ctx context.Context, stack *orchestratorStack) (*jobs.ModernChange, error) {
	kit := strings.TrimSpace(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)))
	if !strings.EqualFold(kit, modernHomelabKit) {
		return nil, nil
	}
	reader, ok := o.jobStore.(controlplane.LatestStackJobReader)
	if !ok || reader == nil {
		return nil, errors.New("the latest deploy of the homelab cannot be read")
	}
	latest, err := reader.LatestStackJobOfType(ctx, stack.tenantID, stack.id, persistentJobTypeDeploy)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if latest.State == string(jobs.JobStateCompleted) {
		return nil, nil
	}
	change, err := jobs.ModernChangeFromPayload(latest.Payload)
	if err != nil {
		return &jobs.ModernChange{}, nil
	}
	return change, nil
}

// refuseOtherDeployDuringModernChange lets a deploy start while a Modern change
// is unfinished only when it is the retry of that change. Every way in passes
// here: the owner's deploy, routing reconciliation, a recovery and a new change.
func (o *Orchestrator) refuseOtherDeployDuringModernChange(ctx context.Context, stack *orchestratorStack, opts ProvisionStackOptions) error {
	unfinished, err := o.unfinishedModernChange(ctx, stack)
	if err != nil {
		return fmt.Errorf("read the last change of the homelab: %w", err)
	}
	if unfinished == nil {
		return nil
	}
	if isRolloutRetry(opts) && opts.modernChange != nil && unfinished.RunID != "" && opts.modernChange.RunID == unfinished.RunID {
		return nil
	}
	return ErrModernChangeUnfinished
}
