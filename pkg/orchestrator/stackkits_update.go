package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/securityupdate"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/stackkitsupdate"
)

// ErrStackKitsUpdateUnavailable means the node's update state cannot be read
// or changed here (no worker store, or a store without the update keys).
var ErrStackKitsUpdateUnavailable = errors.New("StackKits update management is unavailable")

// StackKitsUpdateView is the StackKits update state of one node: its setting,
// installed and pending release, the proposal for the pending one and what
// happened to the last update.
type StackKitsUpdateView struct {
	WorkerID              string                     `json:"worker_id"`
	StackID               string                     `json:"stack_id"`
	Behavior              string                     `json:"behavior"`
	ApplicationWindow     *controlplane.UpdateWindow `json:"application_window,omitempty"`
	NextApplicationWindow *UpdateInterval            `json:"next_application_window,omitempty"`
	Installed             string                     `json:"installed,omitempty"`
	Available             string                     `json:"available,omitempty"`
	// Newest is the newest release Homelab knows. It can be newer than Installed
	// while Available is empty: the update is not offered for this node yet. It is
	// absent when Homelab cannot say whether Installed is the newest one.
	Newest string `json:"newest,omitempty"`
	// ChangelogURL is the public StackKits changelog.
	ChangelogURL string `json:"changelog_url,omitempty"`
	// Proposal is present while a release is available.
	Proposal *stackkitsupdate.Proposal `json:"proposal,omitempty"`
	// WithoutPlan says that every owner may start this update, with or without
	// a kombify plan (updateWithoutPlan): Available is the release it installs.
	WithoutPlan bool `json:"without_plan,omitempty"`
	// Started is the update Homelab started without a click.
	Started *controlplane.WorkerStackKitsUpdateAttempt `json:"started,omitempty"`
	// LastUpgrade is the outcome of the last governed upgrade on the node. Its
	// Home says what a failed one left behind, as far as the node proved it.
	LastUpgrade *controlplane.WorkerStackKitsTarget `json:"last_upgrade,omitempty"`
}

// UpdateInterval previews the current or next policy slot in UTC. It does
// not predict whether a release or installation will be eligible.
type UpdateInterval struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func (o *Orchestrator) stackKitsUpdateStore() (controlplane.WorkerStackKitsUpdateStore, error) {
	if o == nil {
		return nil, ErrStackKitsUpdateUnavailable
	}
	store, ok := o.workerStore.(controlplane.WorkerStackKitsUpdateStore)
	if o.workerStore == nil || !ok {
		return nil, ErrStackKitsUpdateUnavailable
	}
	return store, nil
}

// ownedStackKitsWorker reads a node of the owner; ownerID empty skips the
// owner check for Homelab's own evaluation.
func (o *Orchestrator) ownedStackKitsWorker(ctx context.Context, tenantID, ownerID, workerID string) (*controlplane.Worker, error) {
	if o == nil || o.workerStore == nil {
		return nil, ErrStackKitsUpdateUnavailable
	}
	worker, err := o.workerStore.GetWorker(ctx, tenantID, workerID)
	if err != nil {
		return nil, err
	}
	if worker == nil || (ownerID != "" && worker.OwnerSubjectID != ownerID) {
		return nil, controlplane.ErrNotFound
	}
	return worker, nil
}

// StackKitsUpdate reads the update state of the owner's node.
func (o *Orchestrator) StackKitsUpdate(ctx context.Context, tenantID, ownerID, workerID string) (StackKitsUpdateView, error) {
	worker, err := o.ownedStackKitsWorker(ctx, tenantID, ownerID, workerID)
	if err != nil {
		return StackKitsUpdateView{}, err
	}
	return o.stackKitsUpdateView(ctx, worker), nil
}

// updateWithoutPlan reports a security update of the home: the release fixes a
// vulnerability on this node, or the installed one is too old to carry out the
// security updates of its applications.
func updateWithoutPlan(installed string, proposal stackkitsupdate.Proposal) bool {
	return (proposal.Security != nil && proposal.Security.AffectsNode) ||
		!stackkitcommand.ReleaseAtLeast(installed, stackkitcommand.MinApplicationUpdateRelease)
}

