package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Command represents a command received from Core.
type Command struct {
	ID          string
	Type        string
	Command     string
	Args        []string
	Environment map[string]string
	WorkDir     string
	Timeout     time.Duration
}

// CommandResult represents the result of executing a command.
type CommandResult struct {
	CommandID  string
	ExitCode   int
	Stdout     string
	Stderr     string
	StartedAt  time.Time
	FinishedAt time.Time
	Error      error
}

func (c *Client) receiveCommandStream(
	ctx context.Context,
	stream agentpb.AgentService_CommandStreamClient,
	errChan chan<- error,
) {
	for {
		msg, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				errChan <- nil
				return
			}
			errChan <- fmt.Errorf("stream receive error: %w", err)
			return
		}
		c.logger().Debug("command_received", "message_id", msg.MessageId)
		if c.handleCoreCommandMessage(ctx, msg, errChan) {
			return
		}
	}
}

func (c *Client) handleCoreCommandMessage(ctx context.Context, msg *agentpb.CoreMessage, errChan chan<- error) bool {
	switch payload := msg.Payload.(type) {
	case *agentpb.CoreMessage_Execute:
		commandType := strings.ToLower(strings.TrimSpace(payload.Execute.Command))
		cmd := Command{
			ID: payload.Execute.CommandId, Type: commandType, Command: commandType,
			Args: payload.Execute.Args, Environment: payload.Execute.Environment,
			WorkDir: payload.Execute.WorkingDirectory,
			Timeout: time.Duration(payload.Execute.TimeoutSeconds) * time.Second,
		}
		select {
		case c.commands <- cmd:
			c.logger().Info("command_queued", "command_id", cmd.ID, "command", cmd.Command)
			return false
		case <-ctx.Done():
			return true
		}
	case *agentpb.CoreMessage_TofuCommand:
		commandID := ""
		if payload.TofuCommand != nil {
			commandID = payload.TofuCommand.GetCommandId()
		}
		c.rejectRetiredDirectIaC(commandID, "tofu")
	case *agentpb.CoreMessage_TerramateCommand:
		commandID := ""
		if payload.TerramateCommand != nil {
			commandID = payload.TerramateCommand.GetCommandId()
		}
		c.rejectRetiredDirectIaC(commandID, "terramate")
	case *agentpb.CoreMessage_StackkitCommand:
		if payload.StackkitCommand == nil {
			c.logger().Warn("stackkit_command_rejected", "reason", "empty typed command")
			return false
		}
		go c.executeStackKitCommand(ctx, payload.StackkitCommand)
	case *agentpb.CoreMessage_ConfigUpdate:
		c.logger().Info("config_update_received")
		c.mu.Lock()
		c.config = payload.ConfigUpdate.NewConfig
		c.mu.Unlock()
	case *agentpb.CoreMessage_Shutdown:
		c.logger().Warn("shutdown_requested", "reason", payload.Shutdown.Reason, "graceful", payload.Shutdown.Graceful)
		errChan <- fmt.Errorf("shutdown requested: %s", payload.Shutdown.Reason)
		return true
	}
	return false
}

func (c *Client) executeStackKitCommand(ctx context.Context, command *agentpb.StackKitCommand) {
	result := c.stackKitExecutor.ExecuteStreaming(ctx, command, func(entry *agentpb.LogEntry) {
		select {
		case c.stackKitLogs <- entry:
		case <-ctx.Done():
		}
	})
	select {
	case c.stackKitResults <- result:
	case <-ctx.Done():
	}
}

func (c *Client) sendCommandStream(
	ctx context.Context,
	stream agentpb.AgentService_CommandStreamClient,
	agentID string,
	errChan chan<- error,
) {
	for {
		select {
		case <-ctx.Done():
			errChan <- ctx.Err()
			return
		case result, ok := <-c.results:
			if !ok {
				errChan <- nil
				return
			}
			msg := &agentpb.AgentMessage{
				AgentId: agentID,
				Payload: &agentpb.AgentMessage_CommandResult{CommandResult: &agentpb.CommandResult{
					CommandId: result.CommandID, ExitCode: clampIntToInt32(result.ExitCode),
					Stdout: result.Stdout, Stderr: result.Stderr,
					StartedAtUnix: result.StartedAt.Unix(), FinishedAtUnix: result.FinishedAt.Unix(),
				}},
			}
			if err := stream.Send(msg); err != nil {
				c.logger().Error("failed_to_send_result", "command_id", result.CommandID, "error", err.Error())
			} else {
				c.logger().Debug("result_sent", "command_id", result.CommandID)
			}
		case result := <-c.stackKitResults:
			if result == nil {
				continue
			}
			msg := &agentpb.AgentMessage{AgentId: agentID, Payload: &agentpb.AgentMessage_StackkitResult{StackkitResult: result}}
			if err := stream.Send(msg); err != nil {
				c.logger().Error("failed_to_send_stackkit_result", "command_id", result.CommandId, "error", err.Error())
			} else {
				c.logger().Debug("stackkit_result_sent", "command_id", result.CommandId)
			}
		case entry := <-c.stackKitLogs:
			if entry == nil {
				continue
			}
			if err := stream.Send(&agentpb.AgentMessage{AgentId: agentID, Payload: &agentpb.AgentMessage_LogEntry{LogEntry: entry}}); err != nil {
				c.logger().Warn("failed_to_send_stackkit_log", "error", err.Error())
			}
		}
	}
}

// Commands returns a channel of commands received from Core.
func (c *Client) Commands() <-chan Command {
	return c.commands
}

// SendResult sends a command execution result back to Core.
func (c *Client) SendResult(result CommandResult) {
	c.results <- result
}

func (c *Client) rejectRetiredDirectIaC(commandID, kind string) {
	now := time.Now()
	stderr := fmt.Sprintf("%s commands are retired; use the typed StackKits command path", kind)
	c.logger().Warn("direct_iac_command_rejected", "command_id", commandID, "kind", kind)
	c.SendResult(CommandResult{
		CommandID:  commandID,
		ExitCode:   1,
		Stderr:     stderr,
		StartedAt:  now,
		FinishedAt: now,
		Error:      fmt.Errorf("%s", stderr),
	})
}
