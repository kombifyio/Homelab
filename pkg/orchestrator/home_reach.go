package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// HomeReachChange is one person's request to switch their home between "only at
// home" and its own kombify.me address.
type HomeReachChange struct {
	TenantID, OwnerID, StackID, ServerID, AgentID string
	// Target is stackkitcommand.HomeReachAway or HomeReachHome. While a change is
	// open, the way back to where the home was gives that change up.
	Target string
	// GiveUp asks only for that: without an open change nothing starts.
	GiveUp bool
	// Enrollment is the home's address as the person confirmed it with their
	// kombify account; Email the address of the mail it was confirmed with on a
	// Homelab without kombify Cloud. Only a new change to away names one of them.
	Enrollment *meenrollment.Enrollment
	Email      string
}

var (
	// ErrHomeReachRunning: another change of the same home is not done yet.
	ErrHomeReachRunning = errors.New("the home's address is being changed already")
	// ErrHomeReachUnchanged: there is no change to give up any more, or the one
	// that is open is not the one the request was made for.
	ErrHomeReachUnchanged = errors.New("the home is where it was asked to be")
	// ErrHomeReachBusy: another job works on the home.
	ErrHomeReachBusy = errors.New("the home is busy with another change")
	// errHomeReachReplaced ends a job whose change another one took over.
	errHomeReachReplaced = errors.New("another change of the home's address replaced this one")
)

// homeReachRecordTimeout bounds a write of the change's record. The server is
// changed already, so a shutdown does not cut the write off.
const homeReachRecordTimeout = 15 * time.Second

// LastHomeReachChange returns the last change of where the home is reached, or
// nil when there was none. A change whose job ended without saying how, for
// example with a restart of Homelab, is not finished: the same change goes on
// with whatever the server did.
func (o *Orchestrator) LastHomeReachChange(ctx context.Context, stack *controlplane.Stack) (*controlplane.HomeReachChange, error) {
	if o == nil || o.jobStore == nil || stack == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	change, err := controlplane.HomeReachChangeOf(stack.Config)
	if err != nil || change == nil || change.State != jobs.HomeReachStateRunning {
		return change, err
	}
	job, err := o.homeReachJob(ctx, stack, change)
	if err != nil {
		return nil, err
	}
	if job != nil && o.HomeTakeoverActive(job) || job == nil && time.Since(change.StartedAt) < homeTakeoverPendingGrace {
		return change, nil
	}
	change.State, change.Reason = stackkitcommand.HomeReachStateUnfinished, stackkitcommand.HomeReachReasonChangeFailed
	return change, nil
}

// homeReachJob returns the job of a change, nil when there is none.
func (o *Orchestrator) homeReachJob(ctx context.Context, stack *controlplane.Stack, change *controlplane.HomeReachChange) (*controlplane.Job, error) {
	if change.JobID != "" {
		job, err := o.jobStore.GetJob(ctx, stack.TenantID, change.JobID)
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil, nil
		}
		return job, err
	}
	// It started and its id could not be recorded.
	recent, err := o.jobStore.ListJobsByStack(ctx, stack.TenantID, stack.ID, homeTakeoverJobScanLimit)
	if err != nil {
		return nil, err
	}
	for i := range recent {
		if record, _ := recent[i].Result[jobs.HomeReachResultField].(map[string]any); record != nil && stringResult(record["id"]) == change.ID {
			return &recent[i], nil
		}
	}
	return nil, nil
}