// updateTarget is the release an update of the stack that asks for requested
// moves to: the upgrade job resolves it the same way when it runs.
func updateTarget(ctx context.Context, tenantID, stackID, requested string) (string, error) {
	release, err := jobs.CachedTargetStackKitReleaseForStack(ctx, tenantID, stackID)
	if err != nil {
		return "", err
	}
	if release == nil {
		return "", errors.New("the published StackKits release is unavailable")
	}
	return jobs.ApprovedStackKitsUpgradeTarget(requested, *release)
}

// StackKitsUpdateWithoutPlan reports that the owner may start the update to
// targetRelease without a plan. The view says so only for the release an update
// moves to, so an empty target or "latest" is free exactly when that one is.
func (o *Orchestrator) StackKitsUpdateWithoutPlan(ctx context.Context, tenantID, ownerID, workerID, targetRelease string) bool {
	view, err := o.StackKitsUpdate(ctx, tenantID, ownerID, workerID)
	if err != nil || !view.WithoutPlan {
		return false
	}
	target, err := updateTarget(ctx, tenantID, view.StackID, targetRelease)
	return err == nil && target == stackKitsReleaseTag(view.Available)
}

// SetStackKitsUpdateBehavior stores the owner's update setting of a node.
// Editing the application window alone never starts a StackKits release.
func (o *Orchestrator) SetStackKitsUpdateBehavior(ctx context.Context, tenantID, ownerID, workerID, behavior string, window *controlplane.UpdateWindow) (StackKitsUpdateView, error) {
	if strings.TrimSpace(ownerID) == "" || !controlplane.ValidUpdateSetting(behavior, window) {
		return StackKitsUpdateView{}, fmt.Errorf("invalid update setting or missing owner")
	}
	store, err := o.stackKitsUpdateStore()
	if err != nil {
		return StackKitsUpdateView{}, err
	}
	worker, err := o.ownedStackKitsWorker(ctx, tenantID, ownerID, workerID)
	if err != nil {
		return StackKitsUpdateView{}, err
	}
	if err := store.SetWorkerStackKitsUpdateBehavior(ctx, tenantID, workerID, controlplane.WorkerStackKitsUpdateBehavior{
		Behavior: behavior, ApplicationWindow: window, SetBy: ownerID, SetAt: time.Now().UTC(),
	}); err != nil {
		return StackKitsUpdateView{}, err
	}
	if controlplane.WorkerStackKitsUpdateBehaviorOf(worker).Behavior != behavior {
		if _, err := o.EvaluateStackKitsUpdate(ctx, tenantID, workerID); err != nil {
			o.log.Warn("stackkits_update_evaluation_failed", "worker_id", workerID, "error", err.Error())
		}
	}
	return o.StackKitsUpdate(ctx, tenantID, ownerID, workerID)
}

