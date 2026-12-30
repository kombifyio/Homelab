package httpguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/terminalrelay"
)

type controlRequest struct {
	RuntimeAgentID string                  `json:"runtime_agent_id"`
	TenantID       string                  `json:"tenant_id,omitempty"`
	OwnerID        string                  `json:"owner_id,omitempty"`
	StackID        string                  `json:"stack_id,omitempty"`
	LeaseID        string                  `json:"lease_id,omitempty"`
	ServerID       string                  `json:"server_id,omitempty"`
	Capabilities   []string                `json:"capabilities,omitempty"`
	Result         *agentpb.StackKitResult `json:"result,omitempty"`
	Log            *agentpb.LogEntry       `json:"log,omitempty"`
}

type controlResponse struct {
	Data struct {
		Command          *agentpb.StackKitCommand `json:"command"`
		InventoryRefresh string                   `json:"inventory_refresh"`
	} `json:"data"`
}

func (c *Client) runControlLoop(ctx context.Context) {
	if c.durable != nil {
		c.runDurableControlLoop(ctx)
		return
	}
	backoff := newRetryBackoff(time.Second, 30*time.Second)
	for ctx.Err() == nil {
		command, err := c.pollTypedCommand(ctx)
		if err != nil {
			delay := max(backoff.Next(), retryAfterOf(err))
			c.log.Warn("guard_control_poll_failed", "error", err.Error(), "retry_in", delay.String())
			_ = waitContext(ctx, delay)
			continue
		}
		backoff.Reset()
		if command == nil {
			_ = waitContext(ctx, emptyCommandPollDelay)
			continue
		}
		commandCtx := nodeproof.WithIdentity(ctx, nodeproof.Identity{TenantID: c.cfg.TenantID, OwnerID: c.cfg.OwnerID, ServerID: c.cfg.ServerID, StackID: c.cfg.StackID})
		var result *agentpb.StackKitResult
		if streaming, ok := c.cfg.CommandExecutor.(streamingCommandExecutor); ok {
			logQueue := make(chan *agentpb.LogEntry, 512)
			logsDone := make(chan struct{})
			go func() {
				defer close(logsDone)
				for entry := range logQueue {
					if err := c.submitRuntimeLog(ctx, entry); err != nil {
						c.log.Warn("guard_runtime_log_failed", "command_id", command.GetCommandId(), "error", err.Error())
					}
				}
			}()
			result = streaming.ExecuteStreaming(commandCtx, command, func(entry *agentpb.LogEntry) {
				select {
				case logQueue <- entry:
				case <-ctx.Done():
				}
			})
			close(logQueue)
			<-logsDone
		} else {
			result = c.cfg.CommandExecutor.Execute(commandCtx, command)
		}
		c.commandFinished(command)
		if result == nil {
			result = &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: false, Stderr: "typed command executor returned no result"}
		}
		if result.CommandId == "" {
			result.CommandId = command.GetCommandId()
		}
		if err := c.submitTypedResult(ctx, result); err != nil {
			c.log.Warn("guard_control_result_failed", "command_id", command.GetCommandId(), "error", err.Error())
		}
	}
}

func (c *Client) controlIdentity() controlRequest {
	capabilities := c.hostMaintenanceCapabilities()
	if c.cfg.ApplicationCapabilities != nil {
		capabilities = append(capabilities, c.cfg.ApplicationCapabilities()...)
	}
	if c.terminalRelayCapable() {
		capabilities = append(capabilities, terminalrelay.Capability)
	}
	return controlRequest{
		RuntimeAgentID: c.cfg.RuntimeAgentID, TenantID: c.cfg.TenantID, OwnerID: c.cfg.OwnerID,
		StackID: c.cfg.StackID, LeaseID: c.cfg.LeaseID, ServerID: c.cfg.ServerID,
		Capabilities: append([]string{
			"stackkit",
			stackkitcommand.ExpectedPlanHashCapability,
			stackkitcommand.VerifyExpectedPlanHashCapability,
			stackkitcommand.RILPrimitiveHashCapability,
			stackkitcommand.RILExecutionProofCapability,
			stackkitcommand.RILRestartReceiptCapability,
			stackkitcommand.WorkspaceInstanceCapability,
			stackkitcommand.RestoreActivationCapability,
			stackkitcommand.OriginalRecoveryReleaseCapability,
			stackkitcommand.SourceGenerationInspectionCapability,
			stackkitcommand.SourceGenerationCachePreparationCapability,
			stackkitcommand.AdvancedTrustImportCapability,
			stackkitcommand.AdvancedOperationsCapability,
			stackkitcommand.FederationHandoffCapability,
			stackkitcommand.IdentityJoinCapability,
			stackkitcommand.IdentityJoinAppsCapability,
			stackkitcommand.ApplicationTransferPresignedRelayCapability,
		}, capabilities...),
	}
}

