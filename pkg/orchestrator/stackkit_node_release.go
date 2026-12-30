package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"golang.org/x/mod/semver"
)

// nodeStackKitRelease reads the StackKits runtime a node's Guard last
// reported: the installed release pin and the update it proposes. An update
// the worker's recorded target already serves is not withheld, so no command
// is pointed back at the installed release.
func (o *Orchestrator) nodeStackKitRelease(ctx context.Context, tenantID, agentID string) (jobs.NodeStackKitRelease, error) {
	if o.workerStore == nil {
		return jobs.NodeStackKitRelease{}, nil
	}
	worker, err := o.workerStore.GetWorker(ctx, tenantID, agentID)
	if errors.Is(err, controlplane.ErrNotFound) {
		// Without a node record there is no reported release and no upgrade.
		return jobs.NodeStackKitRelease{}, nil
	}
	if err != nil || worker == nil {
		return jobs.NodeStackKitRelease{}, err
	}
	node := withheldNodeStackKitRelease(worker)
	if target, ok := controlplane.WorkerStackKitsTargetOf(worker); ok && controlplane.WorkerStackKitsTargetServes(worker, target.Version) {
		node.Serves = target.Version
		if target.Outcome == controlplane.StackKitsTargetSucceeded {
			node.Recorded = target.Version
		}
	}
	installed, _ := jobs.ReportedStackKitsReleases(worker)
	node.Unfinished = controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed)
	node.RestartQualified = advertisesStackKitCapabilities(worker, stackkitcommand.InstalledReleaseRestartCapability)
	node.LongAdvancedChange = advertisesStackKitCapabilities(worker, stackkitcommand.LongAdvancedChangeCapability)
	node.HomeGraphAreaRemoval = advertisesStackKitCapabilities(worker, stackkitcommand.HomeGraphAreaRemovalCapability)
	node.HomeGraphInstallation = advertisesStackKitCapabilities(worker, stackkitcommand.HomeGraphInstallationCapability)
	node.AutomaticApplicationUpdates = advertisesStackKitCapabilities(worker, stackkitcommand.AutomaticApplicationUpdateCapability, stackkitcommand.UpdateInspectionCapability)
	return node, nil
}

// nodeUpdateSetting reads the node's update setting (ask by default).
func (o *Orchestrator) nodeUpdateSetting(ctx context.Context, tenantID, agentID string) (string, error) {
	if o.workerStore == nil {
		return "", fmt.Errorf("orchestrator: worker store unavailable")
	}
	worker, err := o.workerStore.GetWorker(ctx, tenantID, agentID)
	if err != nil {
		return "", err
	}
	if worker == nil {
		return "", controlplane.ErrNotFound
	}
	return controlplane.WorkerStackKitsUpdateBehaviorOf(worker).Behavior, nil
}

// withheldNodeStackKitRelease is the installed release and the update the
// runtime endpoint withholds from the worker's node. An update the worker's
// recorded target already serves is not withheld, so no command is pointed
// back at the installed release. Observed is set for every deployed node.
func withheldNodeStackKitRelease(worker *controlplane.Worker) jobs.NodeStackKitRelease {
	var node jobs.NodeStackKitRelease
	raw, err := json.Marshal(worker.Resources["runtime_convergence"])
	if err != nil {
		return node
	}
	var snapshot runtimeconvergence.Snapshot
	if json.Unmarshal(raw, &snapshot) != nil {
		return node
	}
	snapshot, err = runtimeconvergence.Normalize(snapshot)
	if err != nil {
		return node
	}
	for _, component := range snapshot.Components {
		if component.Name != runtimeconvergence.StackKitsRuntimeComponent || component.Release == nil {
			continue
		}
		release := component.Release
		installed := &agentpb.StackKitReleasePin{
			Version: release.Version, PlatformOs: release.PlatformOS, PlatformArch: release.PlatformArch,
			ArchiveSha256: release.ArchiveSHA256, ReleaseIndexSha256: release.ReleaseIndexSHA256,
		}
		if strings.TrimSpace(worker.StackID) != "" {
			node.Observed = installed
		}
		if component.UpdateAvailable == nil || controlplane.WorkerStackKitsTargetServes(worker, component.UpdateAvailable.Version) {
			continue
		}
		node.Installed = installed
		node.UpdateAvailable = component.UpdateAvailable.Version
	}
	return node
}

