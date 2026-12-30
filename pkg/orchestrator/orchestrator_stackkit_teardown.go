package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

func (o *Orchestrator) localStackKitTeardownNodeBindings(ctx context.Context, stack *orchestratorStack, stackKit string) ([]jobs.LocalStackKitTeardownNodeBinding, error) {
	approved, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return nil, err
	}
	bindings := make([]jobs.LocalStackKitTeardownNodeBinding, 0, len(approved))
	for _, binding := range approved {
		// Old approved workers can predate exact server custody. They are not
		// teardown authority; a required node without a complete binding fails
		// closed when the Apply placements are partitioned below.
		if binding.NodeRef == "" || binding.ServerID == "" || binding.AgentID == "" {
			continue
		}
		// Apply recorded its port claims under the kit's own node ref; the host
		// name is only how the agent is known. Resolve the node the way dispatch
		// does, and treat an agent whose node the kit cannot resolve as no
		// custody at all (the partitioning of the Apply placements then fails
		// closed).
		nodeRef, nodeErr := jobs.StackKitNodeRefForAgent(stackKit, binding.NodeRef)
		if nodeErr != nil {
			continue
		}
		bindings = append(bindings, jobs.LocalStackKitTeardownNodeBinding{
			NodeRef: nodeRef, ServerID: binding.ServerID, AgentID: binding.AgentID,
		})
	}
	return bindings, nil
}

// teardownApplyJobScanLimit bounds the job history read to find the latest
// successful Apply of a stack.
const teardownApplyJobScanLimit = 500

// teardownRuntimeSummary is the document the local teardown authority reads
// the applied workloads and the kit from. The stack's own runtime summary is
// replaced by the result of every failed job (a failed upgrade is enough) and
// by every later deploy, so it can lose the Apply outputs of the last
// successful rollout. The outputs therefore come from the latest successful
// apply or deploy result of the stack; the stored summary only supplies what
// that result does not carry. An app added or removed since then changed the
// Apply on the node without a new rollout, so a newer state the node reported
// itself replaces the rollout's. A stack with no successful Apply keeps its
// stored summary, and the authority then refuses it for having no applied
// workloads.
func (o *Orchestrator) teardownRuntimeSummary(ctx context.Context, stack *orchestratorStack) (map[string]any, error) {
	summary := make(map[string]any, len(stack.runtimeSummary)+2)
	for key, value := range stack.runtimeSummary {
		summary[key] = value
	}
	latest, observed, err := o.latestRecordedApply(ctx, stack.tenantID, stack.id)
	if err != nil {
		return nil, err
	}
	if latest != nil {
		summary[stackKitOutputKey] = latest.Result[stackKitOutputKey]
		// The generation hash belongs to the rollout the outputs come from; a stored value of
		// another rollout is never mixed in, so a result without one leaves it unset.
		if hash, ok := latest.Result[jobs.RuntimeListenerPlanHashResultField]; ok {
			summary[jobs.RuntimeListenerPlanHashResultField] = hash
		} else {
			delete(summary, jobs.RuntimeListenerPlanHashResultField)
		}
		if observed != nil {
			// The port claims stay those of the rollout. One without its own
			// generation hash claimed them under the plan it applied.
			if _, ok := summary[jobs.RuntimeListenerPlanHashResultField]; !ok {
				outputs, _ := latest.Result[stackKitOutputKey].(map[string]any)
				apply, _ := outputs["apply"].(map[string]any)
				summary[jobs.RuntimeListenerPlanHashResultField] = apply["planHash"]
			}
			summary[stackKitOutputKey] = map[string]any{"apply": observed}
		}
	}
	if strings.TrimSpace(stringFromAny(summary[runtimeFieldStackKitRef])) == "" {
		kit := ""
		if latest != nil {
			kit = stringFromAny(latest.Result[runtimeFieldStackKitRef])
		}
		summary[runtimeFieldStackKitRef] = firstNonEmptyString(kit, stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack))
	}
	return summary, nil
}