func (o *Orchestrator) stackKitsUpdateView(ctx context.Context, worker *controlplane.Worker) StackKitsUpdateView {
	setting := controlplane.WorkerStackKitsUpdateBehaviorOf(worker)
	view := StackKitsUpdateView{
		WorkerID: worker.ID, StackID: worker.StackID,
		Behavior: setting.Behavior,
	}
	if setting.SetBy == worker.OwnerSubjectID && setting.SetBy != "" && !setting.SetAt.IsZero() {
		view.ApplicationWindow = setting.ApplicationWindow
		if start, end, ok := view.ApplicationWindow.Next(time.Now()); ok {
			view.NextApplicationWindow = &UpdateInterval{Start: start, End: end}
		}
	}
	view.Installed, view.Available = nodeStackKitsReleases(worker)
	if _, pending := jobs.ReportedStackKitsReleases(worker); pending == "" && view.Available != "" {
		// Only the record of an unfinished update names this release. Repeating
		// it installs the published one, which can be newer by now.
		if target, err := updateTarget(ctx, worker.TenantID, worker.StackID, ""); err == nil && !jobs.PocketID3UpgradeHeld(view.Installed, target) {
			view.Available = target
		}
	}
	if attempt, ok := controlplane.WorkerStackKitsUpdateAttemptOf(worker); ok {
		view.Started = &attempt
	}
	if target, ok := controlplane.WorkerStackKitsTargetOf(worker); ok && target.Source != controlplane.StackKitsTargetSourceFirstRollout && target.Outcome != controlplane.StackKitsTargetApproved {
		view.LastUpgrade = &target
	}
	if notes, err := stackkitrelease.PinnedReleaseNotes(); err == nil {
		view.ChangelogURL = notes.ChangelogURL
		newest, known := stackkitrelease.ParseReleaseVersion(notes.Version)
		if installed, ok := stackkitrelease.ParseReleaseVersion(view.Installed); ok && known {
			switch order := stackkitrelease.CompareReleaseVersions(newest, installed); {
			case order == 0:
				view.Newest = view.Installed
			case order > 0:
				view.Newest = notes.Version
			}
		}
	}
	if view.Available != "" {
		proposal, _ := o.stackKitsProposal(ctx, worker, view.Installed, view.Available)
		view.Proposal = &proposal
		if updateWithoutPlan(view.Installed, proposal) {
			// The Guard can name another release than the one the update installs.
			target, err := updateTarget(ctx, worker.TenantID, worker.StackID, "")
			view.WithoutPlan = err == nil && target == stackKitsReleaseTag(view.Available)
		}
	}
	return view
}

// stackKitsProposal ranks the pending release notes by the use cases the
// node's stack activates. A stack without a readable spec or catalog still
// gets the proposal, with every change under "the rest"; resolved is false
// then, and Homelab starts nothing for that node on its own.
func (o *Orchestrator) stackKitsProposal(ctx context.Context, worker *controlplane.Worker, installed, available string) (proposal stackkitsupdate.Proposal, resolved bool) {
	notes, err := stackkitrelease.PinnedReleaseNotes()
	if err != nil {
		o.log.Warn("stackkits_release_notes_unavailable", "error", err.Error())
	}
	activated, resolved := o.activatedUseCases(ctx, worker.TenantID, worker.OwnerSubjectID, worker.StackID)
	// A Guard observation never authorizes an update beyond the release Homelab
	// actually serves, or a release whose notes are from another pin.
	target, targetErr := jobs.CachedTargetStackKitRelease()
	releaseMatches := targetErr == nil && target != nil && stackKitsReleaseTag(target.Receipt().Version) == stackKitsReleaseTag(available)
	notesFound := false
	for _, release := range notes.Releases {
		notesFound = notesFound || release.Version == stackKitsReleaseTag(available)
	}
	return stackkitsupdate.Propose(notes, activated, installed, available), resolved && err == nil && releaseMatches && notesFound
}

// releaseChangesShown bounds the changes a notice names; the changelog has all.
const (
	releaseChangesShown  = 2
	releaseChangeMaxText = 160
)

// StackKitsReleaseChanges names the most relevant released changes between two
// StackKits releases for one stack: its security fixes, else what concerns its
// use cases. It returns no change when the notes do not cover the target or
// name nothing for this stack; the changelog link then says what is new.
func (o *Orchestrator) StackKitsReleaseChanges(ctx context.Context, tenantID, ownerID, stackID, from, to string) (changes []string, security bool, changelogURL string) {
	notes, err := stackkitrelease.PinnedReleaseNotes()
	if err != nil {
		return nil, false, ""
	}
	activated, _ := o.activatedUseCases(ctx, tenantID, ownerID, stackID)
	proposal := stackkitsupdate.Propose(notes, activated, from, to)
	add := func(list []stackkitsupdate.Change) {
		for _, change := range list {
			// The notice travels as plain text: a line with markup stays in the
			// changelog, and nothing is shortened to a different meaning.
			if len(changes) < releaseChangesShown && len(change.Text) <= releaseChangeMaxText && !strings.ContainsAny(change.Text, "<>`") {
				changes = append(changes, change.Text)
			}
		}
	}
	if proposal.Security != nil && proposal.Security.AffectsNode {
		add(proposal.Security.Changes)
		security = len(changes) != 0
	}
	if !security {
		for _, highlight := range proposal.Highlights {
			add(highlight.Changes)
		}
	}
	return changes, security, notes.ChangelogURL
}

