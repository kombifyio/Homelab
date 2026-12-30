package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// publicIdentityOutput keeps the ordinary result of an identity command
// structurally free of secrets: bearer URLs and sealed envelopes are not
// covered by generic token patterns. The approved direct caller receives the
// original answer through SensitiveResultJson only.
func publicIdentityOutput(command *agentpb.StackKitCommand, stdout []byte, runErr error) ([]byte, error) {
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
	}
	if json.Unmarshal(stdout, &envelope) != nil && runErr == nil {
		runErr = errors.New("invalid identity command response")
	}
	if stackkitcommand.IsOwnerRecoveryOperation(command.Operation) &&
		(envelope.SchemaVersion != stackKitCommandResultVersion || envelope.Command != stackkitcommand.ResultCommandName(command.Operation)) {
		// Not this command's own answer: nothing of it enters the public result.
		if runErr == nil {
			runErr = errors.New("invalid owner recovery response")
		}
		return nil, runErr
	}
	public, _ := json.Marshal(map[string]any{"schemaVersion": envelope.SchemaVersion, "command": envelope.Command, "status": envelope.Status, "data": map[string]any{}})
	return public, runErr
}

type stackKitLineEmitter struct {
	mu      sync.Mutex
	pending []byte
	command *agentpb.StackKitCommand
	level   string
	sink    func(*agentpb.LogEntry)
}

func newStackKitLineEmitter(command *agentpb.StackKitCommand, level string, sink func(*agentpb.LogEntry)) *stackKitLineEmitter {
	return &stackKitLineEmitter{command: command, level: level, sink: sink}
}

func (writer *stackKitLineEmitter) Write(payload []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	written := len(payload)
	writer.pending = append(writer.pending, payload...)
	for {
		index := bytes.IndexByte(writer.pending, '\n')
		if index < 0 {
			break
		}
		writer.emit(writer.pending[:index])
		writer.pending = writer.pending[index+1:]
	}
	return written, nil
}

func (writer *stackKitLineEmitter) Close() {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	writer.emit(writer.pending)
	writer.pending = nil
}

func (writer *stackKitLineEmitter) emit(line []byte) {
	message := strings.TrimSpace(secrets.Redact(string(line)))
	if writer.sink == nil || message == "" {
		return
	}
	writer.sink(stackKitLiveLogEntry(writer.command, writer.level, message, nil))
}

func streamStackKitEventFile(ctx context.Context, path string, command *agentpb.StackKitCommand, sink func(*agentpb.LogEntry), done <-chan struct{}) {
	ticker := time.NewTicker(stackKitProgressPollInterval)
	defer ticker.Stop()
	offset := 0
	read := func(final bool) {
		payload, err := os.ReadFile(filepath.Clean(path))
		if err != nil || offset >= len(payload) {
			return
		}
		remaining := payload[offset:]
		end := bytes.LastIndexByte(remaining, '\n')
		if end < 0 {
			if !final {
				return
			}
			end = len(remaining) - 1
		}
		chunk := remaining[:end+1]
		offset += end + 1
		for _, line := range bytes.Split(chunk, []byte{'\n'}) {
			emitStackKitProgressLine(command, line, sink)
		}
	}
	for {
		select {
		case <-ctx.Done():
			read(true)
			return
		case <-done:
			read(true)
			return
		case <-ticker.C:
			read(false)
		}
	}
}

func emitStackKitProgressLine(command *agentpb.StackKitCommand, raw []byte, sink func(*agentpb.LogEntry)) {
	if sink == nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var event map[string]any
	if json.Unmarshal(raw, &event) != nil {
		return
	}
	phase, _ := event["phase"].(string)
	status, _ := event["status"].(string)
	message, _ := event["message"].(string)
	if strings.TrimSpace(message) == "" {
		message = strings.TrimSpace(phase + " " + status)
	}
	fields := forwardedStackKitEventFields(event)
	fields["phase"], fields["status"] = phase, status
	entry := stackKitLiveLogEntry(command, stackKitProgressLevel(status), message, fields)
	if rawTime, _ := event["time"].(string); rawTime != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawTime); err == nil {
			entry.TimestampUnix = parsed.Unix()
		}
	}
	sink(entry)
}

func stackKitLiveLogEntry(command *agentpb.StackKitCommand, level, message string, fields map[string]string) *agentpb.LogEntry {
	if fields == nil {
		fields = map[string]string{}
	}
	if command != nil {
		fields["command_id"] = command.CommandId
		fields["job_id"] = stackkitcommand.JobID(command.CommandId)
		fields["stackkit"] = command.Stackkit
		fields["stack_name"] = command.StackName
	}
	return &agentpb.LogEntry{TimestampUnix: time.Now().UTC().Unix(), Level: level, Message: secrets.Redact(message), Fields: fields}
}

func stackKitProgressLevel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "error":
		return "error"
	case "warning", "warn", "skipped":
		return "warn"
	default:
		return "info"
	}
}

// FailureResult returns the same bounded, redacted result envelope used by a
// failed StackKits child process. Runtime admission wrappers use it when an
// exact release cannot be converged before the command is allowed to execute.
func (executor *StackKitExecutor) FailureResult(command *agentpb.StackKitCommand, runErr error) *agentpb.StackKitResult {
	started := time.Now().UTC()
	result := &agentpb.StackKitResult{
		StartedAtUnix: started.Unix(),
		ExitCode:      1,
	}
	if command != nil {
		result.CommandId = command.CommandId
		result.Release = cloneStackKitReleasePin(command.Release)
	}
	if runErr == nil {
		runErr = errors.New("StackKits runtime admission failed")
	}
	if command != nil && stackkitcommand.IsOwnerRecoveryOperation(command.Operation) {
		return stackkitcommand.OwnerRecoveryAnswer(command, result, stackkitcommand.OwnerRecoveryNotStarted)
	}
	if command != nil && stackkitcommand.IsGuardHostOperation(command.Operation) {
		// The host routes read the reason from the document, never from stderr.
		result.CommandResultSchemaVersion = stackKitCommandResultVersion
		result.EventsSchemaVersion = stackKitRolloutEventVersion
		result.FinishedAtUnix = time.Now().UTC().Unix()
		return finishHostOperationResult(result, command, stackkitcommand.HostOperationData{}, runErr)
	}
	return finishStackKitResult(result, command, nil, nil, runErr, started)
}
