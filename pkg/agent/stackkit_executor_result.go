package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

type stackKitCommandResultEnvelope struct {
	SchemaVersion string                    `json:"schemaVersion"`
	Command       string                    `json:"command"`
	Status        string                    `json:"status"`
	Data          stackKitCommandResultData `json:"data"`
}

type stackKitCommandResultData struct {
	TimedOut bool                        `json:"timedOut,omitempty"`
	Output   string                      `json:"output,omitempty"`
	Error    string                      `json:"error,omitempty"`
	Release  *agentpb.StackKitReleasePin `json:"release,omitempty"`
}

func finishStackKitResult(
	result *agentpb.StackKitResult,
	command *agentpb.StackKitCommand,
	stdout []byte,
	receipt *stackkitrelease.Receipt,
	runErr error,
	started time.Time,
) *agentpb.StackKitResult {
	if result == nil {
		result = &agentpb.StackKitResult{}
	}
	defer func() { attestPinnedCLILocalEvidence(result, command) }()
	commandName := ""
	if command != nil {
		commandName = stackkitcommand.ResultCommandName(command.Operation)
	}
	typedStatus, typedResult := stackKitCommandResultStatus(stdout, commandName)
	if typedResult && typedStatus != "success" && runErr == nil {
		runErr = errors.New("StackKit command-result reported failure after a successful process exit")
	}
	result.CommandResultSchemaVersion = stackKitCommandResultVersion
	result.EventsSchemaVersion = stackKitRolloutEventVersion
	result.Success = runErr == nil
	if runErr != nil && result.ExitCode == 0 {
		result.ExitCode = 1
	}
	result.FinishedAtUnix = time.Now().UTC().Unix()
	if result.StartedAtUnix == 0 {
		result.StartedAtUnix = started.Unix()
	}
	if runErr != nil {
		message := secrets.Redact(runErr.Error())
		if result.Stderr == "" {
			result.Stderr = message
		} else if !strings.Contains(result.Stderr, message) {
			result.Stderr += "\n" + message
		}
	}
	if typedResult && (typedStatus == "success") == result.Success {
		result.CommandResultJson = append([]byte(nil), stdout...)
		return result
	}
	if typedResult && !result.Success {
		// Apply can emit a valid partial ledger before its process exits nonzero.
		// Normalize the transport status without hiding that ledger in output text.
		var typedEnvelope map[string]json.RawMessage
		if json.Unmarshal(stdout, &typedEnvelope) == nil {
			typedEnvelope["status"] = json.RawMessage(`"failed"`)
			if encoded, encodeErr := json.Marshal(typedEnvelope); encodeErr == nil {
				result.CommandResultJson = encoded
				return result
			}
		}
	}
	status := "success"
	if runErr != nil {
		status = "failed"
	}
	releasePin := result.Release
	if receipt != nil {
		releasePin = stackKitReleasePinFromReceipt(*receipt)
	}
	envelope, err := json.Marshal(stackKitCommandResultEnvelope{
		SchemaVersion: stackKitCommandResultVersion,
		Command:       commandName,
		Status:        status,
		Data: stackKitCommandResultData{
			// A log read can expire before it prints a report. Distinguish that
			// from a missing CLI without interpreting anything it printed.
			TimedOut: command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS && errors.Is(runErr, context.DeadlineExceeded),
			Output:   strings.TrimSpace(string(stdout)),
			Error:    errorString(runErr),
			Release:  releasePin,
		},
	})
	if err != nil {
		result.Success = false
		result.ExitCode = 1
		result.Stderr = secrets.Redact(fmt.Sprintf("encode StackKit command result: %v", err))
		return result
	}
	result.CommandResultJson = envelope
	return result
}

