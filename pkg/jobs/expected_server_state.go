package jobs

import (
	"context"
	"errors"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
)

// ErrServerNotConnected: no approved agent stands for the server a job is
// for. It was never connected, or its owner removed it.
var ErrServerNotConnected = errors.New("has no approved agent")

// expectedServerStateError marks a failure that is the state of the person's
// own server, such as one that is switched off. The job fails with the same
// message and the home shows the state, but no fault of Homelab is reported.
type expectedServerStateError struct {
	Err error
}

func (e *expectedServerStateError) Error() string { return e.Err.Error() }

func (e *expectedServerStateError) Unwrap() error { return e.Err }

// serverNeverAsked reports that a server is off or not connected: the time ran
// out while the command still waited for it. A server that took the command and
// never answered, or an online server blocked by a mutating fence or an
// observe-only worker identity, does not count.
func serverNeverAsked(err error) bool {
	if errors.Is(err, agentcontrol.ErrCommandWithheldByMutatingFence) || errors.Is(err, agentcontrol.ErrAgentObserveOnly) {
		return false
	}
	return errors.Is(err, ErrServerNotConnected) ||
		errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) && errors.Is(err, context.DeadlineExceeded)
}

// isExpectedServerState reports a failure that is no fault of Homelab: the
// server's own preflight refused, it is off or not connected, or its own work
// kept it busy until the wait for it ended.
func isExpectedServerState(err error) bool {
	var expected *expectedServerStateError
	return isOwnerHostRefusal(err) || errors.As(err, &expected) || errors.Is(err, errStackKitServerBusy)
}
