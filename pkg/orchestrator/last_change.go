package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// The last change of a server is the change set whose Verify is the newest thing
// the applied-state record holds for that server. It can be undone without the
// owner deciding anything more only while three things are certain: nothing else
// changed the server since, the applications that stay keep the version and
// settings they wrote their data with, and the homelab's saved setup goes back
// together with the server. Everything the records do not prove is a refusal.
//
// One judgment serves the read, the request and the start of the job, so the
// three cannot disagree about a rule.

// LastChange names a change set as the last change of one server.
type LastChange struct {
	TenantID, OwnerID, StackID, ServerID string
	// ChangeID is the job that made the change.
	ChangeID string
}

// ChangeUndo is the job that undoes a change.
type ChangeUndo struct{ JobID, State string }

// hostActivityReader reads what the server's command queue did since a command.
type hostActivityReader interface {
	HostActivitySinceForTenant(ctx context.Context, tenantID, agentID string, observation agentcontrol.HostObservation) (agentcontrol.HostActivity, error)
}

// undoableChange is a change set that passed the judgment.
type undoableChange struct {
	agentID, changeSetID string
}

// CanUndoChanges reports whether this installation can undo a change at all: a
// rollback needs the issuer of its Advanced capability, the recorded jobs and
// the applied state.
func (o *Orchestrator) CanUndoChanges() bool {
	if _, err := o.recordedJobs(); err != nil {
		return false
	}
	_, applied := o.canonicalServerRuntimeStore().(controlplane.AppliedStateReader)
	_, activity := o.StackKitCommander().(hostActivityReader)
	return applied && activity && o.cfg.AdvancedIssuer != nil
}

func refuseUndo(reason string) error { return &jobs.ChangeUndoRefusedError{Reason: reason} }

// ChangeUndoBlocker says why change cannot be undone now, "" when it can.
func (o *Orchestrator) ChangeUndoBlocker(ctx context.Context, change LastChange) (string, error) {
	_, err := o.judgeChangeUndo(ctx, change, "")
	var refused *jobs.ChangeUndoRefusedError
	if errors.As(err, &refused) {
		return refused.Reason, nil
	}
	return "", err
}

// StartedChangeUndo is the undo that already has this job id, nil when there is
// none: a repeated request gets the job of the first one, whatever the server
// did since. A job that undid another change is a refusal.
func (o *Orchestrator) StartedChangeUndo(ctx context.Context, change LastChange, jobID string) (*ChangeUndo, error) {
	reader, err := o.recordedJobs()
	if err != nil {
		return nil, err
	}
	row, err := reader.GetJobForRecovery(ctx, change.TenantID, jobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the undo %s: %w", jobID, err)
	}
	if row.StackID != change.StackID || jobs.UndoneChange(row.Payload) != change.ChangeID {
		return nil, refuseUndo(jobs.ChangeUndoKeyReused)
	}
	return &ChangeUndo{JobID: row.ID, State: row.State}, nil
}

// UndoLastChange starts the rollback to the state before change, as the job with
// the given id. requestedBy is who asked; the caller has admitted them for this
// server. A refusal is a *jobs.ChangeUndoRefusedError.
func (o *Orchestrator) UndoLastChange(ctx context.Context, change LastChange, jobID, requestedBy string) (*ChangeUndo, error) {
	if o == nil || jobID == "" || requestedBy == "" {
		return nil, fmt.Errorf("%w: undoing a change needs its job and who asked", ErrStackKitLifecycleUnavailable)
	}
	if started, err := o.StartedChangeUndo(ctx, change, jobID); err != nil || started != nil {
		return started, err
	}
	undoable, err := o.judgeChangeUndo(ctx, change, "")
	if err != nil {
		return nil, err
	}
	id, err := o.EnqueueStackKitLifecycle(ctx, jobs.StackKitLifecycleRequest{
		TenantID: change.TenantID, OwnerID: change.OwnerID, StackID: change.StackID, AgentID: undoable.agentID,
		Operation: jobs.StackKitLifecycleRollback, OwnerApproved: true, RollbackTargetRef: undoable.changeSetID,
		UndoneChangeID: change.ChangeID, ChangeUndoRequestedBy: requestedBy, SelfStartedJobID: jobID,
	})
	if errors.Is(err, controlplane.ErrConflict) {
		// The same request arrived twice and the other one was first.
		if started, readErr := o.StartedChangeUndo(ctx, change, jobID); readErr != nil || started != nil {
			return started, readErr
		}
	}
	if err != nil {
		return nil, err
	}
	return &ChangeUndo{JobID: id, State: persistentStatePending}, nil
}

