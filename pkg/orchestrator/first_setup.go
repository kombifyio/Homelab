package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// FirstSetupAnswer is the owner's approval as their own sign-in sent it: the
// digest and the time limit of the document they were shown.
type FirstSetupAnswer struct {
	Digest    string
	ApproveBy time.Time
}

// FirstSetupSources read the server side of a first setup. Without them no
// deploy changes a server.
type FirstSetupSources struct {
	// Installations is what already runs on one server of this household.
	Installations func(ctx context.Context, tenantID, ownerID, serverID string) (jobs.FirstSetupState, error)
	AskAccess     func(ctx context.Context, server *controlplane.ServerRuntime) error
	Access        func(ctx context.Context, server *controlplane.ServerRuntime, approval string, asked time.Time) (jobs.IndependentAccess, error)
}

var errFirstSetupUnavailable = errors.New("the record of what runs on the server is unavailable")

// ConfigureFirstSetup installs the sources once the control plane has them.
func (o *Orchestrator) ConfigureFirstSetup(sources FirstSetupSources) {
	o.firstSetup.Store(&sources)
}

func (o *Orchestrator) firstSetupServer(ctx context.Context, tenantID, ownerID, serverID string) (*controlplane.ServerRuntime, *FirstSetupSources, error) {
	sources, store := o.firstSetup.Load(), o.canonicalServerRuntimeStore()
	if store == nil {
		return nil, nil, errFirstSetupUnavailable
	}
	server, err := store.GetServerRuntime(ctx, tenantID, serverID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errFirstSetupUnavailable, err)
	}
	if server == nil || server.ID != serverID || server.TenantID != tenantID || server.OwnerSubjectID != ownerID || tenantID == "" || ownerID == "" || server.DecommissionedAt != nil || server.DesiredState == "decommissioned" {
		return nil, nil, fmt.Errorf("%w: another household's server", errFirstSetupUnavailable)
	}
	return server, sources, nil
}

// FirstSetupState implements jobs.FirstSetupAuthority. A server kombify created
// and one whose home already runs are not asked about.
func (o *Orchestrator) FirstSetupState(ctx context.Context, tenantID, ownerID, stackID, serverID string) (jobs.FirstSetupState, error) {
	server, sources, err := o.firstSetupServer(ctx, tenantID, ownerID, serverID)
	if err != nil {
		return jobs.FirstSetupState{}, err
	}
	if server.LeaseID != "" {
		return jobs.FirstSetupState{Unaffected: true}, nil
	}
	runs, err := o.homeRunsOn(ctx, server, stackID)
	if err != nil {
		return jobs.FirstSetupState{}, err
	}
	if runs {
		return jobs.FirstSetupState{Unaffected: true}, nil
	}
	if sources == nil || sources.Installations == nil {
		return jobs.FirstSetupState{}, errFirstSetupUnavailable
	}
	state, err := sources.Installations(ctx, tenantID, ownerID, serverID)
	if err != nil || len(state.Runtime.Changes()) == 0 {
		return state, err
	}
	if o.workerStore == nil || server.WorkerID == "" {
		return jobs.FirstSetupState{}, errFirstSetupUnavailable
	}
	worker, err := o.workerStore.GetWorker(ctx, tenantID, server.WorkerID)
	if err != nil {
		return jobs.FirstSetupState{}, fmt.Errorf("%w: %w", errFirstSetupUnavailable, err)
	}
	state.Prepares = advertisesStackKitCapabilities(worker, stackkitcommand.HostRuntimePrepareCapability)
	return state, nil
}

