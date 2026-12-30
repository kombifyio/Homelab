// Package grpcserver implements the gRPC server for agent communication.
// This file handles command sending and streaming: SendCommand, CommandStream, and queue operations.
package grpcserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var diagnosticCommandTypes = map[string]struct{}{
	diagnosticCommandHealthCheck: {},
	diagnosticCommandGetLogs:     {},
}

const diagnosticCommandHealthCheck, diagnosticCommandGetLogs = "health_check", "get_logs"

var errDirectIaCRetired = errors.New("direct tofu/terramate commands are retired; use the typed StackKits command path")

// agentCommandStream is the server side of one agent's command stream.
type agentCommandStream = grpc.BidiStreamingServer[agentpb.AgentMessage, agentpb.CoreMessage]

// CommandStream implements agentpb.AgentServiceServer.CommandStream
func (s *Server) CommandStream(stream agentCommandStream) error {
	agentID, err := s.openCommandStream(stream)
	if err != nil {
		return err
	}

	s.log.Info("command_stream_opened", "agent_id", agentID)

	// Create a done channel for cleanup
	done := make(chan struct{})
	defer close(done)

	// Goroutine to send commands to agent using backpressure-aware queues (S7)
	go s.dispatchQueuedCommands(stream, agentID, done)

	// Main loop to receive messages from agent
	return s.receiveAgentMessages(stream, agentID)
}

// openCommandStream reads the identifying first message and authorizes the
// agent it names before anything is delivered on the stream.
func (s *Server) openCommandStream(stream agentCommandStream) (string, error) {
	msg, err := stream.Recv()
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "failed to receive initial message: %v", err)
	}

	agentID := msg.AgentId
	if agentID == "" {
		return "", status.Error(codes.InvalidArgument, "agent_id is required in initial message")
	}
	if err := s.authorizeCommandStream(stream.Context(), agentID); err != nil {
		return "", err
	}
	return agentID, nil
}

// dispatchQueuedCommands delivers queued commands until the stream ends, the
// agent disconnects or a send fails.
func (s *Server) dispatchQueuedCommands(stream agentCommandStream, agentID string, done <-chan struct{}) {
	// Polling ticker for queue checks (backpressure queues don't use channels directly)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if !s.agentConnected(agentID) {
				return
			}
			if !s.dispatchNextCommand(stream, agentID) {
				return
			}
		}
	}
}

// dispatchNextCommand sends at most one queued command, typed StackKits
// commands first. It reports false when the send failed.
func (s *Server) dispatchNextCommand(stream agentCommandStream, agentID string) bool {
	stackKitEntry, found := s.stackKitCommandQueue.DequeueWithFilter(func(entry *stackKitCommandEntry) bool {
		return entry.AgentID == agentID
	})
	if found {
		return s.sendQueuedStackKitCommand(stream, agentID, stackKitEntry)
	}

	// S7: Check diagnostic command queue
	cmd, found := s.commandQueue.DequeueWithFilter(func(c *AgentCommand) bool {
		return c.AgentID == agentID
	})
	if found {
		return s.sendQueuedDiagnosticCommand(stream, agentID, cmd)
	}
	return true
}

func (s *Server) sendQueuedStackKitCommand(stream agentCommandStream, agentID string, entry *stackKitCommandEntry) bool {
	coreMsg := &agentpb.CoreMessage{
		MessageId: entry.Command.CommandId,
		Payload: &agentpb.CoreMessage_StackkitCommand{
			StackkitCommand: entry.Command,
		},
	}
	if err := stream.Send(coreMsg); err != nil {
		s.log.Error("send_stackkit_command_error", "error", err, "agent_id", agentID)
		if queueErr := s.stackKitCommandQueue.Enqueue(entry); queueErr != nil {
			s.log.Error("stackkit_requeue_failed", "error", queueErr.Error(), "cmd_id", entry.Command.CommandId)
		}
		return false
	}
	s.log.Info(
		"stackkit_command_sent",
		"cmd_id", entry.Command.CommandId,
		"agent_id", agentID,
		"operation", entry.Command.Operation.String(),
	)
	return true
}