// admitChangeUndo judges the undo again when its job starts: it can have waited,
// and the saved setup is what the rollback takes back with the server.
func (o *Orchestrator) admitChangeUndo(ctx context.Context, req jobs.StackKitLifecycleRequest, jobID string) error {
	serverID, err := o.serverOfAgent(ctx, req)
	if err != nil {
		return err
	}
	undoable, err := o.judgeChangeUndo(ctx, LastChange{TenantID: req.TenantID, OwnerID: req.OwnerID, StackID: req.StackID, ServerID: serverID, ChangeID: req.UndoneChangeID}, jobID)
	if err != nil {
		return err
	}
	if undoable.agentID != req.AgentID || undoable.changeSetID != req.RollbackTargetRef {
		return refuseUndo(jobs.ChangeUndoNotLast)
	}
	return nil
}

func (o *Orchestrator) serverOfAgent(ctx context.Context, req jobs.StackKitLifecycleRequest) (string, error) {
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil {
		return "", err
	}
	binding, err := o.admitStackKitLifecycleAgent(ctx, stack, req.AgentID)
	return binding.ServerID, err
}

func (o *Orchestrator) recordedJobs() (relocationRecoveryReader, error) {
	if o != nil {
		if reader, ok := o.jobStore.(relocationRecoveryReader); ok {
			return reader, nil
		}
	}
	return nil, fmt.Errorf("%w: the recorded jobs cannot be read", ErrStackKitLifecycleUnavailable)
}

// judgeChangeUndo decides whether change is the server's last one and can be
// undone. undoJobID is the job that undoes it when that one is already running.
func (o *Orchestrator) judgeChangeUndo(ctx context.Context, change LastChange, undoJobID string) (undoableChange, error) {
	refused := undoableChange{}
	reader, err := o.recordedJobs()
	if err != nil {
		return refused, err
	}
	if change.ServerID == "" || change.ChangeID == "" {
		return refused, refuseUndo(jobs.ChangeUndoNone)
	}
	stack, err := o.findStackForJob(ctx, change.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: change.TenantID, OwnerID: change.OwnerID})
	if err != nil {
		return refused, err
	}
	if stack.tenantID != change.TenantID || stack.ownerID != change.OwnerID {
		return refused, controlplane.ErrNotFound
	}
	applied, err := o.appliedByChange(ctx, change)
	if err != nil {
		return refused, err
	}
	row, err := reader.GetJobForRecovery(ctx, change.TenantID, change.ChangeID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return refused, refuseUndo(jobs.ChangeUndoNone)
	}
	if err != nil {
		return refused, fmt.Errorf("read the change %s: %w", change.ChangeID, err)
	}
	made, ok := recordedChangeSet(row, change.StackID)
	if !ok {
		return refused, refuseUndo(jobs.ChangeUndoNone)
	}
	binding, err := o.serverBinding(ctx, stack, change.ServerID)
	if err != nil {
		return refused, err
	}
	if binding.AgentID != made.agentID || !strings.EqualFold(binding.NodeRef, made.nodeRef) {
		// The server was set up anew or replaced since.
		return refused, refuseUndo(jobs.ChangeUndoServerChanged)
	}
	if err := judgeStackKitsVersions(row.Result, applied.Release.Version); err != nil {
		return refused, err
	}
	target := controlplane.CommittedStackSpecTarget{TenantID: change.TenantID, OwnerID: change.OwnerID, StackID: change.StackID,
		AgentID: made.agentID, NodeRef: binding.NodeRef, TargetRef: made.changeSetID}
	if err := o.judgeSetups(ctx, stack, target, made.candidate, applied.Workloads); err != nil {
		return refused, err
	}
	if err := o.judgeServiceLocks(ctx, change); err != nil {
		return refused, err
	}
	if err := o.judgeServerSince(ctx, change, made.agentID, undoJobID); err != nil {
		return refused, err
	}
	return undoableChange{agentID: made.agentID, changeSetID: made.changeSetID}, nil
}