// attestPinnedCLILocalEvidence records what this process can prove: the exact
// pinned CLI completed an operation whose StackKits implementation verifies
// local Owner custody before returning its JSON evidence. The Agent binds that
// observation to the exact result bytes. It does not claim to possess or use
// the Owner public key itself.
func attestPinnedCLILocalEvidence(result *agentpb.StackKitResult, command *agentpb.StackKitCommand) {
	if result == nil {
		return
	}
	result.PinnedCliEvidenceVerified = false
	result.PinnedCliEvidenceSha256 = ""
	if command == nil || !result.Success || len(result.CommandResultJson) == 0 {
		return
	}
	boundVerify := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY && command.ExpectedPlanHash != ""
	governedRestart := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART && command.RilExecutionProof != nil
	if boundVerify || governedRestart {
		digest := sha256.Sum256(result.CommandResultJson)
		proof := proto.Clone(result).(*agentpb.StackKitResult)
		proof.PinnedCliEvidenceVerified = true
		proof.PinnedCliEvidenceSha256 = "sha256:" + hex.EncodeToString(digest[:])
		var err error
		if governedRestart {
			_, err = stackkitcommand.ParseServiceActionEvidence(command, proof)
		} else {
			_, err = stackkitcommand.ParseVerifyPlanEvidence(command, proof)
		}
		if err != nil {
			return
		}
		result.PinnedCliEvidenceVerified = true
		result.PinnedCliEvidenceSha256 = proof.PinnedCliEvidenceSha256
		return
	}
	if stackkitcommand.IsApplicationConnectorOperation(command.Operation) {
		digest := sha256.Sum256(result.CommandResultJson)
		proof := proto.Clone(result).(*agentpb.StackKitResult)
		proof.PinnedCliEvidenceVerified = true
		proof.PinnedCliEvidenceSha256 = "sha256:" + hex.EncodeToString(digest[:])
		if _, _, err := stackkitcommand.ParseApplicationConnectorEvidence(command, proof); err != nil {
			return
		}
		result.PinnedCliEvidenceVerified = true
		result.PinnedCliEvidenceSha256 = proof.PinnedCliEvidenceSha256
		return
	}
	var wantAPIVersion string
	if stackkitcommand.IsApplicationOperation(command.Operation) && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT {
		var envelope struct {
			Data struct {
				Result struct {
					APIVersion string `json:"apiVersion"`
				} `json:"result"`
			} `json:"data"`
		}
		if json.Unmarshal(result.CommandResultJson, &envelope) != nil {
			return
		}
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_VERIFY {
			var verified struct {
				Data struct {
					APIVersion        string `json:"apiVersion"`
					SignatureVerified bool   `json:"signatureVerified"`
				} `json:"data"`
			}
			if json.Unmarshal(result.CommandResultJson, &verified) != nil || verified.Data.APIVersion != "stackkit.application-adoption-verification/v1" || !verified.Data.SignatureVerified {
				return
			}
		} else if envelope.Data.Result.APIVersion != "stackkit.application-adoption-result/v1" {
			return
		}
		// The published CLI verifies the signature against existing node-local
		// Owner custody before returning this receipt, as for backup evidence.
		digest := sha256.Sum256(result.CommandResultJson)
		result.PinnedCliEvidenceVerified = true
		result.PinnedCliEvidenceSha256 = "sha256:" + hex.EncodeToString(digest[:])
		return
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		wantAPIVersion = "stackkit.local-backup-snapshot-anchor/v1"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		wantAPIVersion = "stackkit.local-backup-restore-result/v1"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		wantAPIVersion = "stackkit.restore-activation-result/v1"
	default:
		return
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion string `json:"apiVersion"`
		} `json:"data"`
	}
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil ||
		envelope.SchemaVersion != stackKitCommandResultVersion ||
		envelope.Command != stackkitcommand.ResultCommandName(command.Operation) ||
		envelope.Status != "success" || envelope.Data.APIVersion != wantAPIVersion {
		return
	}
	digest := sha256.Sum256(result.CommandResultJson)
	result.PinnedCliEvidenceVerified = true
	result.PinnedCliEvidenceSha256 = "sha256:" + hex.EncodeToString(digest[:])
}