// StartHomeReachChange records the change with the address the person confirmed
// and starts its job. From here on nothing else changes the home until the
// server proved how the change ended (controlplane.RequireNoOpenChange).
func (o *Orchestrator) StartHomeReachChange(ctx context.Context, request HomeReachChange) (string, error) {
	if o == nil || o.jobStore == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	unlock := o.stackLocks.lock(request.StackID)
	defer unlock()
	id := uuid.NewString()
	var before *controlplane.HomeReachChange
	var next controlplane.HomeReachChange
	takesBack := false
	err := o.writeHomeReach(ctx, request.TenantID, request.OwnerID, request.StackID, func(stack *controlplane.Stack, config map[string]any, stored *controlplane.HomeReachChange) (*controlplane.HomeReachChange, error) {
		if err := controlplane.RequireNoPendingSettlement(stack.Config); err != nil {
			return nil, err
		}
		last, err := o.LastHomeReachChange(ctx, stack)
		if err != nil {
			return nil, err
		}
		if last != nil && last.Open && last.State == jobs.HomeReachStateRunning {
			return nil, ErrHomeReachRunning
		}
		before, takesBack = stored, last.TakesBack(request.Target)
		if request.GiveUp && !takesBack {
			return nil, ErrHomeReachUnchanged
		}
		address := jobs.StackDomainBase(stack.Config)
		next = controlplane.HomeReachChange{
			ID: id, ServerID: request.ServerID, Target: request.Target, From: stackkitcommand.HomeReachAway,
			Addresses: []string{address}, State: jobs.HomeReachStateRunning, Open: true, StartedAt: time.Now().UTC(),
		}
		if stackkitcommand.HomeReachDomain(stackkitcommand.HomeReachHome, address) {
			next.From = stackkitcommand.HomeReachHome
		}
		if last != nil {
			next.MovedAt = last.MovedAt
			if last.Open {
				next.From, next.Addresses, next.Before = last.From, last.Addresses, last.State
			}
		}
		if request.Target == stackkitcommand.HomeReachAway && !takesBack {
			if request.Enrollment == nil && request.Email == "" {
				return nil, ErrHomeReachUnchanged // It was to take a change back that ended meanwhile.
			}
			keepHomeAddressConfirmation(config, request)
		}
		return &next, nil
	})
	if err != nil {
		return "", err
	}
	// A change that did not start leaves the record as it was.
	undo := func(cause error) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeReachRecordTimeout)
		defer cancel()
		if err := o.writeHomeReach(ctx, request.TenantID, request.OwnerID, request.StackID, func(_ *controlplane.Stack, _ map[string]any, stored *controlplane.HomeReachChange) (*controlplane.HomeReachChange, error) {
			if stored == nil || stored.ID != id {
				return nil, errHomeReachReplaced
			}
			return before, nil
		}); err != nil {
			o.log.Warn("home_reach_start_not_undone", "stack_id", request.StackID, "error", err)
		}
		return cause
	}
	if next.Before == "" {
		// The record holds new jobs back by now, so a job this does not see is
		// refused when it starts (admitJobBesideHomeReach).
		busy, err := o.homeChangedByOtherJob(ctx, request.TenantID, request.StackID)
		if err != nil {
			return "", undo(err)
		}
		if busy {
			return "", undo(ErrHomeReachBusy)
		}
	}
	jobID, err := o.EnqueueStackKitLifecycle(ctx, jobs.StackKitLifecycleRequest{
		TenantID: request.TenantID, OwnerID: request.OwnerID, StackID: request.StackID, AgentID: request.AgentID,
		Operation: jobs.StackKitLifecycleHomeReach, OwnerApproved: true,
		HomeReach: request.Target, HomeReachGiveUp: takesBack, HomeReachID: id, HomeReachBefore: next.Before,
	})
	if err != nil {
		return "", undo(err)
	}
	if err := o.updateHomeReach(ctx, request.TenantID, request.OwnerID, request.StackID, id, func(change *controlplane.HomeReachChange) { change.JobID = jobID }); err != nil {
		o.log.Warn("home_reach_job_not_recorded", "stack_id", request.StackID, "job_id", jobID, "error", err)
	}
	return jobID, nil
}

// homeChangedByOtherJob reports a job that may change the home now. A backup and
// a check change nothing; the server makes the change wait for them.
func (o *Orchestrator) homeChangedByOtherJob(ctx context.Context, tenantID, stackID string) (bool, error) {
	recent, err := o.jobStore.ListJobsByStack(ctx, tenantID, stackID, homeTakeoverJobScanLimit)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(recent, func(job controlplane.Job) bool {
		return job.Type != string(jobs.JobTypeBackup) && job.Type != string(jobs.JobTypeDriftCheck) &&
			JobStateInFlight(job.State) && o.HomeTakeoverActive(&job)
	}), nil
}

