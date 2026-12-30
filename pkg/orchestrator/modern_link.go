package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/releasechannel"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The renewal of Modern Homelab links (brief
// docs/plans/modern-homelab-brief-s7-link-renewal.md): the terminal-job
// observer keeps each homelab's link row, and the sweeper enqueues a renewal
// job for every row that is due.
const (
	// LinkRenewalInterval is the time between two sweeper passes.
	LinkRenewalInterval = 5 * time.Minute

	linkRenewalLock          = "orchestrator/link-renewal"
	linkRenewalTenantPage    = 100
	linkRenewalMaxTenants    = 1000
	linkRenewalMaxDispatches = 50
	linkRenewalClaimFor      = 30 * time.Minute
	linkRenewalStep          = "Queued to renew the connection between home and cloud"
)

// federationLinks is the link row store: the canonical Postgres store keeps
// it; a store without it keeps no rows and the renewal stays off.
func (o *Orchestrator) federationLinks() controlplane.FederationLinkStore {
	if o == nil || o.jobStore == nil {
		return nil
	}
	store, _ := o.jobStore.(controlplane.FederationLinkStore)
	return store
}

func (o *Orchestrator) federationLinkReader() jobs.FederationLinkReader {
	if store := o.federationLinks(); store != nil {
		return store
	}
	return nil
}

// observeModernLink writes the link row from a terminal job (decision 3): a
// completed Modern rollout that verified the link, a terminal renewal, and a
// completed deletion, which deletes the row. It is idempotent: the same job
// observed again writes nothing.
func (o *Orchestrator) observeModernLink(ctx context.Context, job jobs.JobSnapshot) error {
	store := o.federationLinks()
	if store == nil || job.TargetType != targetTypeStack {
		return nil
	}
	tenantID := firstNonEmptyJobString(job, "tenant_id")
	stackID := strings.TrimSpace(job.TargetID)
	if tenantID == "" || stackID == "" {
		return nil
	}
	finishedAt := time.Now().UTC()
	if job.CompletedAt != nil {
		finishedAt = job.CompletedAt.UTC()
	}
	switch job.Type {
	case jobs.JobTypeDeploy:
		if job.State != jobs.JobStateCompleted || job.Result[jobs.ModernRolloutField] == nil {
			return nil
		}
		next, ok, err := jobs.ModernLinkFromRollout(tenantID, stackID, job.ID, finishedAt, job.Result)
		if err != nil {
			// A completed rollout without the facts of its link cannot be
			// renewed; retrying the observer would not change the result.
			o.log.Warn("modern_link_row_not_written", "job_id", job.ID, "stack_id", stackID, "error", err)
			return nil
		}
		if !ok {
			return nil
		}
		return store.UpdateFederationLink(ctx, tenantID, stackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
			return jobs.MergeModernLinkFromRollout(current, next), nil
		})
	case jobs.JobTypeModernLinkRenew:
		record, _ := jobs.ParseModernLinkRenewal(job.Result)
		return store.UpdateFederationLink(ctx, tenantID, stackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
			return jobs.ApplyModernLinkRenewal(current, record, job.ID, finishedAt), nil
		})
	case jobs.JobTypeHomelabIdentityJoin:
		// A Cloud member's confirmation at home (S6a2) records its bundle and
		// sign-in in the link row, whether the job ended confirmed or not.
		record, ok := jobs.ParseModernMemberConfirmation(job.Result)
		if !ok {
			return nil
		}
		return store.UpdateFederationLink(ctx, tenantID, stackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
			return jobs.ApplyModernMemberConfirmation(current, record, job.ID, finishedAt), nil
		})
	case jobs.JobTypeDestroy:
		if job.State != jobs.JobStateCompleted {
			return nil
		}
		err := store.DeleteFederationLink(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil
		}
		return err
	}
	return nil
}

// removeModernLink marks a homelab's link row removed when its deletion is
// requested (decision 4): from here on no renewal is due, a running one stops
// before its next lease, and no write brings the row back.
func (o *Orchestrator) removeModernLink(ctx context.Context, tenantID, stackID string) error {
	store := o.federationLinks()
	if store == nil {
		return nil
	}
	now := time.Now().UTC()
	return store.UpdateFederationLink(ctx, tenantID, stackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
		if current == nil || current.State == controlplane.FederationLinkRemoved {
			return nil, nil
		}
		next := *current
		next.State, next.ClaimedUntil, next.UpdatedAt = controlplane.FederationLinkRemoved, nil, now
		return &next, nil
	})
}

