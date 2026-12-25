package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// HomeReachResultField holds a change between "only at home" and the home's own
// address in its job's result: target, give_up, state, reason_code and address.
const HomeReachResultField = "home_reach"

// HomeReachStateRunning: the job is not at its end yet. Every other state is
// one of the Guard's (stackkitcommand.HomeReachState...).
const HomeReachStateRunning = "running"

// Why a change ended here, besides the reasons of the Guard.
const (
	// HomeReachReasonSetupDiffers: the home on the server is not the one saved
	// here at another address, so nothing of it replaces the saved setup.
	HomeReachReasonSetupDiffers = "setup_differs"
	// HomeReachReasonNotSaved: the home changed, but its setup could not be
	// saved here. The same change saves it.
	HomeReachReasonNotSaved = "setup_not_saved"
	// HomeReachReasonNoAnswer: the server did not answer.
	HomeReachReasonNoAnswer = "server_no_answer"
	// HomeReachReasonRegistration: the address could not be handed to the server.
	HomeReachReasonRegistration = "address_not_delivered"
)

func validateHomeReachRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	target := req.HomeReach == stackkitcommand.HomeReachAway || req.HomeReach == stackkitcommand.HomeReachHome
	if !target || req.HomeReachID == "" || req.DryRun || req.Offline || len(req.CandidateSpecJSON) != 0 || req.Domain != "" {
		return fmt.Errorf("%s takes only where the home is to be reached", req.Operation)
	}
	return nil
}

// HomeReachOpen reports a state in which the change can go on or be taken back.
func HomeReachOpen(state string) bool {
	return state == HomeReachStateRunning || state == stackkitcommand.HomeReachStateUnfinished || state == stackkitcommand.HomeReachStateWayInMissing
}

// HomeReachStarted is the result a change starts with.
func HomeReachStarted(req StackKitLifecycleRequest) map[string]interface{} {
	return map[string]interface{}{"id": req.HomeReachID, "target": req.HomeReach, "give_up": req.HomeReachGiveUp, "state": HomeReachStateRunning}
}

// HomeReachLeftHome reports a finished change that left the home as it was.
func HomeReachLeftHome(result map[string]interface{}) bool {
	return stringFromInterface(mapFromInterface(result[HomeReachResultField])["state"]) == stackkitcommand.HomeReachStateNotChanged
}

// homeReachRun is one try to change where the home is reached.
type homeReachRun struct {
	cfg     StackKitLifecycleConfig
	job     *Job
	q       *Queue
	req     StackKitLifecycleRequest
	release stackkitrelease.Release
	address string
}