// keepHomeAddressConfirmation keeps how the home's address was confirmed, which
// marks it as the home's own (jobs.OwnHomeAddress) and lets the server get its
// registration again. A home that goes home-only keeps it: the address stays
// reserved and is given back when the home is removed.
func keepHomeAddressConfirmation(config map[string]any, request HomeReachChange) {
	if request.Enrollment == nil {
		config[jobs.HomeAddressEmailConfigKey] = request.Email
		return
	}
	userConfig, _ := config["user_config"].(map[string]any)
	userConfig = cloneProvisionSpec(userConfig)
	if userConfig == nil {
		userConfig = map[string]any{}
	}
	userConfig[meenrollment.ConfigKey] = request.Enrollment.Map()
	config["user_config"] = userConfig
}

// writeHomeReach writes the record of a change and whatever change sets in the
// stack's configuration with it.
func (o *Orchestrator) writeHomeReach(ctx context.Context, tenantID, ownerID, stackID string, change func(stack *controlplane.Stack, config map[string]any, stored *controlplane.HomeReachChange) (*controlplane.HomeReachChange, error)) error {
	store := o.effectiveStackStore()
	if store == nil {
		return ErrStackKitLifecycleUnavailable
	}
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return err
		}
		if stack.OwnerSubjectID != ownerID {
			return controlplane.ErrNotFound
		}
		stored, err := controlplane.HomeReachChangeOf(stack.Config)
		if err != nil {
			return err
		}
		config := cloneProvisionSpec(stack.Config)
		if config == nil {
			config = map[string]any{}
		}
		next, err := change(stack, config, stored)
		if err != nil {
			return err
		}
		write := &controlplane.HomeReachWrite{Change: next}
		if stored != nil {
			write.Replaces = stored.ID
		}
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config, HomeReach: write,
		})
		if err == nil || !errors.Is(err, controlplane.ErrConflict) || attempt == 4 {
			return err
		}
	}
}

// updateHomeReach rewrites the record of the change id, and of no other.
func (o *Orchestrator) updateHomeReach(ctx context.Context, tenantID, ownerID, stackID, id string, update func(*controlplane.HomeReachChange)) error {
	return o.writeHomeReach(ctx, tenantID, ownerID, stackID, func(_ *controlplane.Stack, _ map[string]any, stored *controlplane.HomeReachChange) (*controlplane.HomeReachChange, error) {
		if stored == nil || stored.ID != id {
			return nil, errHomeReachReplaced
		}
		update(stored)
		return stored, nil
	})
}

// endHomeReach records how a change ended. Until that is written the home stays
// held, so a change that could not say how it ended can go on.
func (o *Orchestrator) endHomeReach(ctx context.Context, req jobs.StackKitLifecycleRequest, state, reason string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeReachRecordTimeout)
	defer cancel()
	return o.updateHomeReach(ctx, req.TenantID, req.OwnerID, req.StackID, req.HomeReachID, func(change *controlplane.HomeReachChange) {
		change.State, change.Reason, change.EndedAt = state, reason, time.Now().UTC()
		change.Open = jobs.HomeReachOpen(state)
	})
}

// admitJobBesideHomeReach is asked when a job that changes the home starts.
func (o *Orchestrator) admitJobBesideHomeReach(ctx context.Context, stack *controlplane.Stack, job jobs.JobSnapshot) error {
	change, err := controlplane.HomeReachChangeOf(stack.Config)
	if err != nil || change == nil {
		return err
	}
	if job.Type == jobs.JobTypeStackKitLifecycle && stringResult(job.Payload["operation"]) == jobs.StackKitLifecycleHomeReach {
		if stringResult(job.Payload["home_reach_id"]) != change.ID {
			return jobs.NewPermanentError(errHomeReachReplaced)
		}
		return nil
	}
	if change.Open {
		return jobs.NewPermanentError(controlplane.ErrHomeReachOpen)
	}
	if change.MovedAt.IsZero() || o.jobStore == nil {
		return nil
	}
	row, err := o.jobStore.GetJob(ctx, stack.TenantID, job.ID)
	if err != nil {
		return err
	}
	if row.CreatedAt.Before(change.MovedAt) {
		return jobs.NewPermanentError(fmt.Errorf("%w: this was started before the home got its new address; start it again", controlplane.ErrConflict))
	}
	return nil
}