// appliedByChange is the server's applied-state row when change wrote it.
func (o *Orchestrator) appliedByChange(ctx context.Context, change LastChange) (controlplane.StackAppliedState, error) {
	none := controlplane.StackAppliedState{}
	states, ok := o.canonicalServerRuntimeStore().(controlplane.AppliedStateReader)
	if !ok {
		return none, fmt.Errorf("%w: the applied state cannot be read", ErrStackKitLifecycleUnavailable)
	}
	rows, err := states.ListStackAppliedStates(ctx, change.TenantID, change.StackID)
	if err != nil {
		return none, fmt.Errorf("read the applied state of stack %s: %w", change.StackID, err)
	}
	var newest *controlplane.StackAppliedState
	for index := range rows {
		if rows[index].ServerID == change.ServerID && (newest == nil || rows[index].ObservedAt.After(newest.ObservedAt)) {
			newest = &rows[index]
		}
	}
	switch {
	case newest == nil:
		return none, refuseUndo(jobs.ChangeUndoNone)
	case newest.SourceJobID != change.ChangeID:
		return none, refuseUndo(jobs.ChangeUndoNotLast)
	case newest.Status != controlplane.AppliedStateStatusVerified || newest.SourceOperation != jobs.StackKitLifecycleAdvancedChangeSet:
		return none, refuseUndo(jobs.ChangeUndoNone)
	}
	return *newest, nil
}

type recordedChange struct {
	agentID, nodeRef, changeSetID string
	candidate                     []byte
}

// recordedChangeSet reads a change set from the job that applied it.
func recordedChangeSet(row *controlplane.Job, stackID string) (recordedChange, bool) {
	success, _ := row.Result["success"].(bool)
	trial, _ := row.Payload["dry_run"].(bool)
	out := recordedChange{
		agentID: stringFromAny(row.Payload["agent_id"]), nodeRef: stringFromAny(row.Payload["node_ref"]),
		changeSetID: stringFromAny(row.Result["change_set_id"]), candidate: []byte(stringFromAny(row.Payload["candidate_spec_json"])),
	}
	ok := row.StackID == stackID && row.Type == string(jobs.JobTypeStackKitLifecycle) && row.State == string(jobs.JobStateCompleted) &&
		stringFromAny(row.Payload["operation"]) == jobs.StackKitLifecycleAdvancedChangeSet && success && !trial &&
		out.agentID != "" && strings.HasPrefix(out.changeSetID, "sha256:")
	return out, ok
}

// serverBinding is the one approved agent of a server.
func (o *Orchestrator) serverBinding(ctx context.Context, stack *orchestratorStack, serverID string) (stackKitLifecycleAgentBinding, error) {
	var found stackKitLifecycleAgentBinding
	bindings, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return found, err
	}
	for _, binding := range bindings {
		if binding.ServerID != serverID || binding.AgentID == "" {
			continue
		}
		if found.AgentID != "" {
			return found, refuseUndo(jobs.ChangeUndoServerUnknown)
		}
		found = binding
	}
	if found.AgentID == "" {
		return found, refuseUndo(jobs.ChangeUndoServerUnknown)
	}
	return found, nil
}

