package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func stackKitCommandResultStatus(data []byte, commandName string) (string, bool) {
	if len(bytes.TrimSpace(data)) == 0 || !json.Valid(data) {
		return "", false
	}
	var identity struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
	}
	if err := json.Unmarshal(data, &identity); err != nil {
		return "", false
	}
	valid := identity.SchemaVersion == stackKitCommandResultVersion &&
		identity.Command == commandName &&
		(identity.Status == "success" || identity.Status == "failed" || identity.Status == "denied")
	return identity.Status, valid
}

func readStackKitEvents(path string) ([][]byte, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read StackKits event spool: %w", err)
	}
	defer file.Close()
	limited := io.LimitReader(file, maxStackKitCommandEventBytes+1)
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64<<10), maxStackKitCommandEventLine)
	events := make([][]byte, 0, 32)
	var total int
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		total += len(line) + 1
		if total > maxStackKitCommandEventBytes {
			return nil, fmt.Errorf("StackKits event spool exceeds %d bytes", maxStackKitCommandEventBytes)
		}
		if len(events) >= maxStackKitCommandEventCount {
			return nil, fmt.Errorf("StackKits event spool exceeds %d events", maxStackKitCommandEventCount)
		}
		var identity struct {
			Time   time.Time `json:"time"`
			Phase  string    `json:"phase"`
			Status string    `json:"status"`
		}
		if !json.Valid(line) || json.Unmarshal(line, &identity) != nil ||
			identity.Time.IsZero() || strings.TrimSpace(identity.Phase) == "" ||
			!stackkitcommand.ValidRolloutStatus(identity.Status) {
			return nil, fmt.Errorf("StackKits event spool contains a malformed rollout event")
		}
		events = append(events, []byte(secrets.Redact(string(line))))
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan StackKits event spool: %w", err)
	}
	return events, nil
}

func stackKitReleasePinFromReceipt(receipt stackkitrelease.Receipt) *agentpb.StackKitReleasePin {
	return &agentpb.StackKitReleasePin{
		Version:            receipt.Version,
		PlatformOs:         receipt.Platform.OS,
		PlatformArch:       receipt.Platform.Arch,
		ArchiveSha256:      receipt.ArchiveSHA256,
		ReleaseIndexSha256: receipt.IndexSHA256,
	}
}

func cloneStackKitReleasePin(pin *agentpb.StackKitReleasePin) *agentpb.StackKitReleasePin {
	if pin == nil {
		return nil
	}
	return &agentpb.StackKitReleasePin{
		Version:            pin.Version,
		PlatformOs:         pin.PlatformOs,
		PlatformArch:       pin.PlatformArch,
		ArchiveSha256:      pin.ArchiveSha256,
		ReleaseIndexSha256: pin.ReleaseIndexSha256,
	}
}

type connectorExecutorKey struct{}
type agentLinkExecutorKey struct{}

// WithConnectorExecutor selects split Guard custody for a privileged connector
// child.
func WithConnectorExecutor(ctx context.Context) context.Context {
	return context.WithValue(ctx, connectorExecutorKey{}, true)
}

// WithAgentLinkExecutor selects split Guard custody for an authenticated
// AGENT_LINK_INSTALL child only.
func WithAgentLinkExecutor(ctx context.Context) context.Context {
	return context.WithValue(ctx, agentLinkExecutorKey{}, true)
}

type runtimePrepareExecutorKey struct{}

// WithRuntimePrepareExecutor admits the preparation of the container runtime:
// the privileged executor verified a signed command for exactly this server.
func WithRuntimePrepareExecutor(ctx context.Context) context.Context {
	return context.WithValue(ctx, runtimePrepareExecutorKey{}, true)
}

func stackKitSplitGuardExecutorEnv(ctx context.Context, operation agentpb.StackKitOperation) bool {
	if split, _ := ctx.Value(connectorExecutorKey{}).(bool); split && stackkitcommand.IsApplicationConnectorOperation(operation) {
		return true
	}
	if split, _ := ctx.Value(agentLinkExecutorKey{}).(bool); split && operation == agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL {
		return true
	}
	return false
}

func stackKitChildEnvironment(environment []string) []string {
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(strings.TrimSpace(key))
		if strings.HasPrefix(upper, "KOMBIFY_") ||
			strings.HasPrefix(upper, "HOMELAB_") ||
			strings.HasPrefix(upper, "SERVICE_AUTH_") ||
			upper == "STACKKIT_ADMIN_TOKEN" || upper == stackKitCommandDeadlineEnv {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

// stackKitTimedOut begins the message of a command whose time, or whose Guard,
// ended before StackKits answered.
const stackKitTimedOut = "StackKits command timed out after "

// StackKitCommandCutOff reports that the StackKits process of a failed command
// was ended from outside, by a signal or by the end of its time. Such a result
// says nothing about how the change ended.
func StackKitCommandCutOff(result *agentpb.StackKitResult) bool {
	return result.GetExitCode() < 0 || strings.Contains(result.GetStderr(), stackKitTimedOut)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 1
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return secrets.Redact(err.Error())
}

type boundedStackKitBuffer struct {
	buffer    bytes.Buffer
	remaining int
	truncated bool
}

func newBoundedStackKitBuffer(limit int) *boundedStackKitBuffer {
	return &boundedStackKitBuffer{remaining: limit}
}

func (buffer *boundedStackKitBuffer) Write(data []byte) (int, error) {
	original := len(data)
	if buffer.remaining > 0 {
		write := len(data)
		if write > buffer.remaining {
			write = buffer.remaining
		}
		_, _ = buffer.buffer.Write(data[:write])
		buffer.remaining -= write
		if write < len(data) {
			buffer.truncated = true
		}
	} else if len(data) > 0 {
		buffer.truncated = true
	}
	return original, nil
}

func (buffer *boundedStackKitBuffer) String() string {
	if buffer == nil {
		return ""
	}
	if buffer.truncated {
		return buffer.buffer.String() + stackKitOutputTruncationMessage
	}
	return buffer.buffer.String()
}

// nodeBackupBindingsKey is the Inventory section the node itself writes when
// `backup target import` issues its own backup-target binding. Core's Inventory
// carries observed facts and execution channels only, so replacing the node's
// Inventory must never drop the node-issued binding.
const nodeBackupBindingsKey = "externalBackupTargetBindings"

func preserveNodeIssuedBackupBinding(workDir string, incoming map[string]any) error {
	if _, carries := incoming[nodeBackupBindingsKey]; carries {
		return nil
	}
	raw, err := nodehome.ReadFile(workDir, ".stackkit/inventory.json", maxStackKitInventoryBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the node StackKits Inventory before replacing it: %w", err)
	}
	var existing map[string]any
	if err := json.Unmarshal(raw, &existing); err != nil {
		return fmt.Errorf("decode the node StackKits Inventory before replacing it: %w", err)
	}
	if bindings, ok := existing[nodeBackupBindingsKey]; ok {
		incoming[nodeBackupBindingsKey] = bindings
	}
	return nil
}