// homeRunsOn reports whether this home was already set up on the server. The
// server's own report comes first; the stack-level applied plan stands in only
// for a server that reports nothing about homes while serving that stack alone.
func (o *Orchestrator) homeRunsOn(ctx context.Context, server *controlplane.ServerRuntime, stackID string) (bool, error) {
	stacks := o.effectiveStackStore()
	if stacks == nil {
		return false, errFirstSetupUnavailable
	}
	stack, err := stacks.GetStack(ctx, server.TenantID, stackID)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errFirstSetupUnavailable, err)
	}
	servers := o.canonicalServerRuntimeStore()
	applied, _ := servers.(controlplane.AppliedStateReader)
	return jobs.HomeOnServer(ctx, server, stack, o.workerStore, servers, applied, func() (string, error) {
		return o.AppliedPlanHash(ctx, stack, server.WorkerID)
	})
}

// AdmitExistingServerFirstSetup enforces the existing first-setup and
// container-runtime contract on paths that do not carry FirstSetupApproval or
// K22 independent access (joining an enrolled server to a running deployment or
// dispatching mutating StackKits lifecycle operations). A managed server, a
// server where this home already runs, or a clean already-prepared server with
// fresh searched inventory, ready Docker and no existing Home Assistant is
// admitted; anything else fails closed with its exact FirstSetupRefusal.
func (o *Orchestrator) AdmitExistingServerFirstSetup(ctx context.Context, tenantID, ownerID, stackID, serverID string) error {
	if o == nil || strings.TrimSpace(serverID) == "" {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupInventoryUnverified, Retryable: true, Cause: errFirstSetupUnavailable}
	}
	view, err := jobs.ViewFirstSetup(ctx, o, jobs.FirstSetupTarget{
		TenantID:  strings.TrimSpace(tenantID),
		OwnerID:   strings.TrimSpace(ownerID),
		StackID:   strings.TrimSpace(stackID),
		ServerIDs: []string{strings.TrimSpace(serverID)},
	})
	if err != nil {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupInventoryUnverified, Retryable: true, Cause: err}
	}
	if refusal := view.RuntimeRefusal(); refusal != nil {
		return refusal
	}
	if view.NeedsPreparation() {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupRuntimeApproval}
	}
	if !view.Reported || !view.Searched {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupInventoryUnverified, Retryable: true}
	}
	if len(view.Installations) > 0 {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalMissing}
	}
	return nil
}

// AskIndependentAccess implements jobs.FirstSetupAuthority.
func (o *Orchestrator) AskIndependentAccess(ctx context.Context, tenantID, ownerID, serverID string) error {
	server, sources, err := o.firstSetupServer(ctx, tenantID, ownerID, serverID)
	if err != nil {
		return err
	}
	if sources == nil || sources.AskAccess == nil {
		return errFirstSetupUnavailable
	}
	return sources.AskAccess(ctx, server)
}

// IndependentAccess implements jobs.FirstSetupAuthority.
func (o *Orchestrator) IndependentAccess(ctx context.Context, tenantID, ownerID, serverID, approval string, asked time.Time) (jobs.IndependentAccess, error) {
	server, sources, err := o.firstSetupServer(ctx, tenantID, ownerID, serverID)
	if err != nil {
		return jobs.IndependentAccess{}, err
	}
	if sources == nil || sources.Access == nil {
		return jobs.IndependentAccess{}, errFirstSetupUnavailable
	}
	return sources.Access(ctx, server, approval, asked)
}

// firstSetupApprovalStore finds the durable jobs that carry one approval.
type firstSetupApprovalStore interface {
	FirstSetupApprovalJobs(ctx context.Context, tenantID, stackID, digest string) ([]string, error)
}

// FirstSetupApprovalTaken implements jobs.FirstSetupAuthority. The record is
// the job row itself, written before the job can run.
func (o *Orchestrator) FirstSetupApprovalTaken(ctx context.Context, tenantID, stackID, digest, jobID string) (bool, error) {
	store, ok := o.jobStore.(firstSetupApprovalStore)
	if !ok {
		return false, errors.New("the record of used approvals is unavailable")
	}
	carriers, err := store.FirstSetupApprovalJobs(ctx, tenantID, stackID, digest)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(carriers, func(id string) bool { return id != jobID }), nil
}

