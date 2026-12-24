package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// StepServerBusy is the job step while a change waits for the server's own
	// work. A job that ends at it was cut off while it waited and says why
	// itself.
	StepServerBusy = "server_busy"
	// StepServerStayedBusy is the step of a change that did not start because
	// the server was still busy at the end of the wait, and only of that.
	StepServerStayedBusy = "server_stayed_busy"
)

const (
	// stackKitServerBusyWait is how long a change waits for the server. The
	// scheduled backup's service ends after 14 minutes.
	stackKitServerBusyWait = 15 * time.Minute
	stackKitServerBusyPoll = 20 * time.Second
)

// errStackKitServerBusy is the refusal of a command that could not start
// because the server's own work, usually its scheduled backup, holds the
// StackKits lifecycle lock. StackKits takes that lock before it changes anything.
var errStackKitServerBusy = errors.New("the server is busy with other work, usually its backup")

// serverStayedBusy is the failure of a change that waited in vain.
func serverStayedBusy() error {
	return fmt.Errorf("the change did not start, try again later: %w", errStackKitServerBusy)
}

// stackKitServerBusy recognizes that refusal in the pinned CLI's error text;
// StackKits gives it no reason code. A server the installer still prepares is
// busy too: its Guard refuses the command before it starts.
func stackKitServerBusy(result *agentpb.StackKitResult) bool {
	if result == nil || result.Success {
		return false
	}
	return strings.Contains(result.Stderr, stackkitcommand.ErrHostPreparation.Error()) ||
		strings.Contains(result.Stderr, "acquire exclusive lifecycle mutation lock: ") && strings.Contains(result.Stderr, "output lock busy")
}

// whenServerIdle runs the first step of a change and runs it again while the
// server is busy, for at most stackKitServerBusyWait. Each run needs a new
// command ID. show gets the step the job is at, or "" when the change goes on
// or was cut off; only a wait that ran out is shown as StepServerStayedBusy.
// Any other outcome is returned at once.
func whenServerIdle(ctx context.Context, show func(step string), run func(attempt int) error) error {
	deadline := time.Now().Add(stackKitServerBusyWait)
	for attempt := 1; ; attempt++ {
		err := run(attempt)
		if !errors.Is(err, errStackKitServerBusy) {
			if attempt > 1 {
				show("")
			}
			return err
		}
		if time.Now().Add(stackKitServerBusyPoll).After(deadline) {
			show(StepServerStayedBusy)
			return serverStayedBusy()
		}
		show(StepServerBusy)
		timer := time.NewTimer(stackKitServerBusyPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			show("")
			return fmt.Errorf("the change was stopped while it waited for the server: %w", context.Cause(ctx))
		case <-timer.C:
		}
	}
}

type serverWaitKey struct{}

// withServerWait lets the lifecycle commands of a job wait while its server is
// busy. The job shows the wait as its step.
func withServerWait(ctx context.Context, job *Job, q *Queue) context.Context {
	var before *JobSnapshot
	return context.WithValue(ctx, serverWaitKey{}, func(busy bool) {
		switch {
		case busy && before == nil:
			snapshot := job.Snapshot()
			before = &snapshot
			job.setStep(StepServerBusy)
			q.UpdateProgress(job.ID, snapshot.Progress, "The server is busy, usually with its backup. This starts when that is done.")
		case !busy && before != nil:
			job.setStep(before.Step)
			q.UpdateProgress(job.ID, before.Progress, before.Message)
			before = nil
		}
	})
}

// serverWaitFrom returns what shows the wait, or nil when the caller does not
// want its commands to wait.
func serverWaitFrom(ctx context.Context) func(busy bool) {
	show, _ := ctx.Value(serverWaitKey{}).(func(busy bool))
	return show
}

// waitForStackKitServer waits one poll interval, or until the change is cut
// off or has no time left for another try.
func waitForStackKitServer(ctx context.Context) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= stackKitServerBusyPoll+managedStackKitResultGrace {
		return context.DeadlineExceeded
	}
	timer := time.NewTimer(stackKitServerBusyPoll)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