// admitFirstRolloutStackKitsRelease records the rollout's release as the
// StackKits target of a node whose stack never applied anything, so the
// runtime endpoint serves it and the first INIT runs on the release that
// authored its candidate. It acts only when the rollout's own worker runs
// an older release and is not served this one; the job history must then prove
// that no Apply ran for the stack (the destroy's no-Apply proof, the running
// rollout excepted).
// Without that proof nothing changes and the node keeps its installed release.
func (o *Orchestrator) admitFirstRolloutStackKitsRelease(ctx context.Context, request jobs.FirstRolloutStackKitsRequest) error {
	recorder, ok := o.workerStore.(controlplane.WorkerStackKitsTargetRecorder)
	if o.workerStore == nil || o.jobStore == nil || !ok {
		return nil
	}
	worker, err := o.workerStore.GetWorker(ctx, request.TenantID, request.AgentID)
	if err != nil {
		return fmt.Errorf("admit the first rollout's StackKits release: read the node: %w", err)
	}
	if worker == nil || worker.TenantID != request.TenantID || strings.TrimSpace(worker.StackID) != request.StackID {
		return nil
	}
	installed, _ := jobs.ReportedStackKitsReleases(worker)
	// A worker that carries an unfinished upgrade of an earlier stack starts
	// this one fresh on the CLI it already runs.
	leftover := controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed) != ""
	release := request.Release
	if stackKitsReleaseLowers(installed, release) {
		// A server's release is never lowered; a leftover ends on the CLI it runs.
		if !leftover {
			return nil
		}
		release = installed
	}
	// The node names the withheld release up to five minutes after Homelab has
	// it, so what it runs decides, not what it has named so far.
	if node := withheldNodeStackKitRelease(worker); !leftover &&
		(node.Observed == nil || stackKitsReleaseTag(node.Observed.Version) == stackKitsReleaseTag(request.Release) ||
			controlplane.WorkerStackKitsTargetServes(worker, request.Release)) {
		return nil
	}
	history, err := o.jobStore.ListJobsByStack(ctx, request.TenantID, request.StackID, jobs.NoApplyJobScanLimit)
	if err != nil {
		return fmt.Errorf("admit the first rollout's StackKits release: read the jobs of stack %s: %w", request.StackID, err)
	}
	if proofErr := jobs.ProveNoApplyBeforeRollout(history, request.JobID); proofErr != nil {
		o.log.Warn("stackkits_first_rollout_release_withheld", "stack_id", request.StackID, "worker_id", request.AgentID,
			"release", request.Release, "reason", proofErr.Error())
		return nil
	}
	if err := recorder.RecordWorkerStackKitsTarget(ctx, request.TenantID, request.AgentID, controlplane.WorkerStackKitsTarget{
		Version: release, Outcome: controlplane.StackKitsTargetSucceeded, Source: controlplane.StackKitsTargetSourceFirstRollout,
		ApprovedBy: request.OwnerID, JobID: request.JobID,
	}); err != nil {
		return fmt.Errorf("admit the first rollout's StackKits release: record the node's target: %w", err)
	}
	return nil
}