// offerFirstSetup refuses a deploy up front while it would need an approval it
// does not carry, and hands out the document to approve. What the control plane
// cannot tell yet is left to the job: it waits for the inventory and refuses
// before its first command (jobs.admitFirstSetup).
func (o *Orchestrator) offerFirstSetup(ctx context.Context, stack *orchestratorStack, payload map[string]any, answer *FirstSetupAnswer) error {
	delete(payload, jobs.FirstSetupApprovalField)
	target, err := o.firstSetupTarget(ctx, stack, payload)
	var view jobs.FirstSetupView
	if err == nil {
		view, err = jobs.ViewFirstSetup(ctx, o, target)
	}
	if err != nil {
		return firstSetupNotCertain(answer, err)
	}
	if view.RuntimeReported() {
		if refusal := view.RuntimeRefusal(); refusal != nil {
			return refusal
		}
	}
	// Preparing Docker is asked first and on its own. A server whose Docker
	// does not run cannot show what else is on it.
	prepare := view.NeedsPreparation()
	switch {
	case !prepare && (!view.Searched || view.Unknown != ""):
		return firstSetupNotCertain(answer, nil)
	case !prepare && len(view.Installations) == 0:
		if answer != nil && answer.Digest != "" {
			// What was approved is no longer there to be changed.
			return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalChanged, Retryable: true}
		}
		return nil
	}
	if err = target.BindPlan(payload); err != nil {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalUnavailable, Cause: err}
	}
	release, err := jobs.TargetStackKitReleaseForStack(ctx, target.TenantID, target.StackID)
	if err != nil || release == nil {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalUnavailable, Retryable: true, Cause: errors.Join(errors.New("the StackKits release is unavailable"), err)}
	}
	target.Release = release.Receipt().Version
	if !release.ConfirmAccessSupported() {
		// No server gets the command from this release, so waiting for one is
		// no use and the approval could never be completed.
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalUnavailable, Retryable: true, Cause: fmt.Errorf("StackKits %s has no command to confirm a login", target.Release)}
	}
	document := func(by time.Time) *jobs.FirstSetupApproval {
		if prepare {
			return jobs.NewContainerRuntimeApproval(target, view, by)
		}
		return jobs.NewFirstSetupApproval(target, view.Installations, by)
	}
	now := time.Now().UTC()
	offer := document(now.Add(jobs.FirstSetupApprovalWindow))
	if err = o.requireConfirmAccessTool(ctx, target, offer.ServerIDs); err != nil {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupToolsPending, Retryable: true, Cause: err}
	}
	var approved *jobs.FirstSetupApproval
	if answer != nil {
		approved = document(answer.ApproveBy)
		if approved.Digest != answer.Digest || answer.ApproveBy.After(now.Add(jobs.FirstSetupApprovalWindow)) {
			return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalChanged, Offer: offer}
		}
		approved.DecidedAt = &now
	}
	refusal := jobs.CheckFirstSetupApproval(target, view.Installations, approved, now)
	if prepare {
		refusal = jobs.CheckContainerRuntimeApproval(target, view, approved, now)
	}
	if refusal != nil {
		return refusal
	}
	// An early answer only. Another replica can take the approval until the job
	// row exists; the store decides that (firstSetupApprovalTakenRefusal).
	taken, err := o.FirstSetupApprovalTaken(ctx, target.TenantID, target.StackID, approved.Digest, "")
	if err != nil {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalUnavailable, Retryable: true, Cause: err}
	}
	if taken {
		return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalUsed, Retryable: true, Offer: offer}
	}
	payload[jobs.FirstSetupApprovalField] = approved.Map()
	return nil
}