// activatedUseCases reads the use cases the stack's spec selects from its
// released catalog; resolved is false when either cannot be read.
func (o *Orchestrator) activatedUseCases(ctx context.Context, tenantID, ownerID, stackID string) (activated []stackkitsupdate.UseCase, resolved bool) {
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil || stack == nil {
		return nil, false
	}
	spec, specOK := stack.config["stack_spec_v2"].(map[string]any)
	catalog, err := jobs.UseCaseCatalogForStack(ctx, tenantID, stackID)
	if err != nil || !specOK {
		return nil, false
	}
	return stackkitsupdate.ActivatedUseCases(catalog, spec), true
}

// nodeStackKitsReleases reads the installed and the pending release the
// node's Guard last reported. A held release (jobs.PocketID3UpgradeHeld) is not
// pending: it is neither offered to the owner nor started automatically.
func nodeStackKitsReleases(worker *controlplane.Worker) (installed, available string) {
	installed, available = jobs.ReportedStackKitsReleases(worker)
	if previous := controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed); previous != "" {
		// The node runs, or was to run, the CLI of an update that did not
		// succeed; the home is still on the previous release, so the update
		// stays offered, also while the Guard reports no release.
		if available == "" {
			available = installed
		}
		if target, ok := controlplane.WorkerStackKitsTargetOf(worker); ok && available == "" {
			available = target.Version
		}
		installed = previous
	}
	if installed != "" && jobs.UpgradeSourceTooOld(installed) {
		available = ""
	}
	if controlplane.StackKitsUpdatesOnHold {
		available = ""
	}
	if available != "" && (jobs.PocketID3UpgradeHeld(installed, available) || stackKitsReleaseLowers(installed, available)) {
		available = ""
	}
	return installed, available
}

// requireUpgradeNotHeld refuses an upgrade before a job exists when it crosses
// the held Pocket ID step or the node reports no installed release.
func (o *Orchestrator) requireUpgradeNotHeld(ctx context.Context, request jobs.StackKitLifecycleRequest) error {
	if controlplane.StackKitsUpdatesOnHold {
		return fmt.Errorf("%w: %w", ErrStackKitLifecycleUnavailable, jobs.ErrStackKitsUpdatesOnHold)
	}
	if o.workerStore == nil {
		return nil // no node record exists; the dispatch check still applies
	}
	worker, err := o.workerStore.GetWorker(ctx, request.TenantID, request.AgentID)
	if err != nil {
		return fmt.Errorf("read the node's StackKits release before the upgrade: %w", err)
	}
	installed, unfinished := "", false
	if worker != nil {
		if stackKitsUpgradeSucceeded(worker, request.TargetRelease) {
			return fmt.Errorf("%w: the homelab already runs StackKits %s", ErrStackKitLifecycleUnavailable, request.TargetRelease)
		}
		installed, _ = jobs.ReportedStackKitsReleases(worker)
		// A home whose last update did not succeed is judged by the release it
		// is on, not by the newer CLI its node already runs.
		if previous := controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed); previous != "" {
			installed, unfinished = previous, true
		}
	}
	if installed != "" && jobs.UpgradeSourceTooOld(installed) {
		return fmt.Errorf("%w: %w", ErrStackKitLifecycleUnavailable, jobs.ErrUpgradeSourceTooOld)
	}
	if stackKitsReleaseLowers(installed, request.TargetRelease) {
		return fmt.Errorf("%w: the homelab already runs StackKits %s", ErrStackKitLifecycleUnavailable, installed)
	}
	if jobs.PocketID3UpgradeHeld(installed, request.TargetRelease) {
		return fmt.Errorf("%w: %w", ErrStackKitLifecycleUnavailable, jobs.ErrPocketID3UpgradeHeld)
	}
	if installed != "" && !unfinished && jobs.UpgradeNeedsTargetCLI(installed) {
		return o.requireNoStoppedService(ctx, request)
	}
	return nil
}

