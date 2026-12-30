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

// jobFailureForReporting omits expected states of an owner's server. Preserve
// the original job result and error tree for the queue and the owner.
func jobFailureForReporting(err error) error {
	failure, _ := omitExpectedState(err, nil)
	return failure
}

// Keep a separate reconciliation, registration or cleanup failure even if it
// was joined before the host refusal was classified. Returning the original
// wrapper in that case would also send the owner's preflight text to Sentry.
func omitExpectedState(err error, refusal *typedStackKitOperationError) (error, bool) {
	for current := err; current != nil; current = errors.Unwrap(current) {
		switch e := current.(type) {
		case *expectedServerStateError:
			return nil, true
		case *ownerHostRefusalError:
			return omitExpectedState(e.Err, e.refusal)
		case *ProvisionError:
			if e.Cause != nil {
				fault, filtered := omitExpectedState(e.Cause, refusal)
				if filtered {
					if fault == nil {
						return nil, true
					}
					// Keep the outer step but rebuild the text from the remaining
					// fault. The original message and details can contain the refusal.
					return wrapProvisionCause(e.Step, fault, ""), true
				}
				return err, false
			}
		case *typedStackKitOperationError:
			if e == refusal {
				return nil, true
			}
		case interface{ Unwrap() []error }:
			var faults []error
			omitted := false
			for _, cause := range e.Unwrap() {
				// These markers describe the accompanying cause. In particular,
				// a busy server stays expected in a restore drill or Verify.
				if _, marker := cause.(*restoreCheckBlockedError); marker || cause == errRolloutIncomplete {
					continue
				}
				fault, filtered := omitExpectedState(cause, refusal)
				omitted = omitted || filtered
				if fault != nil {
					faults = append(faults, fault)
				}
			}
			if omitted {
				return errors.Join(faults...), true
			}
			return err, false
		}
	}
	if errors.Is(err, errStackKitServerBusy) {
		return nil, true
	}
	return err, false
}