func (s *Server) sendQueuedDiagnosticCommand(stream agentCommandStream, agentID string, cmd *AgentCommand) bool {
	// Send command to agent using oneof payload
	coreMsg := &agentpb.CoreMessage{
		MessageId: cmd.ID,
		Payload: &agentpb.CoreMessage_Execute{
			Execute: &agentpb.ExecuteCommand{
				CommandId:        cmd.ID,
				Command:          cmd.Command,
				Args:             cmd.Args,
				Environment:      cmd.Environment,
				WorkingDirectory: cmd.WorkDir,
				TimeoutSeconds:   int32(cmd.Timeout.Seconds()),
			},
		},
	}

	if err := stream.Send(coreMsg); err != nil {
		s.log.Error("send_command_error", "error", err, "agent_id", agentID)
		// Re-queue the command if send failed
		if qErr := s.commandQueue.Enqueue(cmd); qErr != nil {
			s.log.Error("command_requeue_failed", "error", qErr.Error(), "cmd_id", cmd.ID)
		}
		return false
	}
	s.log.Info("command_sent", "cmd_id", cmd.ID, "agent_id", agentID)
	return true
}

func (s *Server) receiveAgentMessages(stream agentCommandStream, agentID string) error {
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			s.log.Info("command_stream_closed", "agent_id", agentID)
			return nil
		}
		if err != nil {
			s.log.Error("stream_recv_error", "error", err, "agent_id", agentID)
			return err
		}
		s.handleAgentMessage(stream.Context(), agentID, msg)
	}
}

// handleAgentMessage routes one message by its oneof payload. A typed payload
// without content is ignored and does not count as a heartbeat.
func (s *Server) handleAgentMessage(ctx context.Context, agentID string, msg *agentpb.AgentMessage) {
	switch payload := msg.Payload.(type) {
	case *agentpb.AgentMessage_CommandResult:
		s.acceptCommandResult(agentID, payload.CommandResult)
	case *agentpb.AgentMessage_TofuResult:
		s.ignoreRetiredTofuResult(agentID, payload.TofuResult)
	case *agentpb.AgentMessage_StackkitResult:
		s.acceptStackKitResult(ctx, agentID, payload.StackkitResult)
	case *agentpb.AgentMessage_LogEntry:
		s.acceptAgentLogEntry(agentID, payload.LogEntry)
	case *agentpb.AgentMessage_ServiceStatus:
		s.logServiceStatus(agentID, payload.ServiceStatus)
	default:
		// Just a heartbeat message (no payload)
		_ = s.UpdateHeartbeat(agentID, nil)
	}
}

func (s *Server) acceptCommandResult(agentID string, reported *agentpb.CommandResult) {
	if reported == nil {
		return
	}
	result := &CommandResult{
		CommandID:  reported.CommandId,
		AgentID:    agentID,
		ExitCode:   int(reported.ExitCode),
		Stdout:     reported.Stdout,
		Stderr:     reported.Stderr,
		StartedAt:  time.Unix(reported.StartedAtUnix, 0),
		FinishedAt: time.Unix(reported.FinishedAtUnix, 0),
	}

	select {
	case s.resultQueue <- result:
		s.log.Info("result_received", "cmd_id", result.CommandID, "agent_id", agentID)
	default:
		s.log.Warn("result_queue_full")
	}
}

func (s *Server) ignoreRetiredTofuResult(agentID string, result *agentpb.TofuResult) {
	if result == nil {
		return
	}
	s.log.Warn("retired_tofu_result_ignored",
		"cmd_id", result.CommandId,
		"agent_id", agentID,
	)
}

func (s *Server) acceptStackKitResult(ctx context.Context, agentID string, result *agentpb.StackKitResult) {
	if result == nil {
		return
	}
	if err := s.stackKitHandler.HandleResult(result, agentID); err != nil {
		s.log.Warn(
			"stackkit_result_rejected",
			"error", err.Error(),
			"cmd_id", result.CommandId,
			"agent_id", agentID,
		)
		return
	}
	s.recordStackKitRoundTrip(ctx, agentID, result)
	s.appendStackKitResultLogs(agentID, result)
	s.log.Info(
		"stackkit_result_received",
		"cmd_id", result.CommandId,
		"agent_id", agentID,
		"success", result.Success,
	)
}