// EvaluateStackKitsUpdate starts a node's pending update when its setting is
// automatic, or when the release carries a security patch for the node and
// the remote-action guard admits the node's security-update tier (no tier is
// admitted before the legal approval of its Terms text). It is
// idempotent and bounded: a release is claimed once per node in the worker
// row before the job is queued. A stack with another operation in flight, a
// locked service or a server under maintenance is left for a later
// evaluation, as the owner's Approve would be refused there. Nothing starts
// while the node's installed release, its use cases or the release notes are
// unknown. It returns the started job, if any.
func (o *Orchestrator) EvaluateStackKitsUpdate(ctx context.Context, tenantID, workerID string) (string, error) {
	store, err := o.stackKitsUpdateStore()
	if err != nil {
		return "", err
	}
	worker, err := o.ownedStackKitsWorker(ctx, tenantID, "", workerID)
	if err != nil {
		return "", err
	}
	installed, available := nodeStackKitsReleases(worker)
	if available == "" || strings.TrimSpace(worker.StackID) == "" || strings.TrimSpace(worker.OwnerSubjectID) == "" {
		return "", nil
	}
	if _, ok := stackkitrelease.ParseReleaseVersion(installed); !ok {
		return "", nil
	}
	proposal, resolved := o.stackKitsProposal(ctx, worker, installed, available)
	if !resolved {
		return "", nil
	}
	var started *controlplane.WorkerStackKitsUpdateAttempt
	if attempt, ok := controlplane.WorkerStackKitsUpdateAttemptOf(worker); ok {
		started = &attempt
	}
	var target *controlplane.WorkerStackKitsTarget
	if recorded, ok := controlplane.WorkerStackKitsTargetOf(worker); ok {
		target = &recorded
	}
	behavior := controlplane.WorkerStackKitsUpdateBehaviorOf(worker).Behavior
	start := stackkitsupdate.Decide(behavior, proposal, started, target, o.securityRemoteActionAdmitted(ctx, tenantID, worker))
	if start == stackkitsupdate.StartNone {
		return "", nil
	}
	if blocked, blockedErr := o.stackKitsUpdateBlocked(ctx, tenantID, worker.StackID, workerID); blockedErr != nil || blocked {
		return "", blockedErr
	}
	attempt := controlplane.WorkerStackKitsUpdateAttempt{Version: available, Trigger: string(start), StartedAt: time.Now().UTC()}
	if start == stackkitsupdate.StartSecurity {
		for _, change := range proposal.Security.Changes {
			attempt.Patched = append(attempt.Patched, controlplane.StackKitsPatchNote{App: change.Scope, Text: change.Text})
		}
	}
	claimed, err := store.ClaimWorkerStackKitsUpdateAttempt(ctx, tenantID, workerID, attempt)
	if err != nil || !claimed {
		return "", err
	}
	// The same governed upgrade the owner's Approve starts: the Guard runs it
	// on the node's installed CLI, verifies it and rolls back on failure.
	jobID, err := o.EnqueueStackKitLifecycle(ctx, jobs.StackKitLifecycleRequest{
		StackID: worker.StackID, TenantID: tenantID, OwnerID: worker.OwnerSubjectID, AgentID: workerID,
		Operation: jobs.StackKitLifecycleUpgrade, OwnerApproved: true, TargetRelease: available,
	})
	if err != nil {
		if releaseErr := store.ReleaseWorkerStackKitsUpdateAttempt(ctx, tenantID, workerID, available); releaseErr != nil {
			o.log.Warn("stackkits_update_attempt_release_failed", "worker_id", workerID, "error", releaseErr.Error())
		}
		return "", fmt.Errorf("start the %s StackKits update: %w", start, err)
	}
	if err := store.RecordWorkerStackKitsUpdateAttemptJob(ctx, tenantID, workerID, available, jobID); err != nil {
		o.log.Warn("stackkits_update_attempt_job_unrecorded", "worker_id", workerID, "job_id", jobID, "error", err.Error())
	}
	o.log.Info("stackkits_update_started", "worker_id", workerID, "stack_id", worker.StackID, "release", available, "trigger", string(start), "job_id", jobID)
	return jobID, nil
}

