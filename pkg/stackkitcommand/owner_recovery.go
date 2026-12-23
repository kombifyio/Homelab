package stackkitcommand

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Recovery of the homelab identity for an Owner without a terminal (StackKits
// docs/IDENTITY-STACKKITS.md "Recovery Boundary"). The node creates the
// recovery key and code and encrypts both to a key pair the Owner's browser
// holds in memory. Guard and Core carry the envelope once, in the transient
// result, and can neither open nor store it.
const (
	// OwnerRecoveryCapability marks an agent whose pinned StackKits release
	// ships `stackkit break-glass setup --seal-to`,
	// `acknowledge --confirmation-file` and `resume`.
	OwnerRecoveryCapability = "stackkit.owner-recovery.v1"
	// OwnerRecoveryEnvelopeSchema is the sealed document of a setup.
	OwnerRecoveryEnvelopeSchema = "stackkit.recovery-envelope/v1"
	ownerRecoveryAlgorithm      = "ECDH-P256+HKDF-SHA256+A256GCM"
	// OwnerRecoveryTimeoutSeconds bounds a setup or write on the node. It is
	// the backstop only: StackKits limits its own pause of the identity runtime
	// to 45 seconds and the copy to a backup target to 20. Core stops waiting
	// after 95 (ownerRecoveryWait); the Owner then starts the setup again.
	OwnerRecoveryTimeoutSeconds = 300
)

// MinOwnerRecoveryRelease is the lowest StackKits release that ships
// `stackkit break-glass setup --seal-to`. An agent on an older release does not
// advertise the capability, so Core offers no recovery setup there.
var MinOwnerRecoveryRelease = "v0.69.10"

var (
	ownerRecoverySetupIDPattern      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	ownerRecoveryAttemptIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{22,64}$`)
	ownerRecoveryConfirmationPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// OwnerRecoverySupported reports whether a StackKits release ships the recovery
// operations.
func OwnerRecoverySupported(version string) bool {
	return MinOwnerRecoveryRelease != "" && ReleaseAtLeast(version, MinOwnerRecoveryRelease)
}

// IsOwnerRecoveryOperation reports the three owner recovery operations.
func IsOwnerRecoveryOperation(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE:
		return true
	}
	return false
}

// CarriesTransientIdentityResult reports the owner-approved identity
// operations whose answer holds something for the Owner alone: a one-time link
// or the sealed recovery envelope. It travels in sensitive_result_json and is
// never written to a journal, job row or log.
func CarriesTransientIdentityResult(command *agentpb.StackKitCommand) bool {
	if command == nil || !command.OwnerApproved {
		return false
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_ISSUE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP:
		return true
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT:
		return command.HouseholdProjectionAction == "add"
	}
	return false
}

// ValidOwnerRecoveryEnvelopeKey reports a raw uncompressed P-256 public key in
// base64url without padding.
func ValidOwnerRecoveryEnvelopeKey(value string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return false
	}
	_, err = ecdh.P256().NewPublicKey(raw)
	return err == nil
}

// ValidOwnerRecoverySetupID reports the public name of one sealed setup.
func ValidOwnerRecoverySetupID(value string) bool {
	return ownerRecoverySetupIDPattern.MatchString(value)
}

// ValidOwnerRecoveryAttemptID reports the single-use ID a browser makes for one
// setup: at least 128 random bits in base64url.
func ValidOwnerRecoveryAttemptID(value string) bool {
	return ownerRecoveryAttemptIDPattern.MatchString(value)
}

// ValidOwnerRecoveryConfirmation reports the 32 random bytes of a sealed setup
// that only a browser that opened the envelope can send back.
func ValidOwnerRecoveryConfirmation(value string) bool {
	return ownerRecoveryConfirmationPattern.MatchString(value)
}

func validateOwnerRecoveryFields(command *agentpb.StackKitCommand) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP &&
		(command.OwnerRecoveryEnvelopeKey != "" || command.OwnerRecoveryAttemptId != "") {
		return fmt.Errorf("StackKit owner_recovery_envelope_key and owner_recovery_attempt_id are only valid for owner recovery setup")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE &&
		(command.OwnerRecoverySetupId != "" || command.OwnerRecoveryConfirmation != "") {
		return fmt.Errorf("StackKit owner_recovery_setup_id and owner_recovery_confirmation are only valid for owner recovery acknowledge")
	}
	return nil
}

func validateOwnerRecoveryCommand(command *agentpb.StackKitCommand) error {
	if MinOwnerRecoveryRelease == "" {
		return fmt.Errorf("no StackKits release ships the owner recovery operations yet")
	}
	if !OwnerRecoverySupported(command.Release.Version) {
		return fmt.Errorf("owner recovery operations require StackKits %s or newer; upgrade the configured release pin", MinOwnerRecoveryRelease)
	}
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit owner recovery operations require Owner approval")
	}
	if strings.TrimSpace(command.StackkitInstanceId) == "" {
		return fmt.Errorf("StackKit owner recovery operations require the stackkit_instance_id of the homelab")
	}
	if len(command.CandidateSpecJson) != 0 || len(command.AdvancedCapability) != 0 || len(command.InventoryJson) != 0 {
		return fmt.Errorf("StackKit owner recovery operations take no candidate, Inventory or capability")
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP &&
		(!ValidOwnerRecoveryEnvelopeKey(command.OwnerRecoveryEnvelopeKey) || !ValidOwnerRecoveryAttemptID(command.OwnerRecoveryAttemptId)) {
		return fmt.Errorf("StackKit owner recovery setup requires the P-256 public key of the Owner's browser and its attempt ID")
	}
	if (command.OwnerRecoverySetupId != "" || command.OwnerRecoveryConfirmation != "") &&
		(!ValidOwnerRecoverySetupID(command.OwnerRecoverySetupId) || !ValidOwnerRecoveryConfirmation(command.OwnerRecoveryConfirmation)) {
		return fmt.Errorf("StackKit owner recovery acknowledge requires both the setup ID and the confirmation of a sealed setup")
	}
	return nil
}

// Why a recovery command failed. The list is closed: the node names one of
// these, and whatever else it says about a failure stays on the node.
const (
	// OwnerRecoveryNotStarted: the command never ran on the server.
	OwnerRecoveryNotStarted = "not_started"
	// OwnerRecoveryCommandFailed: StackKits refused or could not finish.
	OwnerRecoveryCommandFailed = "command_failed"
	// OwnerRecoveryTimedOut and OwnerRecoveryInterrupted: the command was ended
	// from outside, and the identity runtime runs again.
	OwnerRecoveryTimedOut    = "timed_out"
	OwnerRecoveryInterrupted = "interrupted"
	// OwnerRecoveryInvalidAnswer: StackKits finished without a usable answer.
	OwnerRecoveryInvalidAnswer = "invalid_answer"
	// OwnerRecoveryFailureUnknown replaces every name not on this list.
	OwnerRecoveryFailureUnknown = "unknown"

	// OwnerRecoveryRuntimePaused is not a result: the cleanup after a recovery
	// command failed, Pocket ID may still stand still, and the outcome stays
	// open until a later cleanup succeeds.
	OwnerRecoveryRuntimePaused = "identity_runtime_still_paused"
	// OwnerRecoveryResumeCommand is the result name of that cleanup.
	OwnerRecoveryResumeCommand = "stackkit break-glass resume"
)

func ownerRecoveryFailure(code string) string {
	switch code {
	case OwnerRecoveryNotStarted, OwnerRecoveryCommandFailed, OwnerRecoveryTimedOut, OwnerRecoveryInterrupted, OwnerRecoveryInvalidAnswer:
		return code
	}
	return OwnerRecoveryFailureUnknown
}

type ownerRecoveryPublicData struct {
	Failure string `json:"failure,omitempty"`
}

type ownerRecoveryPublicEnvelope struct {
	SchemaVersion string                  `json:"schemaVersion"`
	Command       string                  `json:"command"`
	Status        string                  `json:"status"`
	Data          ownerRecoveryPublicData `json:"data"`
}

// OwnerRecoveryAnswer builds the only form in which a recovery result leaves
// the node, enters a journal or reaches the database: that it succeeded or
// failed, the release that ran, and for a failure one code of the closed list.
// It is built new from those values, so no output of the CLI and no error text
// can travel along. The sealed envelope of a successful setup stays in the
// transient part, which is never stored.
func OwnerRecoveryAnswer(command *agentpb.StackKitCommand, result *agentpb.StackKitResult, failure string) *agentpb.StackKitResult {
	envelope := ownerRecoveryPublicEnvelope{SchemaVersion: CommandResultVersion, Command: ResultCommandName(command.Operation), Status: "success"}
	answer := &agentpb.StackKitResult{
		CommandId: command.CommandId, Success: result.GetSuccess(),
		CommandResultSchemaVersion: CommandResultVersion, EventsSchemaVersion: RolloutEventVersion,
		StartedAtUnix: result.GetStartedAtUnix(), FinishedAtUnix: result.GetFinishedAtUnix(),
	}
	if requireMatchingRelease(result.GetRelease(), command.Release) == nil {
		release := command.Release
		answer.Release = &agentpb.StackKitReleasePin{
			Version: release.Version, PlatformOs: release.PlatformOs, PlatformArch: release.PlatformArch,
			ArchiveSha256: release.ArchiveSha256, ReleaseIndexSha256: release.ReleaseIndexSha256,
		}
	}
	if answer.Success {
		answer.SensitiveResultJson = result.SensitiveResultJson
	} else {
		envelope.Status, envelope.Data.Failure = "failed", ownerRecoveryFailure(failure)
		if answer.ExitCode = result.GetExitCode(); answer.ExitCode == 0 {
			answer.ExitCode = 1
		}
	}
	answer.CommandResultJson, _ = json.Marshal(envelope)
	return answer
}

// ProjectOwnerRecoveryResult reduces a received recovery result to that form.
// Core applies it before it stores, compares or passes on such a result.
func ProjectOwnerRecoveryResult(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) *agentpb.StackKitResult {
	var received ownerRecoveryPublicEnvelope
	_ = json.Unmarshal(result.GetCommandResultJson(), &received)
	return OwnerRecoveryAnswer(command, result, received.Data.Failure)
}

// OwnerRecoveryResumed reports whether output is the answer of a finished
// `stackkit break-glass resume`. A release without that command prints its help
// and also exits with success.
func OwnerRecoveryResumed(output []byte) bool {
	var answer struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
	}
	return json.Unmarshal(output, &answer) == nil && answer.SchemaVersion == CommandResultVersion &&
		answer.Command == OwnerRecoveryResumeCommand && answer.Status == "success"
}

// OwnerRecoveryEnvelope is the sealed recovery key and code. Only the browser
// that made the envelope key opens it.
type OwnerRecoveryEnvelope struct {
	Schema       string `json:"schema"`
	Algorithm    string `json:"algorithm"`
	SetupID      string `json:"setupId"`
	EphemeralKey string `json:"ephemeralKey"`
	Nonce        string `json:"nonce"`
	Ciphertext   string `json:"ciphertext"`
}

// ParseOwnerRecoveryEnvelope reads the envelope of a sealed setup. It refuses
// every answer that is not exactly the sealed form, so a key or code in the
// clear never reaches a caller.
func ParseOwnerRecoveryEnvelope(sensitive []byte) (OwnerRecoveryEnvelope, error) {
	refused := fmt.Errorf("StackKit owner recovery setup did not return a sealed envelope")
	var result struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if json.Unmarshal(sensitive, &result) != nil {
		return OwnerRecoveryEnvelope{}, refused
	}
	for name := range result.Data {
		if name != "sealed" && name != "set" {
			return OwnerRecoveryEnvelope{}, refused
		}
	}
	var sealed OwnerRecoveryEnvelope
	if json.Unmarshal(result.Data["sealed"], &sealed) != nil ||
		sealed.Schema != OwnerRecoveryEnvelopeSchema || sealed.Algorithm != ownerRecoveryAlgorithm ||
		!ValidOwnerRecoverySetupID(sealed.SetupID) || !ValidOwnerRecoveryEnvelopeKey(sealed.EphemeralKey) {
		return OwnerRecoveryEnvelope{}, refused
	}
	nonce, nonceErr := base64.RawURLEncoding.Strict().DecodeString(sealed.Nonce)
	ciphertext, cipherErr := base64.RawURLEncoding.Strict().DecodeString(sealed.Ciphertext)
	if nonceErr != nil || cipherErr != nil || len(nonce) != 12 || len(ciphertext) <= 16 || json.Valid(ciphertext) {
		return OwnerRecoveryEnvelope{}, refused
	}
	return sealed, nil
}