func (s *Server) acceptAgentLogEntry(agentID string, reported *agentpb.LogEntry) {
	if reported == nil {
		return
	}
	entry := AgentLogEntry{
		AgentID:   agentID,
		Source:    "agent-grpc",
		Timestamp: time.Unix(reported.TimestampUnix, 0),
		Level:     reported.Level,
		Message:   reported.Message,
		Fields:    reported.Fields,
	}
	s.addAgentLog(agentID, entry)
	entry = normalizeRuntimeLogEntry(entry, time.Now().UTC())
	s.log.Info("agent_log",
		"agent_id", agentID,
		"level", entry.Level,
		"message", entry.Message,
		"stack_id", entry.StackID,
		"job_id", entry.JobID,
		"lease_id", entry.LeaseID,
		"provider", entry.Provider,
	)
}

func (s *Server) logServiceStatus(agentID string, update *agentpb.ServiceStatus) {
	if update == nil {
		return
	}
	s.log.Info("service_status",
		"agent_id", agentID,
		"service_id", update.ServiceId,
		"state", update.State,
		"healthy", update.Healthy,
	)
}

func (s *Server) agentConnected(agentID string) bool {
	s.agentsMu.RLock()
	agent, ok := s.agents[agentID]
	s.agentsMu.RUnlock()
	return ok && agent.Status != agentStatusDisconnected
}

// SendCommand queues a command for an agent with backpressure handling (S7).
func (s *Server) SendCommand(cmd *AgentCommand) error {
	if err := s.validateCommandForQueue(cmd); err != nil {
		return err
	}

	if err := s.enqueueCommand(cmd); err != nil {
		return err
	}

	s.log.Info("command_queued",
		"id", cmd.ID,
		"agent", cmd.AgentID,
		"type", cmd.Type,
		"queue_size", s.commandQueue.Size(),
	)
	return nil
}

func (s *Server) validateCommandForQueue(cmd *AgentCommand) error {
	if cmd == nil {
		return fmt.Errorf("command is nil")
	}
	if cmd.ID == "" {
		return fmt.Errorf("command ID is required")
	}
	if cmd.AgentID == "" {
		return fmt.Errorf("agent ID is required")
	}
	if cmd.Type == "" {
		return fmt.Errorf("command type is required")
	}
	cmd.Type = strings.ToLower(strings.TrimSpace(cmd.Type))
	if cmd.Command == "" {
		cmd.Command = cmd.Type
	}
	if _, ok := diagnosticCommandTypes[cmd.Type]; !ok {
		return fmt.Errorf("agent command type %q is not allowed on the diagnostic command queue; use a typed command path", cmd.Type)
	}
	if cmd.Command != cmd.Type {
		return fmt.Errorf("agent diagnostic command %q must match type %q", cmd.Command, cmd.Type)
	}
	if err := normalizeDiagnosticCommand(cmd); err != nil {
		return err
	}

	s.agentsMu.RLock()
	agent, ok := s.agents[cmd.AgentID]
	s.agentsMu.RUnlock()

	if !ok {
		return fmt.Errorf("agent not connected: %s", cmd.AgentID)
	}
	if agent.Status == agentStatusDisconnected {
		return fmt.Errorf("agent is disconnected: %s", cmd.AgentID)
	}

	if err := s.enforceCommandClass(agent, cmd.Type); err != nil {
		return err
	}

	return nil
}

// enforceCommandClass enforces the per-agent AllowedCommandClasses pinned at
// registration time (Phase 7.1). When no enrollment store is wired this check
// is a no-op so legacy / standalone deployments keep working. Once an
// enrollment store is wired, an empty allowlist means no commands are allowed.
func (s *Server) enforceCommandClass(agent *ConnectedAgent, cmdClass string) error {
	if s.enrollmentStore == nil {
		return nil
	}
	if agent == nil || len(agent.AllowedCommandClasses) == 0 {
		return fmt.Errorf("command class %q is not in agent allowlist", cmdClass)
	}
	for _, c := range agent.AllowedCommandClasses {
		if c == cmdClass {
			return nil
		}
	}
	return fmt.Errorf("command class %q is not in agent %q allowlist (tenant=%s)", cmdClass, agent.ID, agent.Tenant)
}