// judgeStackKitsVersions refuses a change that also moved the StackKits version:
// a version brings its own application images, and nothing here knows whether an
// older image reads the data a newer one wrote.
func judgeStackKitsVersions(result map[string]any, applied string) error {
	before, after := jobs.ChangeSetStackKits(result)
	applied = strings.TrimPrefix(applied, "v")
	if before == "" || after == "" || applied == "" {
		return refuseUndo(jobs.ChangeUndoStackKitsUnknown)
	}
	if before != after || after != applied {
		return refuseUndo(jobs.ChangeUndoStackKitsChanged)
	}
	return nil
}

// judgeSetups compares the setup the change set started from with the one it
// applied, in the form the server holds them, and refuses a rollback that would
// leave the owner a decision about the saved setup.
func (o *Orchestrator) judgeSetups(ctx context.Context, stack *orchestratorStack, target controlplane.CommittedStackSpecTarget, candidate []byte, running []controlplane.AppliedWorkload) error {
	if err := controlplane.RequireNoUnfinishedChange(stack.config); err != nil {
		if errors.Is(err, controlplane.ErrSettlementPending) || errors.Is(err, controlplane.ErrHomeReachOpen) {
			return refuseUndo(jobs.SavedSetupChangeOpen)
		}
		return err
	}
	if controlplane.RequireDecidedRollback(stack.config) != nil {
		return refuseUndo(jobs.ChangeUndoSetupUndecided)
	}
	saved, err := registrySpecJSON(stack.config["stack_spec_v2"])
	if err != nil {
		return err
	}
	if len(saved) == 0 || len(candidate) == 0 {
		return refuseUndo(jobs.ChangeUndoSetupUnknown)
	}
	savedDigest, err := controlplane.CommittedStackSpecDigest(saved)
	if err != nil {
		return err
	}
	if digest, err := controlplane.CommittedStackSpecDigest(candidate); err != nil || digest != savedDigest {
		// What is saved now is not what the change installed.
		return refuseUndo(jobs.SavedSetupChangedMeanwhile)
	}
	store, ok := o.effectiveStackStore().(controlplane.CommittedStackSpecStore)
	if !ok {
		return refuseUndo(jobs.ChangeUndoSetupUnknown)
	}
	baseline, err := store.ReadCommittedStackSpecTarget(ctx, target)
	if errors.Is(err, controlplane.ErrNotFound) || errors.Is(err, controlplane.ErrConflict) {
		return refuseUndo(jobs.ChangeUndoSetupUnknown)
	}
	if err != nil {
		return err
	}
	earlier, err := setupsBefore(stack.config, baseline)
	if err != nil {
		return err
	}
	if _, _, kept, err := setupToGoBackTo(stack.config, saved, earlier, stack.stackKitInstanceID); err != nil {
		return err
	} else if kept != "" {
		return refuseUndo(kept)
	}
	applied, err := controlplane.CommittedStackSpecCanonicals(stack.config, saved)
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		applied = [][]byte{saved}
	}
	modules := map[string]bool{}
	for _, workload := range running {
		for _, module := range workload.ModuleRefs {
			modules[module] = true
		}
	}
	for _, setup := range applied {
		reason, err := undoUnsafe(baseline, setup, modules)
		if err != nil {
			return err
		}
		if reason != "" {
			return refuseUndo(reason)
		}
	}
	return nil
}

func (o *Orchestrator) judgeServiceLocks(ctx context.Context, change LastChange) error {
	services, ok := o.cfg.StackStore.(controlplane.ServiceRuntimeStore)
	if !ok {
		return fmt.Errorf("%w: the service locks cannot be read", ErrStackKitLifecycleUnavailable)
	}
	list, err := services.ListServiceRuntimes(ctx, change.TenantID, change.StackID, "")
	if err != nil {
		return fmt.Errorf("read the service locks of stack %s: %w", change.StackID, err)
	}
	if slices.ContainsFunc(list, func(service controlplane.ServiceRuntime) bool { return service.MutationLock.Locked() }) {
		return refuseUndo(jobs.ChangeUndoServiceLocked)
	}
	return nil
}