// firstSetupApprovalTakenRefusal answers a deploy whose approval another job
// took at the last moment, with a new document to approve.
func (o *Orchestrator) firstSetupApprovalTakenRefusal(ctx context.Context, stack *orchestratorStack, payload map[string]any) error {
	refusal := &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupApprovalUsed, Retryable: true}
	var again *jobs.FirstSetupRefusal
	if errors.As(o.offerFirstSetup(ctx, stack, maps.Clone(payload), nil), &again) {
		refusal.Offer = again.Offer
	}
	return refusal
}

// firstSetupNotCertain leaves an unread server to the job, but never takes an
// approval for it.
func firstSetupNotCertain(answer *FirstSetupAnswer, cause error) error {
	if answer == nil {
		return nil
	}
	return &jobs.FirstSetupRefusal{Reason: jobs.FirstSetupInventoryUnverified, Retryable: true, Cause: cause}
}

// firstSetupTarget names the same servers as the job: the ones the payload
// names and, for a Modern Homelab, both of its own. Its payload names only the
// server at home.
func (o *Orchestrator) firstSetupTarget(ctx context.Context, stack *orchestratorStack, payload map[string]any) (jobs.FirstSetupTarget, error) {
	target := jobs.FirstSetupTarget{TenantID: stack.tenantID, OwnerID: stack.ownerID, StackID: stack.id}
	workers, _ := payload["workers"].([]map[string]any)
	for _, worker := range workers {
		target.ServerIDs = append(target.ServerIDs, stringFromAny(worker["server_id"]))
	}
	if stackIsModernHomelab(stack) {
		binding, err := o.liveModernNodeBinding(ctx, stack)
		if err != nil {
			return target, err
		}
		target.CloudServerID = strings.TrimSpace(binding.CloudServerID)
		target.ServerIDs = append(target.ServerIDs, strings.TrimSpace(binding.HomeServerID), target.CloudServerID)
	}
	return target, nil
}

// requireConfirmAccessTool: the owner confirms their login with the StackKits
// command on the server. Right after connecting it is not there yet, so the
// approval waits until the server's Guard found it in the installed release.
func (o *Orchestrator) requireConfirmAccessTool(ctx context.Context, target jobs.FirstSetupTarget, servers []string) error {
	for _, serverID := range servers {
		server, _, err := o.firstSetupServer(ctx, target.TenantID, target.OwnerID, serverID)
		if err != nil {
			return err
		}
		if o.workerStore == nil || server.WorkerID == "" {
			return errFirstSetupUnavailable
		}
		worker, err := o.workerStore.GetWorker(ctx, target.TenantID, server.WorkerID)
		if err != nil {
			return err
		}
		installed, _ := jobs.ReportedStackKitsReleases(worker)
		if installed != "" && !stackKitsReleaseLowers(target.Release, installed) {
			if advertisesStackKitCapabilities(worker, stackkitcommand.ConfirmAccessCapability) {
				continue
			}
			return fmt.Errorf("the server has not reported the command to confirm a login in StackKits %q", installed)
		}
		if installed != "" {
			// A server that never ran a home is served the release of its first
			// setup, the way that setup asks for it itself.
			if err := o.admitFirstRolloutStackKitsRelease(ctx, jobs.FirstRolloutStackKitsRequest{
				TenantID: target.TenantID, OwnerID: target.OwnerID, StackID: target.StackID, AgentID: server.WorkerID, Release: target.Release,
			}); err != nil {
				return err
			}
		}
		return fmt.Errorf("the server runs StackKits %q and the setup needs %s", installed, target.Release)
	}
	return nil
}

// WithdrawFirstSetup ends an approved setup whose first command has not left
// yet. nil means the withdrawal is durable and nothing was sent. The write that
// ends the job also opens the home for a new setup.
func (o *Orchestrator) WithdrawFirstSetup(ctx context.Context, jobID string) error {
	if o == nil || o.queue == nil {
		return jobs.ErrApplicationConsentNotHeld
	}
	return o.queue.WithdrawApplicationConsent(ctx, jobID)
}
