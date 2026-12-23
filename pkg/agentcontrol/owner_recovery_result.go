package agentcontrol

import (
	"errors"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A server's answer to an identity recovery command could carry the recovery
// key or code if that server were faulty. Nothing of its own wording is
// therefore stored: not in the result, not as an error and not as a reason.

var errOwnerRecoveryAnswer = errors.New("the owner recovery answer is not valid")

// validateReceivedResult validates a result from an agent. Its error is stored
// with the command.
func validateReceivedResult(result *agentpb.StackKitResult, command *agentpb.StackKitCommand) error {
	err := stackkitcommand.ValidateResult(result, command)
	if err != nil && stackkitcommand.IsOwnerRecoveryOperation(command.GetOperation()) {
		return errOwnerRecoveryAnswer
	}
	return err
}

// receivedStackKitResult is the form in which a validated result is stored and
// passed on.
func receivedStackKitResult(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) *agentpb.StackKitResult {
	if !stackkitcommand.IsOwnerRecoveryOperation(command.GetOperation()) {
		return result
	}
	return stackkitcommand.ProjectOwnerRecoveryResult(command, result)
}

// ownerRecoveryReason keeps the fixed name at the start of a Guard's reason
// ("code: message") when it is on this list.
func ownerRecoveryReason(reason string) string {
	if reason == "" {
		return ""
	}
	name, _, _ := strings.Cut(reason, ":")
	switch name {
	case stackkitcommand.OwnerRecoveryRuntimePaused,
		"owner_recovery_repeatable", "executor_lost_after_start", "interrupted_before_result",
		"result_encoding_failed", "result_exceeds_journal_bound",
		guardbinding.CodeBindingMismatch, guardbinding.CodeDigestMismatch, guardbinding.CodeContractUnsupported,
		guardbinding.CodeStaleGeneration, guardbinding.CodeAuthorityExpired, guardbinding.CodeAuthorityRevoked,
		guardbinding.CodeRevalidationRequired, guardbinding.CodeJournalUnavailable, guardbinding.CodeResourceFenced:
		return name
	}
	return stackkitcommand.OwnerRecoveryFailureUnknown
}

func ownerRecoveryResolution(resolution string) string {
	switch resolution {
	case "", guardbinding.ResolutionNotApplied, guardbinding.ResolutionObservedConverged:
		return resolution
	}
	return guardbinding.ResolutionEscalated
}
