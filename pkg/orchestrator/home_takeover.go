package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// ErrHomeNotJoined refuses work on a home whose owner confirmed it but which
// Homelab has not applied and checked yet.
var ErrHomeNotJoined = errors.New("this home is not yet managed by kombify; finish connecting it on its server page")

// ErrHomeKeepsItsFolder refuses a new installation for a stack whose home the
// owner installed in a folder of their own. Such a home changes through its
// lifecycle operations, which work in that folder; an installation would write
// a second home beside it.
var ErrHomeKeepsItsFolder = errors.New("this home was installed with the StackKits installer and is changed in place, never installed again")

// refuseInstallOverOwnHome keeps provision and deploy, which install into
// Homelab's own folder, away from a home that lives elsewhere or that Homelab
// does not manage yet.
func refuseInstallOverOwnHome(stack *orchestratorStack) error {
	if stack == nil {
		return nil
	}
	if _, taken := nodehome.StackTakeover(stack.config); taken || stackKitRolloutBinding(stack).OutsideDefaultFolder() {
		return ErrHomeKeepsItsFolder
	}
	return nil
}

// admitHomeOperation lets only the takeover itself work on a home that has not
// joined yet, and the takeover only on a home the owner confirmed.
func admitHomeOperation(stack *orchestratorStack, operation string) error {
	record, taken := nodehome.StackTakeover(stack.config)
	if operation == jobs.StackKitLifecycleHomeTakeover {
		if !taken {
			return fmt.Errorf("%w: no home was confirmed for this stack", ErrStackKitLifecycleUnavailable)
		}
		return nil
	}
	if taken && record.State != nodehome.TakeoverJoined {
		return fmt.Errorf("%w: %w", ErrStackKitLifecycleUnavailable, ErrHomeNotJoined)
	}
	return nil
}

// StartHomeTakeover starts the job that brings the confirmed home of a stack
// under management. A running one is returned as it is; a finished one that
// did not reach the end is started again from the beginning, which reads the
// home anew.
func (o *Orchestrator) StartHomeTakeover(ctx context.Context, tenantID, ownerID, stackID, agentID string) (string, error) {
	if o == nil || o.jobStore == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	unlock := o.stackLocks.lock(stackID)
	defer unlock()
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return "", err
	}
	record, taken := nodehome.StackTakeover(stack.config)
	if !taken || record.State == nodehome.TakeoverJoined || record.WorkerID == "" || strings.TrimSpace(agentID) != record.WorkerID {
		return "", fmt.Errorf("%w: the stack has no home to take over", ErrStackKitLifecycleUnavailable)
	}
	// The jobs of the stack decide, not the recorded one: a takeover whose id
	// could not be recorded must not be started a second time. Until the home
	// joined, its stack admits no other lifecycle job.
	history, err := o.jobStore.ListJobsByStack(ctx, tenantID, stackID, homeTakeoverJobScanLimit)
	if err != nil {
		return "", err
	}
	jobID := ""
	for i := range history {
		if history[i].Type == string(jobs.JobTypeStackKitLifecycle) && o.HomeTakeoverActive(&history[i]) {
			jobID = history[i].ID
			break
		}
	}
	if jobID == "" {
		jobID, err = o.EnqueueStackKitLifecycle(ctx, jobs.StackKitLifecycleRequest{
			StackID: stackID, TenantID: tenantID, OwnerID: ownerID, AgentID: agentID,
			Operation: jobs.StackKitLifecycleHomeTakeover, OwnerApproved: true, StackKitInstanceID: record.InstanceID,
		})
		if err != nil {
			return "", err
		}
		o.updateStackStatusForJob(ctx, stack, persistentStateProvisioning)
	}
	if record.JobID == jobID {
		return jobID, nil
	}
	if err := o.changeHomeTakeover(ctx, tenantID, stackID, func(record *nodehome.Takeover) { record.JobID = jobID }); err != nil {
		o.log.Warn("home_takeover_job_not_recorded", "stack_id", stackID, "job_id", jobID, "error", err)
	}
	return jobID, nil
}