// appliedStateRetry is how long a home whose state could not be read after an
// update waits for the next try.
const appliedStateRetry = 6 * time.Hour

// VerifyAfterStackKitsUpdate reads anew what a home runs after an update or a way
// back. The change itself proves no list of applications, so the record stays
// unverified, and nothing that needs an installed application finds one, until a
// Verify with the release the node now runs. A server the owner stopped or gives
// up is left alone. It returns the started job, if any.
func (o *Orchestrator) VerifyAfterStackKitsUpdate(ctx context.Context, tenantID, workerID string) (string, error) {
	reads, ok := firstStore[controlplane.AppliedStateReads]([]any{o.cfg.StackStore, o.stackStore, o.workerStore, o.jobStore})
	servers := o.canonicalServerRuntimeStore()
	if !ok || servers == nil {
		return "", nil
	}
	worker, err := o.ownedStackKitsWorker(ctx, tenantID, "", workerID)
	if err != nil || strings.TrimSpace(worker.StackID) == "" || strings.TrimSpace(worker.OwnerSubjectID) == "" {
		return "", err
	}
	unread, err := reads.UnreadAppliedStates(ctx, tenantID, worker.StackID)
	if errors.Is(err, controlplane.ErrAppliedStateNotProvisioned) || err == nil && len(unread) == 0 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	installed, _ := jobs.ReportedStackKitsReleases(worker)
	target, recorded := controlplane.WorkerStackKitsTargetOf(worker)
	if installed == "" || controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed) != "" ||
		recorded && target.Outcome == controlplane.StackKitsTargetSucceeded && stackKitsReleaseLowers(target.Version, installed) {
		return "", nil // the node does not run the release of the update yet
	}
	readable, err := o.readableNodes(ctx, servers, tenantID, workerID, worker.StackID, unread)
	if err != nil {
		return "", err
	}
	for _, node := range readable {
		claimed, err := reads.ClaimAppliedStateRead(ctx, tenantID, workerID, worker.StackID, node, appliedStateRetry)
		if err != nil || !claimed {
			return "", err
		}
		// A start that fails waits like a Verify that fails.
		jobID, err := o.EnqueueStackKitLifecycle(ctx, jobs.StackKitLifecycleRequest{
			StackID: worker.StackID, TenantID: tenantID, OwnerID: worker.OwnerSubjectID, AgentID: workerID,
			Operation: jobs.StackKitLifecycleVerify, AfterUpdateRead: true,
		})
		if err != nil {
			return "", fmt.Errorf("read the home after its update: %w", err)
		}
		o.log.Info("applied_state_verify_started", "worker_id", workerID, "stack_id", worker.StackID, "release", installed, "job_id", jobID)
		return jobID, nil
	}
	return "", nil
}

// readableNodes returns the unread nodes on the worker's own server, none while
// the owner stopped it or gives it up.
func (o *Orchestrator) readableNodes(ctx context.Context, servers controlplane.ServerRuntimeStore, tenantID, workerID, stackID string, unread []controlplane.UnreadAppliedState) ([]controlplane.UnreadAppliedState, error) {
	deployment, err := servers.ListServerRuntimesByTenant(ctx, tenantID, stackID)
	if err != nil {
		return nil, err
	}
	var readable []controlplane.UnreadAppliedState
	for _, server := range jobs.AppliedStateActiveServers(deployment, stackID) {
		if server.WorkerID != workerID || server.LifecycleState != string(serverregistry.LifecycleActive) ||
			server.DesiredState != string(serverregistry.DesiredRunning) {
			continue
		}
		for _, node := range unread {
			if jobs.AppliedStateServerForNode(deployment, stackID, node.NodeRef) == server.ID {
				readable = append(readable, node)
			}
		}
	}
	return readable, nil
}