// judgeServerSince refuses when a command that can change the server was handed
// out after the change, or when that can no longer be known.
func (o *Orchestrator) judgeServerSince(ctx context.Context, change LastChange, agentID, undoJobID string) error {
	queue, ok := o.StackKitCommander().(hostActivityReader)
	if !ok {
		return refuseUndo(jobs.ChangeUndoServerUnknown)
	}
	activity, err := queue.HostActivitySinceForTenant(ctx, change.TenantID, agentID, jobs.SinceChange(change.ChangeID, undoJobID))
	switch {
	case errors.Is(err, agentcontrol.ErrObservationUnavailable):
		return refuseUndo(jobs.ChangeUndoTooOld)
	case err != nil:
		return fmt.Errorf("read what happened on the server of agent %s: %w", agentID, err)
	case activity.Changing:
		return refuseUndo(jobs.ChangeUndoServerChanged)
	}
	return nil
}

// undoUnsafe says why going back from the applied setup to the one before is not
// known to be safe, "" when it is. An application the change added or removed is
// safe: its data stays where it is, and the image is the one of the same
// StackKits version. Everything the server keeps running must be configured as
// before, and nothing else may differ. running holds the modules of the
// applications that run now.
func undoUnsafe(baseline, applied []byte, running map[string]bool) (string, error) {
	var before, after map[string]any
	if err := json.Unmarshal(baseline, &before); err != nil {
		return "", err
	}
	if err := json.Unmarshal(applied, &after); err != nil {
		return "", err
	}
	earlier, later := section(before, "workloads"), section(after, "workloads")
	for name, value := range earlier {
		if other, stays := later[name]; stays && !reflect.DeepEqual(value, other) {
			if sameAppVersion(value, other) {
				return jobs.ChangeUndoAppSettings, nil
			}
			return jobs.ChangeUndoAppVersion, nil
		}
	}
	added, removed := hasOnly(later, earlier), hasOnly(earlier, later)
	// Modules, add-ons, data bindings and capabilities come and go with the
	// applications that need them.
	follows := func(first, second map[string]any) bool {
		return sameShared(first, second) && (removed || !hasOnly(first, second)) && (added || !hasOnly(second, first))
	}
	if !follows(section(before, "modules"), section(after, "modules")) || !follows(section(before, "addons"), section(after, "addons")) ||
		!follows(section(section(before, "data"), "bindings"), section(section(after, "data"), "bindings")) ||
		!follows(enabledCapabilities(before), enabledCapabilities(after)) {
		return jobs.ChangeUndoSettings, nil
	}
	if !sameShared(section(before, "access"), section(after, "access")) || !sameShared(section(before, "routes"), section(after, "routes")) {
		return jobs.ChangeUndoAccess, nil
	}
	for name, value := range section(before, "routes") {
		if _, stays := section(after, "routes")[name]; stays {
			continue
		}
		// The change closed this address. It may only come back with the
		// application it belongs to, whose module the change took away too.
		route, _ := value.(map[string]any)
		module := stringFromAny(route["moduleRef"])
		if _, selected := section(after, "modules")[module]; module == "" || !removed || selected || running[module] {
			return jobs.ChangeUndoAccess, nil
		}
	}
	if !reflect.DeepEqual(restOfSetup(before), restOfSetup(after)) {
		return jobs.ChangeUndoSettings, nil
	}
	return "", nil
}