// LinkRenewalSweeperConfig wires the sweeper.
type LinkRenewalSweeperConfig struct {
	Directory controlplane.DriftScheduleTenantDirectory
	Interval  time.Duration
	Now       func() time.Time
	OnError   func(error)
	// Lock serializes passes across service instances. Nil keeps the
	// in-process mutex only.
	Lock *backgroundlock.Locker
	// Enabled reports whether the link contract is released; while it is
	// not, a pass does nothing. Nil reads MinFederationLinkKeyRelease.
	Enabled func() bool
}

// LinkRenewalSweeper enqueues the renewal of every due Modern Homelab link.
type LinkRenewalSweeper struct {
	orch *Orchestrator
	cfg  LinkRenewalSweeperConfig
	mu   sync.Mutex
	// cursor is the last tenant a pass finished; the next pass resumes after
	// it and wraps at the end, so a bounded pass reaches every tenant in turn.
	cursor string
}

// NewLinkRenewalSweeper builds the sweeper.
func (o *Orchestrator) NewLinkRenewalSweeper(cfg LinkRenewalSweeperConfig) (*LinkRenewalSweeper, error) {
	if o == nil || cfg.Directory == nil {
		return nil, fmt.Errorf("link renewal sweeper requires the orchestrator and the tenant directory")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = LinkRenewalInterval
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Enabled == nil {
		cfg.Enabled = func() bool { return stackkitcommand.MinFederationLinkKeyRelease != "" }
	}
	return &LinkRenewalSweeper{orch: o, cfg: cfg}, nil
}

// Run sweeps on the interval until the context ends.
func (s *LinkRenewalSweeper) Run(ctx context.Context) {
	if s == nil {
		return
	}
	s.pass(ctx)
	ticker := time.NewTicker(s.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pass(ctx)
		}
	}
}

func (s *LinkRenewalSweeper) pass(ctx context.Context) {
	var err error
	if _, lockErr := s.cfg.Lock.Run(ctx, linkRenewalLock, func(passCtx context.Context) {
		_, err = s.SweepOnce(passCtx)
	}); lockErr != nil {
		err = lockErr
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		s.report(err)
	}
}

func (s *LinkRenewalSweeper) report(err error) {
	if s.cfg.OnError != nil {
		s.cfg.OnError(err)
	}
}