// admitRefusedHomeStackKitsRelease atomically records
// StackKitsTargetSourceRefusedHome when a node's older withheld StackKits CLI
// directly refused its own stored StackSpec on INIT or a service command.
// Withholding protects a plan the older CLI can still execute; when the older
// CLI refuses the stored description, serving the published CLI lets
// retained-Apply service control and retired setting settlement run without
// altering the home or starting an upgrade. The check and write execute under
// the worker row lock so a concurrent cli_first upgrade target can never be
// overwritten.
func (o *Orchestrator) admitRefusedHomeStackKitsRelease(ctx context.Context, request jobs.RefusedHomeStackKitsRequest) (bool, error) {
	recorder, ok := o.workerStore.(controlplane.WorkerStackKitsTargetCASRecorder)
	if o.workerStore == nil || !ok ||
		strings.TrimSpace(request.TenantID) == "" || strings.TrimSpace(request.StackID) == "" ||
		strings.TrimSpace(request.AgentID) == "" || strings.TrimSpace(request.ExecutedVersion) == "" ||
		strings.TrimSpace(request.Published) == "" {
		return false, nil
	}
	executed := stackKitsReleaseTag(request.ExecutedVersion)
	published := stackKitsReleaseTag(request.Published)
	if !jobs.StackKitsRefusesHome(executed, published, request.Reason) {
		return false, nil
	}
	recorded, err := recorder.RecordWorkerStackKitsTargetIf(ctx, request.TenantID, request.AgentID, controlplane.WorkerStackKitsTarget{
		Version: published, Outcome: controlplane.StackKitsTargetApproved,
		Source: controlplane.StackKitsTargetSourceRefusedHome, Previous: executed,
		ApprovedBy: request.OwnerID, JobID: request.JobID,
	}, func(worker *controlplane.Worker) bool {
		if worker == nil || worker.TenantID != request.TenantID || strings.TrimSpace(worker.StackID) != request.StackID {
			return false
		}
		installed, _ := jobs.ReportedStackKitsReleases(worker)
		if installed == "" || stackKitsReleaseTag(installed) != executed {
			return false
		}
		if controlplane.WorkerStackKitsTargetServes(worker, published) ||
			controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed) != "" {
			return false
		}
		return jobs.StackKitsRefusesHome(installed, published, request.Reason)
	})
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("admit refused-home StackKits release: record the node's target: %w", err)
	}
	if recorded && o.log != nil {
		o.log.Info("stackkits_runtime_served_for_refused_home", "worker_id", request.AgentID, "installed", executed,
			"published", published, "reason", request.Reason, "job_id", request.JobID)
	}
	return recorded, nil
}

const (
	// targetCLIInstallTimeout bounds the wait for the node's Guard to install
	// the target CLI: its convergence runs every five minutes and may retry.
	targetCLIInstallTimeout = 50 * time.Minute
	targetCLIInstallPoll    = 10 * time.Second
)

// installUpgradeTargetCLI serves a node whose own CLI cannot run its upgrade
// the approved release first and waits until its Guard reports that release
// installed. Serving it earlier than the upgrade is safe for the home: the
// Guard replaces only its own StackKits runtime. When the node does not get
// there, the approval is withdrawn, so the endpoint withholds the release again.
func (o *Orchestrator) installUpgradeTargetCLI(ctx context.Context, jobID string, req jobs.StackKitLifecycleRequest) (current bool, err error) {
	recorder, ok := o.workerStore.(controlplane.WorkerStackKitsTargetRecorder)
	if o.workerStore == nil || !ok {
		return false, fmt.Errorf("the node's StackKits release cannot be read")
	}
	worker, err := o.workerStore.GetWorker(ctx, req.TenantID, req.AgentID)
	if err != nil {
		return false, fmt.Errorf("read the node's StackKits release: %w", err)
	}
	// The job may have waited: the node must still be the one it was admitted for.
	if worker == nil || worker.TenantID != req.TenantID || strings.TrimSpace(worker.StackID) != req.StackID || worker.OwnerSubjectID != req.OwnerID {
		return false, controlplane.ErrNotFound
	}
	if stackKitsUpgradeSucceeded(worker, req.TargetRelease) {
		return true, nil
	}
	installed, available := jobs.ReportedStackKitsReleases(worker)
	home := controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed)
	unfinished := home != ""
	if !unfinished {
		home = installed
	}
	if home == "" {
		return false, fmt.Errorf("the node reports no installed StackKits release")
	}
	if jobs.UpgradeSourceTooOld(home) {
		return false, fmt.Errorf("%w (%s)", jobs.ErrUpgradeSourceTooOld, home)
	}
	if installed != "" && (stackKitsReleaseTag(installed) == stackKitsReleaseTag(req.TargetRelease) || !jobs.UpgradeNeedsTargetCLI(installed)) {
		return false, nil
	}
	// A Guard that failed to converge reports no release at all; the recorded
	// home release is then enough to serve it the approved one again.
	if !unfinished && stackKitsReleaseTag(available) != stackKitsReleaseTag(req.TargetRelease) {
		return false, fmt.Errorf("the node reports %q installed and %q available, not the update to %s", installed, available, req.TargetRelease)
	}
	// While the node still runs its old CLI the owner can start the service. On
	// an unfinished one Homelab admits no start, so the CLI decides there.
	if !unfinished {
		if err := o.requireNoStoppedService(ctx, req); err != nil {
			return false, err
		}
	}
	target := controlplane.WorkerStackKitsTarget{
		Version: req.TargetRelease, Outcome: controlplane.StackKitsTargetApproved, Source: controlplane.StackKitsTargetSourceCLIFirst,
		Previous: home, ApprovedBy: req.OwnerID, JobID: jobID,
	}
	if err := recorder.RecordWorkerStackKitsTarget(ctx, req.TenantID, req.AgentID, target); err != nil {
		return false, fmt.Errorf("record the approved StackKits release: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, targetCLIInstallTimeout)
	defer cancel()
	ticker := time.NewTicker(targetCLIInstallPoll)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if jobs.InterruptedByRestart(ctx) {
				// The next process goes on waiting for the same approval.
				return false, waitCtx.Err()
			}
			target.Outcome = controlplane.StackKitsTargetFailed
			recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancelRecord()
			if err := recorder.RecordWorkerStackKitsTarget(recordCtx, req.TenantID, req.AgentID, target); err != nil {
				return false, fmt.Errorf("the node did not install %s and its approval could not be withdrawn: %w", req.TargetRelease, err)
			}
			return false, fmt.Errorf("the node did not install %s: %w", req.TargetRelease, waitCtx.Err())
		case <-ticker.C:
			// A failed read is not an answer; the next poll asks again.
			if worker, err := o.workerStore.GetWorker(waitCtx, req.TenantID, req.AgentID); err == nil && worker != nil {
				if installed, _ := jobs.ReportedStackKitsReleases(worker); installed != "" && stackKitsReleaseTag(installed) == stackKitsReleaseTag(req.TargetRelease) {
					return false, nil
				}
			}
		}
	}
}