// sameAppVersion compares what picks the software of an application: its
// alternative and the versions its settings pin.
func sameAppVersion(before, after any) bool {
	first, _ := before.(map[string]any)
	second, _ := after.(map[string]any)
	return reflect.DeepEqual(first["alternative"], second["alternative"]) && !slices.ContainsFunc([]string{"release", "componentReleases", "server-image"}, func(key string) bool {
		return !reflect.DeepEqual(section(first, "settings")[key], section(second, "settings")[key])
	})
}

func section(document map[string]any, name string) map[string]any {
	value, _ := document[name].(map[string]any)
	return value
}

func sameShared(first, second map[string]any) bool {
	for name, value := range first {
		if other, shared := second[name]; shared && !reflect.DeepEqual(value, other) {
			return false
		}
	}
	return true
}

// hasOnly reports whether first names something second does not.
func hasOnly(first, second map[string]any) bool {
	for name := range first {
		if _, shared := second[name]; !shared {
			return true
		}
	}
	return false
}

func enabledCapabilities(spec map[string]any) map[string]any {
	out := map[string]any{}
	enabled, _ := section(spec, "capabilities")["enable"].([]any)
	for _, capability := range enabled {
		out[fmt.Sprint(capability)] = true
	}
	return out
}

// restOfSetup is a setup without the parts undoUnsafe compares one by one, and
// without the generation target the dispatcher sets on every change. A part in a
// shape undoUnsafe does not read stays in, so a difference there refuses.
func restOfSetup(spec map[string]any) map[string]any {
	rest := cloneProvisionSpec(spec)
	for _, name := range []string{"workloads", "modules", "addons", "routes", "access"} {
		if _, read := rest[name].(map[string]any); read {
			delete(rest, name)
		}
	}
	for name, part := range map[string]string{"data": "bindings", "capabilities": "enable", "generation": "target"} {
		value := section(rest, name)
		if value == nil {
			continue
		}
		value = cloneProvisionSpec(value)
		switch value[part].(type) {
		case map[string]any, []any, string:
			delete(value, part)
		}
		if rest[name] = value; len(value) == 0 {
			delete(rest, name)
		}
	}
	return rest
}

// setupsBefore are the setups a rollback to baseline goes back to. The change
// set's baseline is the server's form of a setup saved here. The saved one is
// what every change is made from; without one, the server's form is the setup.
func setupsBefore(config map[string]any, baseline []byte) ([][]byte, error) {
	setups, err := controlplane.CommittedStackSpecSources(config, baseline)
	return append(setups, baseline), err
}

// setupToGoBackTo picks which of the setups replaces the saved one after a
// rollback, with the stack config that holds it, or says why the saved setup is
// kept for the owner to decide.
func setupToGoBackTo(stored map[string]any, saved []byte, setups [][]byte, instanceID string) (setup []byte, config map[string]any, kept string, err error) {
	var current map[string]any
	if err := json.Unmarshal(saved, &current); err != nil {
		return nil, nil, "", err
	}
	before := map[string]any{"stack_spec_v2": current}
	for _, setup := range setups {
		var document map[string]any
		if err := json.Unmarshal(setup, &document); err != nil {
			return nil, nil, "", err
		}
		// A rollback takes one server back, while the setup is of all of them.
		if severalNodes(current) || severalNodes(document) {
			return nil, nil, jobs.SavedSetupSeveralServers, nil
		}
		config := cloneProvisionSpec(stored)
		config["stack_spec_v2"] = document
		// The address is recorded outside the setup too (names, certificates,
		// routes), and a rollback does not take those back.
		if jobs.StackDomainBase(config) != jobs.StackDomainBase(before) || specv2.StackKitInstanceID(document) != instanceID {
			continue
		}
		if from, to := jobs.StackMediaFolder(before), jobs.StackMediaFolder(config); from != to {
			jobs.FollowMediaFolder(config, from, to)
		}
		return setup, config, "", nil
	}
	return nil, nil, jobs.SavedSetupAddressChanged, nil
}