// afterUpdateReadWanted looks once more when the read starts, which can be long
// after VerifyAfterStackKitsUpdate asked for it.
func (o *Orchestrator) afterUpdateReadWanted(ctx context.Context, req jobs.StackKitLifecycleRequest, jobID string) (bool, error) {
	reads, ok := firstStore[controlplane.AppliedStateReads]([]any{o.cfg.StackStore, o.stackStore, o.workerStore, o.jobStore})
	servers := o.canonicalServerRuntimeStore()
	if !ok || servers == nil {
		return false, nil
	}
	unread, err := reads.UnreadAppliedStates(ctx, req.TenantID, req.StackID)
	if err != nil {
		return false, err
	}
	readable, err := o.readableNodes(ctx, servers, req.TenantID, req.AgentID, req.StackID, unread)
	if err != nil || len(readable) == 0 {
		return false, err
	}
	return reads.AppliedStateReadAlone(ctx, req.TenantID, req.StackID, jobID)
}

// securityRemoteActionAdmitted asks the remote-action guard whether kombify may
// start a security patch on this node without the owner's click. It reads
// the node's effective security-update tier fail-closed and logs every
// refusal reason; today every tier is refused.
func (o *Orchestrator) securityRemoteActionAdmitted(ctx context.Context, tenantID string, worker *controlplane.Worker) bool {
	if worker == nil {
		return false
	}
	observed := controlplane.SecurityNodeObserved(worker, time.Now())
	tier := controlplane.EffectiveSecurityUpdateTier(ctx, o.workerStore, tenantID, worker.ID)
	err := securityupdate.AuthorizeRemoteAction(securityupdate.RemoteActionRequest{Tier: tier, NodeObserved: observed})
	if err != nil {
		o.log.Info("security_remote_action_refused", "worker_id", worker.ID, "tier", string(tier), "reason", securityupdate.RefusalReason(err))
		return false
	}
	return true
}

// stackKitsUpdateBlocked reports what keeps an update from starting now: a
// queued, running or waiting operation on the stack, a locked or stopped service, or a
// server of the stack under maintenance. The owner's Approve route refuses the
// same; a state that cannot be read blocks.
func (o *Orchestrator) stackKitsUpdateBlocked(ctx context.Context, tenantID, stackID, agentID string) (bool, error) {
	if o.jobStore == nil {
		return true, ErrStackKitsUpdateUnavailable
	}
	if store := o.effectiveStackStore(); store != nil {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return true, err
		}
		// An update waits for a change of the home's address to end.
		if change, err := controlplane.HomeReachChangeOf(stack.Config); err != nil || change != nil && change.Open {
			return true, err
		}
	}
	recent, err := o.jobStore.ListJobsByStack(ctx, tenantID, stackID, 50)
	if err != nil {
		return true, err
	}
	for _, job := range recent {
		switch strings.ToLower(job.State) {
		case "pending", "queued", "running", "waiting", "provisioning":
			return true, nil
		}
	}
	candidates := []any{o.cfg.StackStore, o.stackStore, o.workerStore, o.jobStore}
	services, ok := firstStore[controlplane.ServiceRuntimeStore](candidates)
	if !ok {
		return true, ErrStackKitsUpdateUnavailable
	}
	rows, err := services.ListServiceRuntimes(ctx, tenantID, stackID, "")
	if err != nil {
		return true, err
	}
	for i := range rows {
		if rows[i].MutationLock.Locked() {
			return true, nil
		}
	}
	if len(ownerStoppedServices(rows)) != 0 {
		return true, nil
	}
	maintenance, ok := firstStore[controlplane.ServerMaintenanceStore](candidates)
	if !ok {
		return true, ErrStackKitsUpdateUnavailable
	}
	_, err = maintenance.ActiveServerMaintenanceJob(ctx, tenantID, controlplane.ServerMaintenanceScope{AgentID: agentID, StackID: stackID})
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	return true, err
}

func firstStore[T any](candidates []any) (T, bool) {
	for _, candidate := range candidates {
		if store, ok := candidate.(T); ok && candidate != nil {
			return store, true
		}
	}
	var zero T
	return zero, false
}