// latestRecordedApply is the stack's newest job that recorded an Apply of its
// workloads, or nil when none did, and the newest Apply the node itself reported
// after that job, or nil when there is none.
func (o *Orchestrator) latestRecordedApply(ctx context.Context, tenantID, stackID string) (*controlplane.Job, map[string]any, error) {
	if o.jobStore == nil {
		return nil, nil, nil
	}
	history, err := o.jobStore.ListJobsByStack(ctx, tenantID, stackID, teardownApplyJobScanLimit)
	if err != nil {
		return nil, nil, fmt.Errorf("read the jobs of stack %s: %w", stackID, err)
	}
	var latest *controlplane.Job
	var latestAt time.Time
	for i := range history {
		if !recordedStackKitApply(&history[i]) {
			continue
		}
		if at := jobFinishedAt(&history[i]); latest == nil || at.After(latestAt) {
			latest, latestAt = &history[i], at
		}
	}
	if latest == nil {
		return nil, nil, nil
	}
	outputs, _ := latest.Result[stackKitOutputKey].(map[string]any)
	recorded, _ := outputs["apply"].(map[string]any)
	var observed map[string]any
	for i := range history {
		job := &history[i]
		if job.Type != string(jobs.JobTypeStackKitLifecycle) || !strings.EqualFold(strings.TrimSpace(job.State), string(jobs.JobStateCompleted)) {
			continue
		}
		at := jobFinishedAt(job)
		if !at.After(latestAt) {
			continue
		}
		// A report of another node, such as a Modern Homelab's Cloud, says
		// nothing about the servers this rollout applied.
		if apply := jobs.ObservedApply(job.Result); apply != nil && applyCoversNodes(apply, recorded) {
			observed, latestAt = apply, at
		}
	}
	return latest, observed, nil
}

// applyCoversNodes reports whether apply placed a workload on every node on
// which recorded placed one.
func applyCoversNodes(apply, recorded map[string]any) bool {
	nodes := appliedNodeRefs(apply)
	for node := range appliedNodeRefs(recorded) {
		if !nodes[node] {
			return false
		}
	}
	return true
}

func appliedNodeRefs(apply map[string]any) map[string]bool {
	nodes := map[string]bool{}
	workloads, _ := apply["appliedWorkloads"].([]any)
	for _, item := range workloads {
		workload, _ := item.(map[string]any)
		placements, _ := workload["placements"].([]any)
		for _, entry := range placements {
			placement, _ := entry.(map[string]any)
			nodes[stringFromAny(placement["nodeRef"])] = true
		}
	}
	return nodes
}

// recordedStackKitApply reports whether a job's result carries an Apply that
// the server finished. A failed Modern rollout that applied Home is Home's
// newest Apply.
func recordedStackKitApply(job *controlplane.Job) bool {
	return successfulStackKitApply(job) || modernApplyRecorded(job)
}

// successfulStackKitApply reports whether a job is a completed deploy or typed
// lifecycle job whose result carries the applied workloads of an Apply.
func successfulStackKitApply(job *controlplane.Job) bool {
	if !strings.EqualFold(strings.TrimSpace(job.State), string(jobs.JobStateCompleted)) {
		return false
	}
	if job.Type != string(jobs.JobTypeDeploy) && job.Type != string(jobs.JobTypeStackKitLifecycle) {
		return false
	}
	outputs, _ := job.Result[stackKitOutputKey].(map[string]any)
	apply, _ := outputs["apply"].(map[string]any)
	workloads, _ := apply["appliedWorkloads"].([]any)
	return len(workloads) > 0
}

func jobFinishedAt(job *controlplane.Job) time.Time {
	if job.CompletedAt != nil && !job.CompletedAt.IsZero() {
		return *job.CompletedAt
	}
	if !job.UpdatedAt.IsZero() {
		return job.UpdatedAt
	}
	return job.CreatedAt
}