// homeReachBeforeRollout refuses a rollout while the home's address changes.
// Once the server of that change was given up nothing is left to finish on it:
// the record closes, and the next server starts with the stored setup.
func (o *Orchestrator) homeReachBeforeRollout(ctx context.Context, stack *orchestratorStack) error {
	change, err := controlplane.HomeReachChangeOf(stack.config)
	if err != nil || change == nil || !change.Open {
		return err
	}
	there, err := o.settlementServerThere(ctx, stack, &controlplane.PendingSettlement{ServerID: change.ServerID})
	if err != nil {
		return err
	}
	if there {
		return controlplane.ErrHomeReachOpen
	}
	if err := o.updateHomeReach(ctx, stack.tenantID, stack.ownerID, stack.id, change.ID, func(change *controlplane.HomeReachChange) {
		change.State, change.Reason, change.Open = stackkitcommand.HomeReachStateNotChanged, "", false
	}); err != nil {
		return err
	}
	current, err := o.effectiveStackStore().GetStack(ctx, stack.tenantID, stack.id)
	if err != nil {
		return err
	}
	stack.config = current.Config
	return nil
}

// homeReachSetup checks the setup a home reports against the saved one and, with
// commit, saves it in its place. Only the address and what follows from it may
// differ (specv2.SameHomeAtNewAddress). When the saved setup holds a change the
// server has not got yet, that change stays and only gets the address.
func (o *Orchestrator) homeReachSetup(ctx context.Context, req jobs.StackKitLifecycleRequest, setup []byte, commit bool) (string, error) {
	store := o.effectiveStackStore()
	if store == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	var document map[string]any
	if err := json.Unmarshal(setup, &document); err != nil {
		return "", fmt.Errorf("read the home's setup: %w", err)
	}
	if err := specv2.RequireCanonicalV2(document); err != nil {
		return "", fmt.Errorf("read the home's setup: %w", err)
	}
	address := jobs.StackDomainBase(map[string]any{"stack_spec_v2": document})
	for attempt := 0; ; attempt++ {
		stack, err := store.GetStack(ctx, req.TenantID, req.StackID)
		if err != nil {
			return "", err
		}
		if stack.OwnerSubjectID != req.OwnerID || req.StackKitInstanceID == "" || stack.StackKitInstanceID != req.StackKitInstanceID {
			return "", controlplane.ErrNotFound
		}
		change, err := controlplane.HomeReachChangeOf(stack.Config)
		if err != nil {
			return "", err
		}
		if change == nil || !change.Open || change.ID != req.HomeReachID {
			return "", errHomeReachReplaced
		}
		before, err := registrySpecJSON(stack.Config["stack_spec_v2"])
		if err != nil {
			return "", err
		}
		saved, err := homeAtNewAddress(stack.Config, before, document)
		if err != nil {
			return address, fmt.Errorf("%w: %w", jobs.ErrHomeReachSetupDiffers, err)
		}
		if !commit {
			return address, nil
		}
		after, err := registrySpecJSON(saved)
		if err != nil {
			return address, err
		}
		admission, err := jobs.PrepareManagedWikiChange(ctx, req.TenantID, req.OwnerID, req.StackID, before, after, false)
		if err != nil {
			return address, err
		}
		config := cloneProvisionSpec(stack.Config)
		config["stack_spec_v2"] = saved
		if jobs.StackDomainBase(stack.Config) != address {
			change.MovedAt = time.Now().UTC()
		}
		if !slices.Contains(change.Addresses, address) {
			change.Addresses = append(change.Addresses, address)
		}
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
			ManagedWikiCommit: controlplane.ManagedWikiCommitProof{Admission: admission},
			HomeReach:         &controlplane.HomeReachWrite{Replaces: change.ID, Change: change},
		})
		if errors.Is(err, controlplane.ErrConflict) && attempt < 4 {
			continue
		}
		if err != nil {
			return address, err
		}
		o.moveRecordedAddresses(ctx, req, change.Addresses, address)
		return address, nil
	}
}

