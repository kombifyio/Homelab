package routes

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/ril/workflows"
)

const (
	movesRead        = "read"
	movesUnavailable = "unavailable"

	copyCurrent  = "current"
	copyOutdated = "outdated"
	copyUnknown  = "unknown"

	// moveObservationLimit bounds how long a page waits for both systems; what
	// did not answer by then is unknown.
	moveObservationLimit = 8 * time.Second
)

// homeAssistantMove is what the owner sees of one move and its latest return.
// It carries no evidence, address, archive name or error text of the run.
type homeAssistantMove struct {
	// RunID is the run a confirmation answers, MoveRunID the move a return is
	// requested for.
	RunID     string `json:"run_id"`
	MoveRunID string `json:"move_run_id"`
	Direction string `json:"direction"`
	Phase     string `json:"phase"`
	// Step is the step that runs, waits or failed.
	Step     string              `json:"step,omitempty"`
	Original homeAssistantSystem `json:"original"`
	Target   homeAssistantSystem `json:"target"`
	Copy     *homeAssistantCopy  `json:"copy,omitempty"`
	// Confirmation is present only while an answer still counts.
	Confirmation *homeAssistantConfirmation `json:"confirmation,omitempty"`
	CanReturn    bool                       `json:"can_return"`
	ReadAt       time.Time                  `json:"read_at"`
}

// homeAssistantSystem is a fresh observation, never derived from a step.
type homeAssistantSystem struct {
	State      homeassistant.SystemState `json:"state"`
	ObservedAt *time.Time                `json:"observed_at,omitempty"`
}

type homeAssistantCopy struct {
	Of string `json:"of"`
	// MadeAt is when the copy was begun; it holds nothing the system changed
	// after it was finished.
	MadeAt time.Time `json:"made_at"`
	State  string    `json:"state"`
}

// moves reads the owner's moves. It changes nothing and advances no run.
func (c HomeAssistantMigrationRoutes) moves(ctx context.Context, tenant, owner string) ([]homeAssistantMove, error) {
	ctx = workflow.WithTenant(ctx, tenant)
	out := []homeAssistantMove{}
	if c.Engine == nil {
		return out, nil
	}
	refs := []string{}
	for ref, b := range c.Bindings {
		if b != nil && b.OwnerID == owner && c.Tenants[ref] == tenant {
			refs = append(refs, ref)
		}
	}
	slices.Sort(refs)
	type observedBinding struct {
		binding    *homeassistant.MigrationBinding
		beforeStop bool
	}
	var bound []observedBinding
	for _, ref := range refs {
		original, err := c.latestMove(ctx, owner, ref)
		if err != nil {
			return nil, err
		}
		if original == nil || original.Input["source_service_id"] != c.Bindings[ref].SourceServiceID {
			continue
		}
		latest, _, err := c.latestReturn(ctx, original)
		if err != nil {
			return nil, err
		}
		b := c.Bindings[ref]
		canReturn, err := c.moveCanReturn(ctx, b, original, latest)
		if err != nil {
			return nil, err
		}
		out = append(out, describeMove(original, latest, canReturn))
		bound = append(bound, observedBinding{binding: b, beforeStop: failedBeforeSourceStop(original, latest != nil)})
	}
	var observing sync.WaitGroup
	for i := range out {
		observing.Go(func() { observeMove(ctx, &out[i], bound[i].binding, bound[i].beforeStop) })
	}
	observing.Wait()
	return out, nil
}

func (c HomeAssistantMigrationRoutes) moveCanReturn(ctx context.Context, b *homeassistant.MigrationBinding, original, latest *workflow.Run) (bool, error) {
	if !returnable(original) || (latest != nil && !returnEnded(latest)) {
		return false, nil
	}
	noShutdown, err := b.ProvenNoSourceShutdown(ctx, original)
	if err != nil {
		return false, err
	}
	return !noShutdown, nil
}

// describeMove says what the retained runs prove. Both systems stay unknown
// until they were observed.
func describeMove(original, latest *workflow.Run, canReturn bool) homeAssistantMove {
	run, direction := original, "cutover"
	if latest != nil {
		run, direction = latest, "return"
	}
	move := homeAssistantMove{
		RunID: run.RunID, MoveRunID: original.RunID, Direction: direction, Phase: movePhase(run), Step: workflows.HomeAssistantStep(run),
		Original: homeAssistantSystem{State: homeassistant.SystemUnknown}, Target: homeAssistantSystem{State: homeassistant.SystemUnknown},
		CanReturn: canReturn,
	}
	if asked := awaitedConfirmation(run); asked != nil && time.Now().Before(asked.ExpiresAt) {
		move.Confirmation = asked
	}
	of, archives := "original", []string{workflows.ActHASourceArchive}
	if latest != nil {
		of, archives = "target", []string{workflows.ActHATargetFinalArchive, workflows.ActHATargetArchive}
	}
	for _, archive := range archives {
		evidence, _ := run.Context[archive].(map[string]any)
		begun, _ := run.Context[archive+":started_at"].(string)
		madeAt, err := time.Parse(time.RFC3339Nano, begun)
		if evidence == nil || err != nil {
			continue
		}
		// A system that went on working after its copy may hold later changes.
		move.Copy = &homeAssistantCopy{Of: of, MadeAt: madeAt, State: copyOutdated}
		if isolated, _ := evidence["isolated"].(bool); isolated {
			move.Copy.State = copyUnknown // until the target is observed
		}
		break
	}
	return move
}

func movePhase(run *workflow.Run) string {
	switch run.Status {
	case workflow.RunCompleted:
		return "completed"
	case workflow.RunFailed, workflow.RunCancelled:
		return "failed"
	case workflow.RunPending, workflow.RunRunning, workflow.RunSuspended, workflow.RunCompensating:
	default:
		return "unknown"
	}
	if awaitedConfirmation(run) != nil {
		return "awaiting_confirmation"
	}
	if run.Type == workflows.TypeHomeAssistantMigration && !workflows.HomeAssistantConfirmed(run) {
		return "preparing"
	}
	return "running"
}

func observeMove(ctx context.Context, move *homeAssistantMove, b *homeassistant.MigrationBinding, beforeStop bool) {
	ctx, cancel := context.WithTimeout(ctx, moveObservationLimit)
	defer cancel()
	if b == nil || b.Runtime == nil {
		move.ReadAt = time.Now().UTC()
		return
	}
	original, target := b.Runtime.ObserveSystems(ctx)
	now := time.Now().UTC()
	move.ReadAt = now
	for _, seen := range []struct {
		system *homeAssistantSystem
		state  homeassistant.SystemState
	}{{&move.Original, original}, {&move.Target, target}} {
		seen.system.State = seen.state
		if seen.state != homeassistant.SystemUnknown {
			seen.system.ObservedAt = &now
		}
	}
	if beforeStop && original == homeassistant.SystemRunning {
		move.CanReturn = false
	}
	if move.Copy != nil && move.Copy.State == copyUnknown {
		switch target {
		case homeassistant.SystemStopped, homeassistant.SystemIsolated:
			move.Copy.State = copyCurrent
		case homeassistant.SystemRunning:
			move.Copy.State = copyOutdated
		}
	}
}