// SweepOnce runs one bounded pass and returns the enqueued renewal job ids.
// It never waits for a job.
func (s *LinkRenewalSweeper) SweepOnce(ctx context.Context) ([]string, error) {
	if s == nil || s.orch == nil {
		return nil, fmt.Errorf("link renewal sweeper is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.cfg.Enabled() {
		return nil, nil
	}
	store := s.orch.federationLinks()
	if store == nil || s.orch.jobStore == nil {
		return nil, nil
	}
	started := []string{}
	start := s.cursor
	after, wrapped := start, false
	for visited := 0; visited < linkRenewalMaxTenants; {
		tenants, err := s.cfg.Directory.ListDriftScheduleTenants(ctx, after, linkRenewalTenantPage)
		if err != nil {
			return started, err
		}
		if len(tenants) == 0 {
			if wrapped || start == "" {
				s.cursor = ""
				return started, nil
			}
			after, wrapped = "", true
			continue
		}
		for _, tenantID := range tenants {
			if wrapped && tenantID > start {
				// Every tenant had its turn in this pass.
				return started, nil
			}
			before := after
			after = tenantID
			s.cursor = tenantID
			if !releasechannel.OwnsTenant(tenantID) {
				continue
			}
			visited++
			if err := ctx.Err(); err != nil {
				s.cursor = before
				return started, err
			}
			links, err := store.ListFederationLinks(ctx, tenantID)
			if err != nil {
				s.report(fmt.Errorf("link renewal: list links of tenant %s: %w", tenantID, err))
				continue
			}
			if len(links) == 0 {
				continue
			}
			var runtimes []controlplane.ServerRuntime
			runtimesKnown := false
			if serverStore := s.orch.canonicalServerRuntimeStore(); serverStore != nil {
				if loaded, loadErr := serverStore.ListServerRuntimesByTenant(ctx, tenantID, ""); loadErr == nil {
					runtimes, runtimesKnown = loaded, true
				}
			}
			for _, link := range links {
				if len(started) >= linkRenewalMaxDispatches {
					// This tenant is not finished: the next pass starts with it.
					s.cursor = before
					return started, nil
				}
				now := s.cfg.Now().UTC()
				if !linkRenewalDue(link, now, runtimes) {
					continue
				}
				jobID, err := s.dispatch(ctx, store, link, runtimes, runtimesKnown, now)
				if err != nil {
					s.report(fmt.Errorf("link renewal of stack %s: %w", link.StackID, err))
					continue
				}
				if jobID != "" {
					started = append(started, jobID)
				}
			}
		}
	}
	return started, nil
}

// Never accelerate a transport failure, changed binding or needs-person refusal.
func linkAwaitingAddress(link controlplane.FederationLink, now time.Time) bool {
	return link.Outcome == controlplane.FederationLinkFailed &&
		link.ReasonCode == stackkitcommand.LinkReasonCloudNoPublicAddress &&
		link.ReasonServerID == link.CloudServerID && link.CloudServerID != "" &&
		link.HomeServerID != "" && link.HomeServerID != link.CloudServerID &&
		link.TenantID != "" && link.StackID != "" &&
		!link.SourceAt.IsZero() && link.SourceJobID != "" &&
		now.Sub(link.SourceAt) >= LinkRenewalInterval &&
		stackkitcommand.ValidLinkPeerAddress(link.CloudAddress)
}

func onlineLinkPeer(link controlplane.FederationLink, id string, now time.Time, runtimes []controlplane.ServerRuntime) *controlplane.ServerRuntime {
	var peer *controlplane.ServerRuntime
	for i := range runtimes {
		server := &runtimes[i]
		if server.ID != id {
			continue
		}
		if peer != nil || server.TenantID != link.TenantID || server.StackID != link.StackID ||
			strings.TrimSpace(server.OwnerSubjectID) == "" ||
			!jobs.ModernLinkServerOnline(id, runtimes[i:i+1], now) ||
			!server.LastHeartbeatAt.After(link.SourceAt) || server.LastHeartbeatAt.After(now) {
			return nil
		}
		peer = server
	}
	return peer
}

// The tenant snapshot is only a wake-up hint. The job still resolves both
// approved agents and re-reads the exact address before its first command.
func linkAddressReturned(link controlplane.FederationLink, now time.Time, runtimes []controlplane.ServerRuntime) bool {
	if !linkAwaitingAddress(link, now) {
		return false
	}
	home := onlineLinkPeer(link, link.HomeServerID, now, runtimes)
	cloud := onlineLinkPeer(link, link.CloudServerID, now, runtimes)
	if home == nil || cloud == nil || home.OwnerSubjectID != cloud.OwnerSubjectID {
		return false
	}
	address, ok := jobs.ServerPublicIPv4(cloud.Metadata)
	return ok && address.String() == link.CloudAddress
}

// Decision 6. The ordinary backoff still applies while an address is absent.
// The original address in an online pair's inventory can end that wait.
func linkRenewalDue(link controlplane.FederationLink, now time.Time, runtimes []controlplane.ServerRuntime) bool {
	if link.State != controlplane.FederationLinkActive ||
		(link.ClaimedUntil != nil && now.Before(*link.ClaimedUntil)) {
		return false
	}
	if now.Before(link.NextAttemptAt) && !linkAddressReturned(link, now, runtimes) {
		return false
	}
	if link.Outcome == controlplane.FederationLinkNeedsPerson && !jobs.ModernLinkRecheckable(link) {
		return false
	}
	return len(jobs.ModernLinkDue(link, now)) != 0
}

// Do not mark a newer decision offline or claim a different binding from
// an earlier tenant snapshot. Every writer rechecks eligibility under lock.
func sameDueLink(current *controlplane.FederationLink, listed controlplane.FederationLink, now time.Time, runtimes []controlplane.ServerRuntime) bool {
	return current != nil && current.TenantID == listed.TenantID && current.StackID == listed.StackID &&
		current.SourceJobID == listed.SourceJobID && current.SourceAt.Equal(listed.SourceAt) &&
		current.BindingHash == listed.BindingHash && current.UpdatedAt.Equal(listed.UpdatedAt) &&
		linkRenewalDue(*current, now, runtimes)
}

// dispatch applies decision 7 to one due row: other work on the stack skips
// it, an offline server records waiting, and otherwise the row is claimed and
// the renewal enqueued.
func (s *LinkRenewalSweeper) dispatch(ctx context.Context, store controlplane.FederationLinkStore, link controlplane.FederationLink, runtimes []controlplane.ServerRuntime, runtimesKnown bool, now time.Time) (string, error) {
	history, err := s.orch.jobStore.ListJobsByStack(ctx, link.TenantID, link.StackID, jobs.NoApplyJobScanLimit)
	if err != nil {
		return "", err
	}
	for _, job := range history {
		state := strings.ToLower(strings.TrimSpace(job.State))
		if state == persistentStatePending && job.Type == string(jobs.JobTypeModernLinkRenew) &&
			!job.CreatedAt.IsZero() && now.Sub(job.CreatedAt) >= linkRenewalClaimFor {
			// The row is due, so the claim its enqueue wrote has lapsed: a
			// renewal still pending since then was lost (an instance stopped
			// holding it, or its enqueue failed). It is ended only while still
			// pending, so a job any instance has started is never hit; a
			// stranded one would otherwise block the renewal for good.
			ended, endErr := store.EndPendingLinkRenewal(ctx, link.TenantID, link.StackID, job.ID, "stranded: its claim lapsed before it started", now)
			if endErr != nil {
				return "", endErr
			}
			if ended {
				continue
			}
			return "", nil
		}
		if state == persistentStatePending || state == string(jobs.JobStateRunning) || state == string(jobs.JobStateWaiting) {
			return "", nil
		}
	}
	if runtimesKnown {
		for _, serverID := range []string{link.HomeServerID, link.CloudServerID} {
			if !jobs.ModernLinkServerOnline(serverID, runtimes, now) {
				return "", store.UpdateFederationLink(ctx, link.TenantID, link.StackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
					if !sameDueLink(current, link, now, runtimes) ||
						(current.Outcome == controlplane.FederationLinkWaiting && current.ReasonServerID == serverID) {
						return nil, nil
					}
					next := *current
					next.Outcome, next.ReasonCode, next.ReasonServerID = controlplane.FederationLinkWaiting, jobs.ModernLinkReasonServerOffline, serverID
					next.UpdatedAt = now
					return &next, nil
				})
			}
		}
	}
	claimed := false
	claimUntil := now.Add(linkRenewalClaimFor)
	if err := store.UpdateFederationLink(ctx, link.TenantID, link.StackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
		if !sameDueLink(current, link, now, runtimes) {
			return nil, nil
		}
		next := *current
		next.ClaimedUntil, next.UpdatedAt = &claimUntil, now
		claimed = true
		return &next, nil
	}); err != nil || !claimed {
		return "", err
	}
	jobID, err := s.orch.enqueueModernLinkRenewal(ctx, link)
	if err != nil {
		_ = store.UpdateFederationLink(ctx, link.TenantID, link.StackID, func(current *controlplane.FederationLink) (*controlplane.FederationLink, error) {
			if current == nil || current.ClaimedUntil == nil || !current.ClaimedUntil.Equal(claimUntil) {
				return nil, nil
			}
			next := *current
			next.ClaimedUntil = nil
			return &next, nil
		})
		return "", err
	}
	return jobID, nil
}