func (c *Client) terminalRelayCapable() bool {
	return c != nil && c.cfg.TerminalRelayCapable != nil && c.cfg.TerminalRelayCapable()
}

func (c *Client) hostMaintenanceCapabilities() []string {
	if c == nil || c.cfg.HostMaintenanceCapabilities == nil {
		return nil
	}
	return c.cfg.HostMaintenanceCapabilities()
}

func (c *Client) pollTypedCommand(ctx context.Context) (*agentpb.StackKitCommand, error) {
	status, body, retryAfter, err := c.postJSONExchange(ctx, c.cfg.CommandURL, c.controlIdentity(), maxCommandResponseBody)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, withRetryAfter(unexpectedStatusError(status, body), retryAfter)
	}
	var response controlResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decode typed command: %w", err)
	}
	if response.Data.InventoryRefresh != "" {
		c.requestInventoryRefresh(response.Data.InventoryRefresh)
		if response.Data.Command == nil {
			return nil, nil
		}
	}
	if response.Data.Command == nil || strings.TrimSpace(response.Data.Command.GetCommandId()) == "" {
		return nil, errors.New("typed command response is empty")
	}
	return response.Data.Command, nil
}

// Repeated polls coalesce into one normal observation cycle. A request never
// bypasses transport backoff or runs discovery concurrently with publication.
func (c *Client) requestInventoryRefresh(requestID string) {
	c.inventoryRequestMu.Lock()
	defer c.inventoryRequestMu.Unlock()
	if requestID == c.lastInventoryRequest {
		return
	}
	c.lastInventoryRequest = requestID
	c.forceInventoryPublish.Store(true)
	select {
	case c.inventoryWake <- struct{}{}:
	default:
	}
}

// commandFinished remembers a command that may have changed this host and asks
// for a measurement. The next report names it (measured_after_commands): that
// a measurement began after a command had ended is known here for certain, and
// from two clocks only by comparison.
func (c *Client) commandFinished(command *agentpb.StackKitCommand) {
	if !stackkitcommand.IsMutatingCommand(command) {
		return
	}
	c.inventoryRequestMu.Lock()
	c.finishedCommands = append(slices.Clone(c.finishedCommands), command.GetCommandId())
	c.finishedCommands = c.finishedCommands[max(0, len(c.finishedCommands)-MaxMeasuredAfterCommands):]
	c.inventoryRequestMu.Unlock()
	select {
	case c.inventoryWake <- struct{}{}:
	default:
	}
}

func (c *Client) finishedCommandIDs() []string {
	c.inventoryRequestMu.Lock()
	defer c.inventoryRequestMu.Unlock()
	return c.finishedCommands
}

func (c *Client) submitTypedResult(ctx context.Context, result *agentpb.StackKitResult) error {
	request := c.controlIdentity()
	request.Result = result
	status, body, err := c.postJSONResponse(ctx, c.cfg.CommandResultURL, request)
	if err != nil {
		return err
	}
	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		return nil
	}
	return unexpectedStatusError(status, body)
}

func (c *Client) submitRuntimeLog(ctx context.Context, entry *agentpb.LogEntry) error {
	if entry == nil || c.cfg.RuntimeLogURL == "" {
		return nil
	}
	request := c.controlIdentity()
	request.Log = entry
	status, body, err := c.postJSONResponse(ctx, c.cfg.RuntimeLogURL, request)
	if err != nil {
		return err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return unexpectedStatusError(status, body)
	}
	return nil
}