// homeAtNewAddress returns the setup to save for a home that reports document:
// document itself when it is the saved home at another address. When it is an
// earlier setup Homelab saved for this home, the saved one is newer than the
// server and only takes the address over.
func homeAtNewAddress(config map[string]any, before []byte, document map[string]any) (map[string]any, error) {
	signIn, differs := sameSavedHome(config, before, document)
	if differs == nil {
		return document, nil
	}
	if !errors.Is(differs, specv2.ErrOtherHome) {
		return nil, differs
	}
	var saved map[string]any
	if err := json.Unmarshal(before, &saved); err != nil {
		return nil, err
	}
	earlier, err := controlplane.CommittedStackSpecs(config)
	if err != nil {
		return nil, err
	}
	for _, raw := range earlier {
		var spec map[string]any
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, err
		}
		if specv2.SameHomeAtNewAddress(signIn, document, spec) == nil {
			return specv2.WithAddressOf(signIn, document, saved)
		}
	}
	return nil, differs
}

// sameSavedHome compares the reported setup with the saved one and with every
// form of the saved one the node itself reported before. It returns the setup
// that names the home's sign-in key.
func sameSavedHome(config map[string]any, before []byte, document map[string]any) (signIn map[string]any, err error) {
	signInJSON, err := controlplane.CommittedSignInSpec(config)
	if err != nil {
		return nil, err
	}
	if len(signInJSON) != 0 {
		if err := json.Unmarshal(signInJSON, &signIn); err != nil {
			return nil, err
		}
	}
	canonicals, err := controlplane.CommittedStackSpecCanonicals(config, before)
	if err != nil {
		return nil, err
	}
	var saved []map[string]any
	for _, raw := range append([][]byte{before}, canonicals...) {
		var spec map[string]any
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, err
		}
		saved = append(saved, spec)
	}
	return signIn, specv2.SameHomeAtNewAddress(signIn, document, saved...)
}

// moveRecordedAddresses rewrites the links the last rollout recorded to the new
// address, from every address the change went through: an earlier try can have
// been cut off before it did. What the server reports itself follows with its
// next report; this covers the time until then, and a server that reports none.
// The plan of that rollout is not the applied one any more. It never fails the
// change: the home runs, and its report is what counts.
func (o *Orchestrator) moveRecordedAddresses(ctx context.Context, req jobs.StackKitLifecycleRequest, addresses []string, to string) {
	store := o.effectiveStackStore()
	current, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		o.log.Warn("home_reach_links_not_moved", "stack_id", req.StackID, "error", err)
		return
	}
	// The stored document holds typed lists too; its JSON form does not.
	var summary map[string]any
	raw, err := json.Marshal(current.RuntimeSummary)
	if err == nil {
		err = json.Unmarshal(raw, &summary)
	}
	if err != nil || len(summary) == 0 || to == "" {
		return
	}
	moved := summary
	for _, from := range addresses {
		if from != "" && !strings.EqualFold(from, to) {
			moved, _ = withNewAddress(moved, from, to).(map[string]any)
		}
	}
	if reflect.DeepEqual(moved, summary) {
		return
	}
	delete(moved, jobs.AppliedPlanHashResultField)
	if _, err := store.UpdateStackRuntime(ctx, req.TenantID, req.StackID, controlplane.RuntimeUpdate{
		RuntimeSummary: moved, DriftStatus: current.DriftStatus, DriftCheckedAt: current.DriftCheckedAt,
	}); err != nil {
		o.log.Warn("home_reach_links_not_moved", "stack_id", req.StackID, "error", err)
	}
}

// withNewAddress replaces the home's address in every name below it.
func withNewAddress(value any, from, to string) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = withNewAddress(item, from, to)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = withNewAddress(item, from, to)
		}
		return out
	case string:
		if typed == from {
			return to
		}
		return replaceAddress(typed, from, to)
	default:
		return value
	}
}

// replaceAddress replaces from where it ends a host name, so another name that
// only begins like it stays as it is.
func replaceAddress(text, from, to string) string {
	var out strings.Builder
	for {
		at := strings.Index(text, "."+from)
		if at < 0 {
			out.WriteString(text)
			return out.String()
		}
		end := at + 1 + len(from)
		out.WriteString(text[:at+1])
		if end < len(text) && strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-", rune(text[end])) ||
			end+1 < len(text) && text[end] == '.' && text[end+1] != '/' {
			out.WriteString(from)
		} else {
			out.WriteString(to)
		}
		text = text[end:]
	}
}