// enqueueModernLinkRenewal enqueues one renewal job of the stack, with the
// stack's identity, so StartJob gives it the stack's execution fence.
func (o *Orchestrator) enqueueModernLinkRenewal(ctx context.Context, link controlplane.FederationLink) (string, error) {
	stackStore := o.effectiveStackStore()
	if stackStore == nil {
		return "", fmt.Errorf("the canonical stack store is required")
	}
	record, err := stackStore.GetStack(ctx, link.TenantID, link.StackID)
	if err != nil {
		return "", err
	}
	if record.DeletedAt != nil || strings.TrimSpace(record.OwnerSubjectID) == "" {
		return "", fmt.Errorf("the stack is deleted or has no owner")
	}
	unlockStack := o.stackLocks.lock(link.StackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()
	stack, err := o.findStackForJob(ctx, link.StackID, ProvisionStackOptions{
		RequestContext: ctx, TenantID: link.TenantID, OwnerID: record.OwnerSubjectID,
	})
	if err != nil {
		return "", err
	}
	jobID := jobs.NewID()
	job := &jobs.Job{
		ID: jobID, Type: jobs.JobTypeModernLinkRenew, TargetType: targetTypeStack, TargetID: stack.id, TargetName: stack.name,
		Payload: map[string]interface{}{
			"trigger_type": "scheduled",
			"tenant_id":    stack.tenantID,
			"owner_id":     stack.ownerID,
		},
		MaxAttempts: 1,
	}
	jobID, err = o.createJobRecordForStack(ctx, stack, jobID, string(jobs.JobTypeModernLinkRenew), linkRenewalStep, job.Payload, nil)
	if err != nil {
		return "", err
	}
	job.ID = jobID
	if err := o.enqueueWithSync(job, stack.tenantID); err != nil {
		// The pending record must not outlive a failed enqueue: nothing
		// would ever run it, and it would hold the stack's renewal.
		if store := o.federationLinks(); store != nil {
			if _, endErr := store.EndPendingLinkRenewal(ctx, stack.tenantID, stack.id, jobID, "not enqueued: "+err.Error(), time.Now().UTC()); endErr != nil {
				o.log.Warn("modern_link_renewal_end_failed", "job_id", jobID, "error", endErr)
			}
		}
		return "", err
	}
	o.log.Info("modern_link_renewal_enqueued", "job_id", jobID, "stack_id", stack.id)
	return jobID, nil
}