const (
	homeTakeoverJobScanLimit = 50
	// homeTakeoverPendingGrace is how long a pending takeover that this process
	// does not hold may still belong to another one, for instance while a new
	// version starts beside the old one.
	homeTakeoverPendingGrace = 5 * time.Minute
)

// HomeTakeoverActive reports whether a takeover job still works on its home. A
// pending job that a restart lost does not, so the owner can confirm again.
func (o *Orchestrator) HomeTakeoverActive(job *controlplane.Job) bool {
	if job == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(job.State)) {
	case string(jobs.JobStateCompleted), string(jobs.JobStateFailed), string(jobs.JobStateCancelled):
		return false
	case persistentStatePending:
		return o.StackKitLifecycleJobQueued(job.ID) || time.Since(job.CreatedAt) < homeTakeoverPendingGrace
	default:
		return true
	}
}

// changeHomeTakeover rewrites the takeover record of a stack that has one.
func (o *Orchestrator) changeHomeTakeover(ctx context.Context, tenantID, stackID string, change func(*nodehome.Takeover)) error {
	store := o.effectiveStackStore()
	if store == nil {
		return ErrStackKitLifecycleUnavailable
	}
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return err
		}
		record, taken := nodehome.StackTakeover(stack.Config)
		if !taken {
			return controlplane.ErrNotFound
		}
		change(&record)
		config := cloneProvisionSpec(stack.Config)
		config[nodehome.TakeoverConfigKey] = record.Map()
		if record.State == nodehome.TakeoverJoined {
			config[jobs.StackKitModeField] = jobs.StackKitModeAdvanced
		}
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		})
		if err == nil || !errors.Is(err, controlplane.ErrConflict) || attempt == 4 {
			return err
		}
	}
}

// admitHomeTakeover repeats the owner's confirmation check at the moment the
// takeover starts, against what the server reports by now and the StackKits
// version this job runs with. A job can wait, and meanwhile the home can have
// been updated by hand or replaced, or kombify can offer another version.
func (o *Orchestrator) admitHomeTakeover(ctx context.Context, req jobs.StackKitLifecycleRequest, releaseVersion string) error {
	store := o.effectiveStackStore()
	if store == nil || o.workerStore == nil {
		return ErrStackKitLifecycleUnavailable
	}
	stack, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return err
	}
	record, taken := nodehome.StackTakeover(stack.Config)
	if !taken || record.State == nodehome.TakeoverJoined || record.InstanceID != req.StackKitInstanceID ||
		record.Workspace != req.WorkingDirectory || record.WorkerID == "" || record.WorkerID != req.AgentID {
		return fmt.Errorf("%w: the stack has no such confirmed home", ErrStackKitLifecycleUnavailable)
	}
	worker, err := o.workerStore.GetWorker(ctx, req.TenantID, req.AgentID)
	if err != nil {
		return err
	}
	if worker == nil || (strings.TrimSpace(worker.StackID) != "" && worker.StackID != req.StackID) {
		return ErrStackKitLifecycleUnavailable
	}
	report, reported := nodehome.WorkerReport(worker.Capabilities)
	version := cmp.Or(report.VersionOf(record.Workspace, record.InstanceID), record.Version)
	switch {
	case reported && report.Same(record.Workspace, record.InstanceID):
		if report.SpecPath != "" {
			return fmt.Errorf("%w: the server reports a home installed by kombify", ErrStackKitLifecycleUnavailable)
		}
		if req.StackKit != "" && jobs.NormalizeStackKitRef(report.StackKit) != jobs.NormalizeStackKitRef(req.StackKit) {
			return fmt.Errorf("%w: the server reports another StackKit than the confirmed one", ErrStackKitLifecycleUnavailable)
		}
	case reported && report.Reason == nodehome.ReasonNotInstalled && report.Workspace == record.Workspace:
		// An earlier takeover was interrupted inside this home.
	default:
		return fmt.Errorf("%w: the server no longer reports the confirmed home", ErrStackKitLifecycleUnavailable)
	}
	switch jobs.HomeTakeoverVersionBlocker(req.StackKit, version, releaseVersion) {
	case "":
		return nil
	case jobs.HomeVersionNewer:
		return fmt.Errorf("%w: the home runs StackKits %s and kombify offers %s; a home is never moved back", ErrStackKitLifecycleUnavailable, version, releaseVersion)
	default:
		return fmt.Errorf("%w: the home runs StackKits %s, which cannot be updated to %s in place", ErrStackKitLifecycleUnavailable, version, releaseVersion)
	}
}

