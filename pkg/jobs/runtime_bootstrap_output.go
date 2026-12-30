package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

func classifyRuntimeTargetBootstrapError(err error, output string) string {
	if err == nil {
		return RuntimeTargetBootstrapReady
	}
	if errors.Is(err, context.Canceled) {
		return RuntimeTargetBootstrapCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return RuntimeTargetBootstrapTimeout
	}
	var missingExit *ssh.ExitMissingError
	if errors.As(err, &missingExit) {
		return RuntimeTargetBootstrapSessionLost
	}
	text := strings.ToLower(err.Error() + "\n" + output)
	switch {
	case strings.Contains(text, "without exit status or exit signal"):
		return RuntimeTargetBootstrapSessionLost
	case strings.Contains(text, "unable to authenticate") ||
		strings.Contains(text, "permission denied") ||
		strings.Contains(text, "parse ssh"):
		return RuntimeTargetBootstrapSSHAuth
	case isRuntimeTargetSSHReadinessError(err) ||
		strings.Contains(text, "ssh bootstrap dial") ||
		strings.Contains(text, "connection refused") ||
		strings.Contains(text, "no route to host"):
		return RuntimeTargetBootstrapSSHNotReady
	case strings.Contains(text, "agent_convergence"):
		return RuntimeTargetBootstrapAgentFailed
	case strings.Contains(text, "docker") ||
		strings.Contains(text, "apt-get") ||
		strings.Contains(text, "cloud-init") ||
		strings.Contains(text, "get.docker.com"):
		return RuntimeTargetBootstrapDockerFailed
	default:
		return RuntimeTargetBootstrapUnknown
	}
}

func isRuntimeTargetBootstrapRetryable(reason string) bool {
	switch reason {
	case RuntimeTargetBootstrapSessionLost, RuntimeTargetBootstrapSSHNotReady, RuntimeTargetBootstrapTimeout:
		return true
	default:
		return false
	}
}

func appendBootstrapAttemptOutput(existing string, attempt int, output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return existing
	}
	prefix := fmt.Sprintf("attempt=%d\n", attempt)
	if existing == "" {
		return prefix + output
	}
	return existing + "\n\n" + prefix + output
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type runtimeTargetBootstrapOutput struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	pending  string
	progress func(stackKitCLIProgressEvent)
}

func (w *runtimeTargetBootstrapOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buffer.Write(p)
	w.pending += string(p)
	for {
		line, rest, ok := strings.Cut(w.pending, "\n")
		if !ok {
			break
		}
		w.pending = rest
		if event, parsed := parseRuntimeTargetBootstrapProgressLine(line); parsed && w.progress != nil {
			w.progress(event)
		}
	}
	return n, err
}

func (w *runtimeTargetBootstrapOutput) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}

func parseRuntimeTargetBootstrapProgressLine(line string) (stackKitCLIProgressEvent, bool) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 0 {
		return stackKitCLIProgressEvent{}, false
	}
	event := stackKitCLIProgressEvent{Attributes: map[string]string{}}
	for _, field := range fields {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "phase":
			event.Phase = value
		case "status":
			event.Status = value
		default:
			event.Attributes[key] = value
		}
	}
	if event.Phase == "" {
		return stackKitCLIProgressEvent{}, false
	}
	if len(event.Attributes) == 0 {
		event.Attributes = nil
	}
	return event, true
}

func (b *SSHRuntimeTargetBootstrapper) runCommand(ctx context.Context, client *ssh.Client, command string, progress func(stackKitCLIProgressEvent)) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer func() { _ = session.Close() }()

	output := &runtimeTargetBootstrapOutput{progress: progress}
	session.Stdout = output
	session.Stderr = output
	type commandResult struct{ err error }
	done := make(chan commandResult, 1)
	go func() {
		done <- commandResult{err: session.Run(command)}
	}()

	select {
	case <-ctx.Done():
		_ = session.Close()
		return output.String(), ctx.Err()
	case result := <-done:
		if result.err != nil {
			return output.String(), fmt.Errorf("bootstrap managed runtime target: %w", result.err)
		}
		return output.String(), nil
	}
}
