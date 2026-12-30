// Package agent provides the agent-side gRPC client for communication with Core.
package agent

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/servertls"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/fulllocal"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/usernotice"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

// Version is the agent version (set at build time).
var Version = "dev"

// nopHandler is a handler that discards all log records.
type nopHandler struct{}

func (nopHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (nopHandler) Handle(context.Context, slog.Record) error { return nil }
func (h nopHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h nopHandler) WithGroup(string) slog.Handler           { return h }

var nopLogger = slog.New(nopHandler{})

// Client handles communication with the kombifyHomelab Core.
type Client struct {
	coreAddr   string
	agentID    string
	hostname   string
	version    string
	tlsConfig  *tls.Config
	registered bool

	// gRPC connection and client
	conn   *grpc.ClientConn
	client agentpb.AgentServiceClient

	// Agent configuration from Core
	config *agentpb.AgentConfig

	// Channels for command handling
	commands         chan Command
	results          chan CommandResult
	stackKitResults  chan *agentpb.StackKitResult
	stackKitLogs     chan *agentpb.LogEntry
	stackKitExecutor *StackKitExecutor

	// progress, when set, is called at every heartbeat attempt.
	progress func()

	// resourceProvider, when set, supplies real host resource usage for
	// heartbeats (see ResourceSampler). Without it the heartbeat falls back
	// to process-local proxy metrics.
	resourceProvider func() *agentpb.ResourceUsage

	// dialOptsOverride replaces the mTLS dial options entirely when set.
	// Test-only hook (bufconn); never set in production paths.
	dialOptsOverride []grpc.DialOption

	// Synchronization
	mu     sync.RWMutex
	closed bool

	// Logger
	log *slog.Logger
}

// logger returns the client's logger or a nop logger if not set.
func (c *Client) logger() *slog.Logger {
	if c.log != nil {
		return c.log
	}
	return nopLogger
}

// Config holds the agent client configuration.
type Config struct {
	CoreAddress string
	AgentID     string
	Hostname    string // Optional, auto-detected if empty
	CertFile    string // Agent certificate (for mTLS)
	KeyFile     string // Agent private key
	CAFile      string // Core CA certificate
	Logger      *slog.Logger
	// StackKitExecutor overrides the typed StackKits lifecycle adapter.
	// Production defaults to an executor backed by the local release pin/cache.
	StackKitExecutor *StackKitExecutor
}

// NewClient creates a new agent client with mTLS configuration.
func NewClient(cfg Config) (*Client, error) {
	// Validate configuration
	if cfg.CoreAddress == "" {
		return nil, fmt.Errorf("core address is required")
	}
	if cfg.AgentID == "" {
		return nil, fmt.Errorf("agent ID is required")
	}
	if cfg.CertFile == "" {
		return nil, fmt.Errorf("certificate file path is required")
	}
	if cfg.KeyFile == "" {
		return nil, fmt.Errorf("key file path is required")
	}
	if cfg.CAFile == "" {
		return nil, fmt.Errorf("CA file path is required")
	}

	tlsConfig, err := loadTLSConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to load TLS config: %w", err)
	}

	// Auto-detect hostname if not provided
	hostname := cfg.Hostname
	if hostname == "" {
		hostname, _ = os.Hostname()
	}

	// Use provided logger or create default
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	log = log.With("component", "agent-client", "agent_id", cfg.AgentID)
	stackKitExecutor := cfg.StackKitExecutor
	if stackKitExecutor == nil {
		stackKitExecutor = NewStackKitExecutorFromEnv()
	}

	return &Client{
		coreAddr:         cfg.CoreAddress,
		agentID:          cfg.AgentID,
		hostname:         hostname,
		version:          Version,
		tlsConfig:        tlsConfig,
		commands:         make(chan Command, 100),
		results:          make(chan CommandResult, 100),
		stackKitResults:  make(chan *agentpb.StackKitResult, 32),
		stackKitLogs:     make(chan *agentpb.LogEntry, 512),
		stackKitExecutor: stackKitExecutor,
		log:              log,
	}, nil
}

// loadTLSConfig creates the agent's mTLS client configuration from the shared
// go-common servertls foundation: it presents the agent certificate, pins the
// Core CA and speaks TLS 1.3 only.
func loadTLSConfig(cfg Config) (*tls.Config, error) {
	tc, err := servertls.ClientTLSConfig(cfg.CertFile, cfg.KeyFile, cfg.CAFile)
	if err != nil {
		return nil, err
	}
	tc.MinVersion = tls.VersionTLS13
	return tc, nil
}