// commitTakenOverSpec saves the StackSpec the confirmed home runs as the
// desired setup of its stack, before the first rollout into the home. The
// setup is what is installed already, so an application in it, the Wiki
// included, is not a new installation. A repeated takeover reads the home
// again and replaces what an earlier attempt saved.
func (o *Orchestrator) commitTakenOverSpec(ctx context.Context, req jobs.StackKitLifecycleRequest, candidate []byte) (string, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	var document map[string]any
	if err := json.Unmarshal(candidate, &document); err != nil {
		return "", err
	}
	if req.StackKitInstanceID == "" || specv2.StackKitInstanceID(document) != req.StackKitInstanceID {
		return "", fmt.Errorf("%w: the setup names another home", ErrStackKitLifecycleUnavailable)
	}
	stack, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return "", err
	}
	record, taken := nodehome.StackTakeover(stack.Config)
	if !taken || record.State == nodehome.TakeoverJoined || record.InstanceID != req.StackKitInstanceID ||
		record.Workspace != req.WorkingDirectory || record.WorkerID == "" || record.WorkerID != req.AgentID ||
		stack.OwnerSubjectID != req.OwnerID || stack.StackKitInstanceID != req.StackKitInstanceID {
		return "", fmt.Errorf("%w: the stack has no such confirmed home", ErrStackKitLifecycleUnavailable)
	}
	before, err := registrySpecJSON(stack.Config["stack_spec_v2"])
	if err != nil {
		return "", err
	}
	admitted := jobs.WithManagedWikiInstallAdmission(ctx, req.TenantID, req.OwnerID)
	admission, err := jobs.PrepareManagedWikiChange(admitted, req.TenantID, req.OwnerID, req.StackID, before, candidate, true)
	if err != nil {
		return "", err
	}
	config := cloneProvisionSpec(stack.Config)
	config["stack_spec_v2"] = document
	_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		ManagedWikiCommit: controlplane.ManagedWikiCommitProof{Admission: admission},
	})
	if err != nil {
		return "", err
	}
	return admission, nil
}

// projectHomeTakeover opens the home for management once its takeover applied
// and checked it.
func (o *Orchestrator) projectHomeTakeover(tenantID string, job jobs.JobSnapshot) {
	if !completedHomeTakeover(job) {
		return
	}
	if err := o.changeHomeTakeover(o.ctx, tenantID, job.TargetID, func(record *nodehome.Takeover) {
		record.State, record.JobID = nodehome.TakeoverJoined, job.ID
	}); err != nil {
		o.log.Error("home_takeover_not_projected", "stack_id", job.TargetID, "job_id", job.ID, "error", err)
	}
}