// requireNoStoppedService refuses an upgrade of a home on which the owner
// stopped a service through Homelab. A stop on the server's own command line is
// not reported; there the CLI refuses the upgrade.
func (o *Orchestrator) requireNoStoppedService(ctx context.Context, req jobs.StackKitLifecycleRequest) error {
	services, ok := firstStore[controlplane.ServiceRuntimeStore]([]any{o.cfg.StackStore, o.stackStore, o.workerStore, o.jobStore})
	if !ok {
		return fmt.Errorf("the services of the homelab cannot be read")
	}
	rows, err := services.ListServiceRuntimes(ctx, req.TenantID, req.StackID, "")
	if err != nil {
		return fmt.Errorf("read the services of the homelab: %w", err)
	}
	if names := ownerStoppedServices(rows); len(names) != 0 {
		return &jobs.UpgradeServiceStoppedError{Services: names}
	}
	return nil
}

// ownerStoppedServices names every managed application the owner stopped once,
// although each of its containers carries the stop.
func ownerStoppedServices(rows []controlplane.ServiceRuntime) []string {
	byKey := map[string]string{}
	for i := range rows {
		row := &rows[i]
		if serviceregistry.CanonicalManagementState(row.ManagementState) != serviceregistry.ManagementManaged ||
			row.DesiredState != string(serviceregistry.DesiredStopped) {
			continue
		}
		key, _ := row.Metadata["application_key"].(string)
		if key == "" {
			key = row.ServiceKey
		}
		if row.ServiceKey == key && row.Name != "" {
			byKey[key] = row.Name
		} else if byKey[key] == "" {
			byKey[key] = key
		}
	}
	return slices.Sorted(maps.Values(byKey))
}

// stackKitsUpgradeSucceeded reports that the node's last recorded target is this
// release and that the home reached it.
func stackKitsUpgradeSucceeded(worker *controlplane.Worker, release string) bool {
	target, ok := controlplane.WorkerStackKitsTargetOf(worker)
	return ok && target.Outcome == controlplane.StackKitsTargetSucceeded && stackKitsReleaseTag(target.Version) == stackKitsReleaseTag(release)
}

// stackKitsReleaseLowers reports that release is older than the installed one.
func stackKitsReleaseLowers(installed, release string) bool {
	return semver.IsValid(stackKitsReleaseTag(installed)) && semver.Compare(stackKitsReleaseTag(release), stackKitsReleaseTag(installed)) < 0
}

func stackKitsReleaseTag(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
}