// runHomeReachJob switches a home between "only at home" and its own
// kombify.me address. StackKits does the change on the server and keeps an
// unfinished one on record there; Homelab checks before the first step that the
// home is the saved one, and after every step saves the setup the home really
// has. So neither a later change nor an update writes the old address back,
// also when the change stopped halfway. A change an earlier try left open stays
// open until the server answers that it is finished or taken back.
func runHomeReachJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	ctx = withServerWait(ctx, job, q)
	run := &homeReachRun{cfg: cfg, job: job, q: q, req: req, release: release}
	if cfg.HomeReachSetup == nil {
		return run.end(ctx, run.untouched(), stackkitcommand.HomeReachReasonChangeFailed, errors.New("this Homelab cannot save a changed home"))
	}
	job.setStep("home_reach_check")
	q.UpdateProgress(job.ID, 10, "Reading the home's setup")
	if _, reason, err := run.step(ctx, stackkitcommand.HomeReachCheck, false); err != nil {
		return run.end(ctx, run.untouched(), reason, err)
	}
	wayInMissing := req.HomeReachBefore == stackkitcommand.HomeReachStateWayInMissing
	if req.HomeReachGiveUp {
		job.setStep("home_reach_give_up")
		q.UpdateProgress(job.ID, 20, "Taking the change of the address back")
		answer, reason, err := run.step(ctx, stackkitcommand.HomeReachAbort, true)
		switch {
		case errors.Is(err, errStackKitServerBusy):
			return run.end(ctx, run.untouched(), reason, err)
		case err != nil:
			return run.end(ctx, stackkitcommand.HomeReachStateUnfinished, reason, err)
		case answer.State == stackkitcommand.HomeReachStateUnfinished:
			return run.end(ctx, answer.State, answer.Reason, nil)
		case answer.State == stackkitcommand.HomeReachStateDone && stackkitcommand.HomeReachDomain(req.HomeReach, run.address):
			return run.end(ctx, answer.State, "", nil)
		case answer.State == stackkitcommand.HomeReachStateWayInMissing:
			wayInMissing = true
		}
		// Nothing was open any more, or only the way in is missing: the change to
		// where the home is to be reached does the rest. The home was there before,
		// so its server holds the registration of its address.
	} else if req.HomeReach == stackkitcommand.HomeReachAway {
		job.setStep("home_reach_address")
		q.UpdateProgress(job.ID, 25, "Handing the home its address")
		if reason, err := run.deliverAddress(ctx); err != nil {
			return run.end(ctx, run.untouched(), reason, err)
		}
	}
	job.setStep("home_reach_change")
	q.UpdateProgress(job.ID, 40, "Changing the home's address. The home does not answer while it restarts")
	answer, reason, err := run.step(ctx, req.HomeReach, true)
	if errors.Is(err, errStackKitServerBusy) {
		return run.end(ctx, run.untouched(), reason, err)
	}
	if err != nil {
		// Whatever the server did by now, the same change goes on with it.
		return run.end(ctx, stackkitcommand.HomeReachStateUnfinished, reason, err)
	}
	if answer.State == stackkitcommand.HomeReachStateUnfinished && wayInMissing && stackkitcommand.HomeReachWaysInReason(answer.Reason) {
		// The home runs at its address; the command did not get past opening it.
		answer.State = stackkitcommand.HomeReachStateWayInMissing
	}
	return run.end(ctx, answer.State, answer.Reason, nil)
}

// untouched is the state of a try that ended before its server changed
// anything: the one an earlier try left. A home that names the address already
// has a change that did not finish.
func (r *homeReachRun) untouched() string {
	switch {
	case r.req.HomeReachBefore != "":
		return r.req.HomeReachBefore
	case stackkitcommand.HomeReachDomain(r.req.HomeReach, r.address):
		return stackkitcommand.HomeReachStateUnfinished
	default:
		return stackkitcommand.HomeReachStateNotChanged
	}
}

// homeReachNotStarted ends a change whose job is refused before its first step.
// Every other job is refused with err alone.
func (run *stackKitLifecycleRun) homeReachNotStarted(ctx context.Context, err error) error {
	if run.req.Operation != StackKitLifecycleHomeReach {
		return err
	}
	reach := &homeReachRun{cfg: run.cfg, job: run.job, q: run.q, req: run.req}
	return reach.end(ctx, reach.untouched(), stackkitcommand.HomeReachReasonChangeFailed, err)
}

// deliverAddress seals the registration of the home's address to its server. A
// Homelab without kombify Cloud has none to deliver: there the server
// registered itself with the owner's mail.
func (r *homeReachRun) deliverAddress(ctx context.Context) (reason string, err error) {
	delivery := r.req
	delivery.HomeReach, delivery.HomeReachGiveUp = "", false
	delivery.HomeReachID, delivery.HomeReachBefore = "", ""
	if _, err := deliverMeRegistration(ctx, r.cfg, r.job.ID, delivery, r.release); err != nil {
		var refusal *meenrollment.CommandError
		if errors.As(err, &refusal) {
			if reason = stackkitcommand.HomeAddressReason(refusal.Message); reason != "" {
				return reason, err
			}
		}
		return HomeReachReasonRegistration, err
	}
	return "", nil
}