// projectAppliedPlan records what a completed lifecycle job proved about the
// home: the plan the node has applied by now, which governed actions name, and
// that the home runs again after an earlier operation failed. A Modern Homelab
// has one plan per server, so its rollout alone records it.
func (o *Orchestrator) projectAppliedPlan(tenantID string, job jobs.JobSnapshot) {
	if !provesHomeRuns(job) {
		return
	}
	store := o.effectiveStackStore()
	if store == nil {
		return
	}
	current, err := store.GetStack(o.ctx, tenantID, job.TargetID)
	if err != nil {
		o.log.Warn("applied_plan_not_projected", "stack_id", job.TargetID, "job_id", job.ID, "error", err)
		return
	}
	binding, _ := jobs.DecodeStackKitRolloutBinding(current.Config[jobs.StackKitRolloutBindingResultField])
	if jobs.NormalizeStackKitRef(binding.StackKit) == modernHomelabKit {
		return
	}
	update := controlplane.RuntimeUpdate{
		RuntimeSummary: cloneProvisionSpec(current.RuntimeSummary), DriftStatus: current.DriftStatus, DriftCheckedAt: current.DriftCheckedAt,
	}
	plan := jobs.AppliedPlanHash(job.Result)
	changed := plan != "" && stringResult(current.RuntimeSummary[jobs.AppliedPlanHashResultField]) != plan
	if changed {
		if update.RuntimeSummary == nil {
			update.RuntimeSummary = map[string]any{}
		}
		update.RuntimeSummary[jobs.AppliedPlanHashResultField] = plan
	}
	if current.Status == persistentStateError && o.homeHasItsSetup(tenantID, current, job) {
		update.Status, changed = persistentStateRunning, true
	}
	if !changed {
		return
	}
	if _, err := store.UpdateStackRuntime(o.ctx, tenantID, job.TargetID, update); err != nil {
		o.log.Warn("applied_plan_not_projected", "stack_id", job.TargetID, "job_id", job.ID, "error", err)
	}
}

// provesHomeRuns reports a completed operation, other than a rollout or a
// takeover, that ended only once StackKits checked the whole home on its server.
func provesHomeRuns(job jobs.JobSnapshot) bool {
	if job.State != jobs.JobStateCompleted || !boolResult(job.Result["success"]) || isHomeTakeover(job) {
		return false
	}
	switch job.Type {
	case jobs.JobTypeStackKitLifecycle:
		request := job.Payload
		if stringResult(request["operation"]) == "" {
			// The job history of a stack leaves the payload out, but for its target.
			request = job.Result
		}
		return jobs.ProvesHomeRuns(request)
	case jobs.JobTypeDriftResolve:
		// Its payload names no operation; the result does.
		return jobs.ProvesHomeRuns(job.Result)
	default:
		return false
	}
}

// homeHasItsSetup reports whether a home that a job proved to run may leave the
// error state. It may not while the newest change of its setup did not reach the
// server: the saved setup is ahead of it then, and only the error state lets the
// owner roll it out again. A home the owner installed themselves is never
// deployed from here and has only its lifecycle operations.
func (o *Orchestrator) homeHasItsSetup(tenantID string, stack *controlplane.Stack, proof jobs.JobSnapshot) bool {
	if record, taken := nodehome.StackTakeover(stack.Config); taken && record.State == nodehome.TakeoverJoined {
		return true
	}
	if changesSetup(string(proof.Type), proof.Payload, proof.Result) {
		return true
	}
	if o.jobStore == nil {
		return true
	}
	history, err := o.jobStore.ListJobsByStack(o.ctx, tenantID, stack.ID, teardownApplyJobScanLimit)
	if err != nil {
		o.log.Warn("home_status_not_projected", "stack_id", stack.ID, "job_id", proof.ID, "error", err)
		return false
	}
	var newest *controlplane.Job
	for i := range history {
		job := &history[i]
		if job.ID != proof.ID && changesSetup(job.Type, nil, job.Result) && (newest == nil || job.CreatedAt.After(newest.CreatedAt)) {
			newest = job
		}
	}
	return newest == nil || strings.EqualFold(strings.TrimSpace(newest.State), string(jobs.JobStateCompleted))
}