// Connect establishes gRPC connection to Core with mTLS.
func (c *Client) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil {
		return nil // Already connected
	}

	c.logger().Info("connecting_to_core", "address", c.coreAddr)

	// Create gRPC dial options with mTLS
	opts := c.dialOptsOverride
	if opts == nil {
		creds := credentials.NewTLS(c.tlsConfig)
		opts = []grpc.DialOption{
			grpc.WithTransportCredentials(creds),
			grpc.WithKeepaliveParams(keepalive.ClientParameters{
				Time:                30 * time.Second, // Ping server every 30s
				Timeout:             10 * time.Second, // Wait 10s for pong
				PermitWithoutStream: true,             // Ping even without active streams
			}),
		}
		if fulllocal.Active() {
			// A node daemon under Full Local only connects to a core in the homelab.
			guarded := fulllocal.Dial(nil)
			opts = append(opts, grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
				return guarded(ctx, "tcp", address)
			}))
		}
	}

	// Establish connection
	conn, err := grpc.NewClient(c.coreAddr, opts...)
	if err != nil {
		return fmt.Errorf("failed to connect to core: %w", err)
	}

	c.conn = conn
	c.client = agentpb.NewAgentServiceClient(conn)

	c.logger().Info("connected_to_core", "address", c.coreAddr)
	return nil
}

// Register sends registration request to Core and receives agent configuration.
func (c *Client) Register(ctx context.Context) error {
	c.mu.Lock()
	if c.registered {
		c.mu.Unlock()
		return nil
	}
	client := c.client
	c.mu.Unlock()

	if client == nil {
		return fmt.Errorf("not connected to core")
	}

	c.logger().Info("registering_with_core",
		"hostname", c.hostname,
		"os", runtime.GOOS,
		"arch", runtime.GOARCH,
		"version", c.version,
	)

	capabilities := []string{
		commandTypeHealthCheck,
		commandTypeGetLogs,
		"status_report",
	}
	if c.stackKitExecutor.Available() {
		capabilities = append(capabilities, c.stackKitExecutor.ApplicationCapabilities()...)
		capabilities = append(capabilities,
			StackKitAgentCapability,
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
		)
		// Host maintenance is not advertised on the mTLS registration path:
		// its heartbeat does not report host_boot_id or the machine-id
		// digest, without which a reboot cannot be verified or the
		// control-plane host recognized.
	}
	req := &agentpb.RegisterRequest{
		AgentId:      c.agentID,
		Hostname:     c.hostname,
		Os:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		Version:      c.version,
		Capabilities: capabilities,
	}

	resp, err := client.Register(ctx, req)
	if err != nil {
		return fmt.Errorf("registration failed: %w", err)
	}

	if !resp.Accepted {
		return fmt.Errorf("registration rejected by core")
	}

	c.mu.Lock()
	c.registered = true
	c.config = resp.Config
	// Update agent ID if core assigned a different one
	if resp.AssignedId != "" && resp.AssignedId != c.agentID {
		c.logger().Info("agent_id_reassigned",
			"old_id", c.agentID,
			"new_id", resp.AssignedId,
		)
		c.agentID = resp.AssignedId
	}
	c.mu.Unlock()

	c.logger().Info("registered_with_core",
		"assigned_id", resp.AssignedId,
		"config_received", resp.Config != nil,
	)

	return nil
}

// HandleCommands establishes a bidirectional command stream with Core.
// This is a blocking call that processes commands until the context is canceled.
func (c *Client) HandleCommands(ctx context.Context) error {
	c.mu.RLock()
	client := c.client
	agentID := c.agentID
	c.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("not connected to core")
	}

	c.logger().Info("starting_command_stream")

	// Establish bidirectional stream
	stream, err := client.CommandStream(ctx)
	if err != nil {
		return fmt.Errorf("failed to open command stream: %w", err)
	}
	// Core authenticates the mTLS peer first, then requires the stream's first
	// application frame to bind that peer to the claimed agent ID before it
	// dequeues any command. Without this frame both sides wait on Recv forever.
	if err := stream.Send(&agentpb.AgentMessage{AgentId: agentID}); err != nil {
		return fmt.Errorf("failed to identify command stream: %w", err)
	}

	// Handle incoming commands in a separate goroutine
	errChan := make(chan error, 2)
	go c.receiveCommandStream(ctx, stream, errChan)
	go c.sendCommandStream(ctx, stream, agentID, errChan)

	// Wait for either goroutine to finish
	err = <-errChan
	if err != nil && err != context.Canceled {
		c.logger().Error("command_stream_error", "error", err.Error())
	}
	return err
}

// AgentID returns the current agent ID.
func (c *Client) AgentID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.agentID
}

// reset tears down the gRPC connection so the client can re-dial, without
// closing the command/result channels — those outlive individual connections
// and are owned by Close. Used by the Supervisor between reconnect attempts.
func (c *Client) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil {
		if err := c.conn.Close(); err != nil {
			c.logger().Warn("connection_close_failed", "error", err.Error())
		}
		c.conn = nil
		c.client = nil
	}
	c.registered = false
}