// step runs one step on the server and checks the setup it answers with; with
// save it becomes the saved one. An error means that nothing is known about the
// home from this step, or that it could not be saved. A step the server's own
// work cut off runs again when that is done: every step goes on where it
// stopped.
func (r *homeReachRun) step(ctx context.Context, step string, save bool) (answer stackkitcommand.HomeReach, reason string, err error) {
	show, until := serverWaitFrom(ctx), time.Now().Add(stackKitServerBusyWait)
	for attempt := 1; ; attempt++ {
		answer, reason, err = r.stepOnce(ctx, fmt.Sprintf("%s-reach-%s-%d", r.job.ID, step, attempt), step, save)
		busy := answer.Reason == stackkitcommand.HomeReachReasonServerBusy || answer.Reason == stackkitcommand.HomeReachReasonLocalBackup
		if err != nil || !busy || time.Now().Add(stackKitServerBusyPoll).After(until) {
			break
		}
		show(true)
		if waitForStackKitServer(ctx) != nil {
			return answer, reason, err
		}
	}
	show(false)
	return answer, reason, err
}

func (r *homeReachRun) stepOnce(ctx context.Context, commandID, step string, save bool) (answer stackkitcommand.HomeReach, reason string, err error) {
	request := r.req
	request.homeReachStep = step
	command, result, err := sendStackKitLifecycleCommand(ctx, r.cfg.Sender, commandID, request, r.release, "")
	if err != nil {
		return answer, HomeReachReasonNoAnswer, err
	}
	if stackKitServerBusy(result) {
		return answer, StepServerBusy, errStackKitServerBusy
	}
	if result == nil || !result.Success {
		return answer, stackkitcommand.HomeReachReasonChangeFailed, &StackKitLifecycleFailedError{Operation: r.req.Operation, Failure: typedStackKitFailureFromResult(result)}
	}
	if answer, err = stackkitcommand.ParseHomeReach(command, result); err != nil {
		return answer, stackkitcommand.HomeReachReasonChangeFailed, err
	}
	setup, err := stackkitcommand.CommittedBaselineSpec(result)
	if err == nil && len(setup) == 0 {
		err = errors.New("the server returned no setup of the home")
	}
	if err != nil {
		return answer, stackkitcommand.HomeReachReasonChangeFailed, err
	}
	if r.address, err = r.cfg.HomeReachSetup(ctx, r.req, setup, save); err != nil {
		if errors.Is(err, ErrHomeReachSetupDiffers) {
			return answer, HomeReachReasonSetupDiffers, err
		}
		return answer, HomeReachReasonNotSaved, err
	}
	return answer, "", nil
}

// ErrHomeReachSetupDiffers: the home on the server is not the saved one at
// another address.
var ErrHomeReachSetupDiffers = errors.New("the home on the server is set up differently than saved here")

// end records what became of the change. Only a home that runs where it was
// asked to be reached ends the job without an error. An end that cannot be
// recorded leaves the change open: the same change goes on and records it.
func (r *homeReachRun) end(ctx context.Context, state, reason string, err error) error {
	if err != nil && InterruptedByRestart(ctx) {
		// Not an end: the next process goes on with the change.
		return err
	}
	if r.cfg.HomeReachEnded != nil {
		if recordErr := r.cfg.HomeReachEnded(ctx, r.req, state, reason); recordErr != nil {
			state, reason, err = stackkitcommand.HomeReachStateUnfinished, HomeReachReasonNotSaved, errors.Join(err, recordErr)
		}
	}
	outcome := HomeReachStarted(r.req)
	outcome["state"], outcome["reason_code"], outcome["address"] = state, reason, r.address
	done := state == stackkitcommand.HomeReachStateDone && err == nil
	r.job.mutateResult(func(result map[string]interface{}) {
		result["operation"], result["agent_id"], result["success"] = r.req.Operation, r.req.AgentID, done
		result[HomeReachResultField] = outcome
	})
	if done {
		r.q.UpdateProgress(r.job.ID, 100, "The home's address is changed")
		return nil
	}
	logger.Default().Warn("home_reach_not_changed", "job_id", r.job.ID, "target", r.req.HomeReach, "state", state, "reason_code", reason, "error", err)
	if err == nil {
		err = fmt.Errorf("the change of where the home is reached ended as %s (%s)", state, reason)
	}
	return NewPermanentError(err)
}