// changesSetup reports a job that brings a saved setup to the server. The
// operation is recorded when the job is queued, so it also names a change that
// ended before it had a result; the extension receipt does so for older jobs.
func changesSetup(jobType string, payload, result map[string]any) bool {
	switch jobs.JobType(jobType) {
	case jobs.JobTypeProvision, jobs.JobTypeDeploy:
		return true
	case jobs.JobTypeStackKitLifecycle:
		if boolResult(payload["dry_run"]) || boolResult(result["dry_run"]) {
			return false
		}
		return firstNonEmptyString(stringResult(payload["operation"]), stringResult(result["operation"])) == jobs.StackKitLifecycleAdvancedChangeSet ||
			result[jobs.WizardExtendReceiptKey] != nil
	default:
		return false
	}
}

// AppliedPlanHash is the plan the home's server reported as applied, which a
// governed action is approved for. The home a Guard reports with every
// heartbeat comes first: an application update, or a change made on the server
// itself, applies a new plan without a rollout from here, and each server of a
// Modern Homelab names its own. Without such a report it is the plan the last
// rollout recorded, or the one the newest completed job proved. It is empty for
// a removed home and when the server reported none.
func (o *Orchestrator) AppliedPlanHash(ctx context.Context, stack *controlplane.Stack, agentID string) (string, error) {
	if stack == nil || strings.EqualFold(strings.TrimSpace(stack.Status), completedStackStatusForJobType(jobs.JobTypeDestroy)) {
		return "", nil
	}
	if o.workerStore != nil && agentID != "" && stack.StackKitInstanceID != "" {
		worker, err := o.workerStore.GetWorker(ctx, stack.TenantID, agentID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", err
		}
		if worker != nil {
			home, ok := nodehome.WorkerReport(worker.Capabilities)
			if ok && home.State == nodehome.StateFound && home.InstanceID == stack.StackKitInstanceID && home.PlanHash != "" {
				return home.PlanHash, nil
			}
		}
	}
	if plan := stringResult(stack.RuntimeSummary[jobs.AppliedPlanHashResultField]); plan != "" {
		return plan, nil
	}
	if o.jobStore == nil {
		return "", nil
	}
	history, err := o.jobStore.ListJobsByStack(ctx, stack.TenantID, stack.ID, teardownApplyJobScanLimit)
	if err != nil {
		return "", fmt.Errorf("read the jobs of stack %s: %w", stack.ID, err)
	}
	plan, provenAt := "", time.Time{}
	for i := range history {
		job := jobs.JobSnapshot{Type: jobs.JobType(history[i].Type), State: jobs.JobState(history[i].State), Payload: history[i].Payload, Result: history[i].Result}
		proven := appliedPlanOf(job)
		removed := job.Type == jobs.JobTypeDestroy && job.State == jobs.JobStateCompleted
		if at := jobFinishedAt(&history[i]); (proven != "" || removed) && at.After(provenAt) {
			plan, provenAt = proven, at
		}
	}
	return plan, nil
}

// appliedPlanOf is the plan a completed job proved as the one the home runs, or
// "" when it proved none. A failed Modern rollout proves none: its Cloud server
// can still run the plan before.
func appliedPlanOf(job jobs.JobSnapshot) string {
	switch {
	case job.State != jobs.JobStateCompleted:
		return ""
	case job.Type == jobs.JobTypeDeploy, completedHomeTakeover(job), provesHomeRuns(job):
	default:
		return ""
	}
	return jobs.AppliedPlanHash(job.Result)
}

func isHomeTakeover(job jobs.JobSnapshot) bool {
	return job.Type == jobs.JobTypeStackKitLifecycle &&
		firstNonEmptyString(stringResult(job.Result["operation"]), stringResult(job.Payload["operation"])) == jobs.StackKitLifecycleHomeTakeover
}

func completedHomeTakeover(job jobs.JobSnapshot) bool {
	return isHomeTakeover(job) && job.State == jobs.JobStateCompleted && boolResult(job.Result["success"])
}