// Close gracefully closes the connection to Core.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil
	}
	c.closed = true

	c.logger().Info("closing_connection")

	// Close channels safely
	close(c.commands)
	close(c.results)

	// Close gRPC connection
	if c.conn != nil {
		if err := c.conn.Close(); err != nil {
			return fmt.Errorf("failed to close gRPC connection: %w", err)
		}
		c.conn = nil
		c.client = nil
	}

	return nil
}

// PushMetrics sends a batch of metric samples to Core (Monitoring 2.0).
func (c *Client) PushMetrics(ctx context.Context, samples []*agentpb.MetricSample) error {
	c.mu.RLock()
	client := c.client
	agentID := c.agentID
	c.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("not connected to core")
	}
	if len(samples) == 0 {
		return nil
	}

	batch := &agentpb.MetricsBatch{
		AgentId:       agentID,
		TimestampUnix: time.Now().UnixMilli(),
		Samples:       samples,
	}
	ack, err := client.PushMetrics(ctx, batch)
	if err != nil {
		return fmt.Errorf("push metrics failed: %w", err)
	}
	if ack != nil && !ack.Accepted {
		return fmt.Errorf("metrics batch rejected by core: %s", ack.Error)
	}
	return nil
}

// ReportPreCheckResults sends pre-check results to Core via the StatusReport RPC.
// This should be called after agent registration to report system capabilities.
func (c *Client) ReportPreCheckResults(ctx context.Context, results []PreCheckResult) error {
	c.mu.RLock()
	client := c.client
	agentID := c.agentID
	c.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("not connected to core")
	}

	c.logger().Info("reporting_precheck_results", "count", len(results))

	// Convert PreCheckResults to ServiceStatus messages for transport
	// Note: We're reusing the ServiceStatus message type since pre-checks
	// report service readiness. The "service_id" contains the check type.
	var services []*agentpb.ServiceStatus
	for _, result := range results {
		// Serialize details to health message
		var healthMsg string
		if result.Message != "" {
			healthMsg = result.Message
		}
		if result.Error != "" {
			healthMsg = result.Error
		}

		services = append(services, &agentpb.ServiceStatus{
			ServiceId:     "precheck:" + result.Type,
			State:         string(result.Status),
			Healthy:       result.Status == PreCheckStatusPassed,
			HealthMessage: healthMsg,
		})
	}

	req := &agentpb.StatusReport{
		AgentId:       agentID,
		TimestampUnix: time.Now().Unix(),
		Services:      services,
	}

	resp, err := client.ReportStatus(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to report pre-check results: %w", err)
	}

	if !resp.Received {
		c.logger().Warn("precheck_results_not_acknowledged")
	}

	c.logger().Info("precheck_results_reported", "acknowledged", resp.Received)
	return nil
}

// RunAndReportPreChecks executes pre-checks and reports results to Core.
// This is a convenience method that combines PreCheckRunner with reporting.
func (c *Client) RunAndReportPreChecks(ctx context.Context, runner *PreCheckRunner) ([]PreCheckResult, error) {
	results := runner.RunAll(ctx)

	if err := c.ReportPreCheckResults(ctx, results); err != nil {
		c.logger().Warn("failed_to_report_prechecks", "error", err.Error())
		return results, err
	}

	return results, nil
}

// ReportUserNotification forwards one user-authored smart-home notice to Core.
// A refusal (text over the bound, rate limit, unknown audience) is a structured
// result, not an error.
func (c *Client) ReportUserNotification(ctx context.Context, notice usernotice.Notice) (usernotice.Result, error) {
	c.mu.RLock()
	client := c.client
	agentID := c.agentID
	c.mu.RUnlock()
	if client == nil {
		return usernotice.Result{}, fmt.Errorf("not connected to core")
	}
	ack, err := client.ReportUserNotification(ctx, &agentpb.UserNotification{
		AgentId: agentID, AutomationId: notice.AutomationID, Text: notice.Text, Audience: notice.Audience,
		MemberUsername: notice.MemberUsername, Source: notice.Source,
	})
	if err != nil {
		return usernotice.Result{}, fmt.Errorf("report user notification failed: %w", err)
	}
	return usernotice.Result{
		Accepted: ack.GetAccepted(), RefusalCode: ack.GetRefusalCode(),
		RetryAfter: time.Duration(ack.GetRetryAfterSeconds()) * time.Second, Recipients: int(ack.GetRecipients()),
	}, nil
}

// Forward lets the client be the listener's Forwarder on the gRPC channel.
func (c *Client) Forward(ctx context.Context, notice usernotice.Notice) (usernotice.Result, error) {
	return c.ReportUserNotification(ctx, notice)
}