func (s *Server) enqueueCommand(cmd *AgentCommand) error {
	if err := s.commandQueue.Enqueue(cmd); err != nil {
		if IsQueueFullError(err) {
			s.log.Warn("command_queue_full",
				"agent_id", cmd.AgentID,
				"command_id", cmd.ID,
				"queue_size", s.commandQueue.Size(),
				"max_size", s.queueConfig.MaxSize,
			)
		}
		return fmt.Errorf("command queue full: %w", err)
	}
	return nil
}

// Results returns the channel for receiving command results.
func (s *Server) Results() <-chan *CommandResult {
	return s.resultQueue
}

// SendTofuCommand rejects direct OpenTofu dispatch. Guard executes StackKits
// lifecycle commands; Advanced rendering belongs to the pinned CLI.
func (s *Server) SendTofuCommand(agentID string, cmd *agentpb.TofuCommand) error {
	_ = agentID
	_ = cmd
	return errDirectIaCRetired
}

// SendTerramateCommand rejects direct Terramate dispatch. Day-2 Advanced Mode
// is issued as a capability and executed by the pinned StackKits CLI.
func (s *Server) SendTerramateCommand(agentID string, cmd *agentpb.TerramateCommand) error {
	_ = agentID
	_ = cmd
	return errDirectIaCRetired
}

// RunPreChecks implements agentpb.AgentServiceServer.RunPreChecks (H6a: Pre-Check Execution)
// This allows the Core to request pre-deployment checks from connected agents.
func (s *Server) RunPreChecks(ctx context.Context, req *agentpb.PreCheckRequest) (*agentpb.PreCheckResponse, error) {
	s.log.Info("precheck_request", "request_id", req.RequestId, "checks_count", len(req.Checks))

	// Note: In a real implementation, this would be dispatched to the appropriate agent
	// via the CommandStream. For now, we return a placeholder indicating the feature is available.
	// The actual execution happens on the agent side (pkg/agent/precheck_runner.go).

	response := &agentpb.PreCheckResponse{
		RequestId:         req.RequestId,
		Results:           make([]*agentpb.PreCheckResult, 0, len(req.Checks)),
		AllBlockingPassed: true,
		ExecutedAtUnix:    time.Now().Unix(),
	}

	// Mark as pending - actual execution would be via agent
	for _, check := range req.Checks {
		result := &agentpb.PreCheckResult{
			Type:    check.Type,
			Status:  "pending",
			Message: "Pre-check queued for agent execution",
		}
		response.Results = append(response.Results, result)
	}

	return response, nil
}

// SendCommandWithPersistence queues a diagnostic Guard command on the live
// gRPC connection. Durable typed commands belong on pkg/agentcontrol; this
// path does not persist to PocketBase. ownerID is accepted for call-site
// compatibility and is not stored here.
func (s *Server) SendCommandWithPersistence(cmd *AgentCommand, ownerID string) error {
	_ = ownerID
	return s.SendCommand(cmd)
}

// recordStackKitRoundTrip persists the accepted result as the agent's
// round-trip evidence under its current tenant and certificate. A failure is
// logged and never rejects the result: the command already completed.
func (s *Server) recordStackKitRoundTrip(ctx context.Context, agentID string, result *agentpb.StackKitResult) {
	if s.stackKitRoundTrips == nil {
		return
	}
	agent, ok := s.GetAgent(agentID)
	if !ok || agent == nil || strings.TrimSpace(agent.Tenant) == "" || strings.TrimSpace(agent.CertSerial) == "" {
		return
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.stackKitRoundTrips(recordCtx, agent.Tenant, agentID, agent.CertSerial, result); err != nil {
		s.log.Warn("stackkit_round_trip_record_failed", "error", err.Error(), "cmd_id", result.GetCommandId(), "agent_id", agentID)
	}
}
