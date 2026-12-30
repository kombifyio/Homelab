package jobs

import (
	"errors"
	"regexp"
	"strings"
)

// stackKitHostPreflightRefusal is the StackKits apply outcome for a host whose
// own preflight refused every mutation before anything ran (for example no
// Docker binary, or ports it cannot verify). The text is the stable StackKits
// CLI message; StackKits applied nothing.
const stackKitHostPreflightRefusal = "host preflight refused to mutate this host"

// stackKitApplyReadinessBlocked starts the blocker list of a StackKits Apply
// that the signed plan refused before anything ran (generationartifact
// RequireReady). runtime-capacity-unsatisfied means the attested CPU, RAM or
// root storage of the host is below what the selected profiles need.
const (
	stackKitApplyReadinessBlocked = "execution_readiness_blocked at resolvedPlan.executionReadiness.apply: blocked by "
	stackKitCapacityUnsatisfied   = "runtime-capacity-unsatisfied"
)

var stackKitReadinessBlockerPattern = regexp.MustCompile(`^([a-z][a-z0-9-]*)(?:\[[^\]\n]*\])?`)

// ownerHostRefusalError marks a rollout failure that the owner's own server
// reported about itself. It is an expected outcome of that server's state, not
// a Homelab fault: the job still fails with the same message and guidance,
// but it is not reported to Sentry as a server error.
type ownerHostRefusalError struct {
	Err     error
	refusal *typedStackKitOperationError
}

func (e *ownerHostRefusalError) Error() string { return e.Err.Error() }

func (e *ownerHostRefusalError) Unwrap() error { return e.Err }

// classifyOwnerHostRefusal wraps err when it is a StackKits host preflight
// refusal, or a capacity shortfall of the host, on a server the owner runs. Managed servers are kombify's own
// infrastructure, so a refusal there stays a reportable fault.
func classifyOwnerHostRefusal(err error, managedRuntime bool) error {
	if err == nil || managedRuntime {
		return err
	}
	var operationErr *typedStackKitOperationError
	if !errors.As(err, &operationErr) || operationErr.Operation != StackKitLifecycleApply || operationErr.Err == nil {
		return err
	}
	if !strings.Contains(strings.ToLower(operationErr.Err.Error()), stackKitHostPreflightRefusal) &&
		!stackKitApplyCapacityShortfall(operationErr) {
		return err
	}
	return &ownerHostRefusalError{Err: err, refusal: operationErr}
}

// stackKitApplyCapacityShortfall reports an Apply that StackKits refused only
// because the host is too small for the selected profiles. Any other readiness
// blocker in the same list, such as an unbound owner or an unverified
// inventory fact, keeps the failure reportable.
func stackKitApplyCapacityShortfall(operationErr *typedStackKitOperationError) bool {
	if operationErr == nil || operationErr.Operation != StackKitLifecycleApply || operationErr.Err == nil {
		return false
	}
	_, rest, found := strings.Cut(operationErr.Err.Error(), stackKitApplyReadinessBlocked)
	if !found {
		return false
	}
	for {
		match := stackKitReadinessBlockerPattern.FindStringSubmatch(rest)
		if match == nil || match[1] != stackKitCapacityUnsatisfied {
			return false
		}
		rest = rest[len(match[0]):]
		next, more := strings.CutPrefix(rest, "; ")
		if !more {
			return true
		}
		rest = next
	}
}
