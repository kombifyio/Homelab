package httpguard

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"time"
)

// New validates the enrollment and creates an outbound guard client. Plain
// HTTP is accepted only for loopback development targets so bearer credentials
// cannot be sent over a remote clear-text channel.
func New(cfg Config) (*Client, error) {
	if cfg.WorkerExecutor != nil {
		if cfg.CommandExecutor != nil {
			return nil, errors.New("a substrate Guard cannot execute StackKit commands")
		}
		if err := validateEndpointURL(cfg.WorkerCommandURL); err != nil {
			return nil, err
		}
		if err := validateEndpointURL(cfg.WorkerResultURL); err != nil {
			return nil, err
		}
	}
	cfg.HeartbeatURL = strings.TrimSpace(cfg.HeartbeatURL)
	cfg.InventoryURL = strings.TrimSpace(cfg.InventoryURL)
	cfg.CommandURL = strings.TrimSpace(cfg.CommandURL)
	cfg.CommandResultURL = strings.TrimSpace(cfg.CommandResultURL)
	cfg.RuntimeLogURL = strings.TrimSpace(cfg.RuntimeLogURL)
	cfg.AgentToken = strings.TrimSpace(cfg.AgentToken)
	cfg.RuntimeAgentID = strings.TrimSpace(cfg.RuntimeAgentID)
	cfg.SourceEpoch = strings.TrimSpace(cfg.SourceEpoch)
	if err := validateEndpointURL(cfg.HeartbeatURL); err != nil {
		return nil, fmt.Errorf("heartbeat URL: %w", err)
	}
	if err := validateEndpointURL(cfg.InventoryURL); err != nil {
		return nil, fmt.Errorf("inventory URL: %w", err)
	}
	if cfg.CommandURL != "" || cfg.CommandResultURL != "" {
		if err := validateEndpointURL(cfg.CommandURL); err != nil {
			return nil, fmt.Errorf("command URL: %w", err)
		}
		if err := validateEndpointURL(cfg.CommandResultURL); err != nil {
			return nil, fmt.Errorf("command result URL: %w", err)
		}
		if cfg.CommandExecutor == nil {
			return nil, errors.New("typed command executor is required when HTTPS control is configured")
		}
		if cfg.RuntimeLogURL == "" {
			cfg.RuntimeLogURL = strings.TrimSuffix(cfg.CommandResultURL, "/commands/result") + "/runtime/logs"
		}
		if err := validateEndpointURL(cfg.RuntimeLogURL); err != nil {
			return nil, fmt.Errorf("runtime log URL: %w", err)
		}
	}
	if cfg.AgentToken == "" {
		return nil, errors.New("runtime agent token is required")
	}
	if cfg.RuntimeAgentID == "" {
		return nil, errors.New("runtime agent id is required")
	}
	if cfg.SourceEpoch == "" {
		var epochErr error
		cfg.SourceEpoch, epochErr = newGuardSourceEpoch()
		if epochErr != nil {
			return nil, fmt.Errorf("create Guard source epoch: %w", epochErr)
		}
	}
	if cfg.Collector == nil {
		return nil, errors.New("inventory collector is required")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}
	if cfg.RetryAttempts <= 0 {
		cfg.RetryAttempts = defaultRetryAttempts
	}
	if cfg.RetryAttempts > 5 {
		cfg.RetryAttempts = 5
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: cfg.RequestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Client{
		cfg: cfg, httpClient: client, log: logger.With("component", "http-guard"),
		sourceEpoch: cfg.SourceEpoch, workerGate: make(chan struct{}, 1), commandGate: make(chan struct{}, 1), inventoryWake: make(chan struct{}, 1),
	}, nil
}

// Run publishes an initial observation immediately and then continues until
// cancellation. Transport failures use capped jittered backoff; each HTTP call
// also has a small bounded retry budget.
func (c *Client) Run(ctx context.Context) error {
	if c.cfg.WorkerExecutor != nil {
		go c.runWorkerLoop(ctx)
	}
	if c.cfg.CommandURL != "" {
		go c.runControlLoop(ctx)
	}
	backoff := newRetryBackoff(time.Second, 30*time.Second)
	for {
		// This cycle satisfies every wake queued before collection starts,
		// including a request received during a failed cycle's backoff.
		select {
		case <-c.inventoryWake:
		default:
		}
		c.progress()
		err := c.sendCycle(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrTenantRebindReady) {
			c.log.Warn("guard_tenant_rebind_ready", "runtime_agent_id", c.cfg.RuntimeAgentID)
			return err
		}
		c.progress()
		delay := c.cfg.Interval
		if errors.Is(err, errInventoryDeferred) {
			// A deferred snapshot gets another regular cycle, never an
			// immediate wake or the shorter transport retry delay.
			backoff.Reset()
		} else if err != nil {
			// A pause the control plane asked for is honoured, never shortened.
			delay = max(backoff.Next(), retryAfterOf(err))
			c.log.Warn("guard_publish_failed", "error", err.Error(), "retry_in", delay.String())
		} else {
			backoff.Reset()
			c.log.Debug("guard_publish_succeeded", "runtime_agent_id", c.cfg.RuntimeAgentID)
		}
		if err := c.waitWithProgress(ctx, delay, err == nil); err != nil {
			return nil
		}
	}
}

func (c *Client) progress() {
	if c.cfg.OnProgress != nil {
		c.cfg.OnProgress()
	}
}

// waitWithProgress waits for delay and reports progress while it does.
func (c *Client) waitWithProgress(ctx context.Context, delay time.Duration, allowInventoryWake bool) error {
	const tick = 10 * time.Second
	var wake <-chan struct{}
	if allowInventoryWake {
		wake = c.inventoryWake
	}
	for delay > 0 {
		step := min(delay, tick)
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-wake:
			timer.Stop()
			c.progress()
			return nil
		case <-timer.C:
		}
		delay -= step
		c.progress()
	}
	return ctx.Err()
}

func newGuardSourceEpoch() (string, error) {
	var raw [16]byte
	if _, err := cryptorand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

type retryBackoff struct {
	base    time.Duration
	cap     time.Duration
	attempt uint
	rng     *rand.Rand
}

func newRetryBackoff(base, cap time.Duration) *retryBackoff {
	// #nosec G404 -- jitter prevents synchronized reconnects; it is not used for credentials.
	return &retryBackoff{base: base, cap: cap, rng: rand.New(rand.NewSource(time.Now().UnixNano()))}
}

func (b *retryBackoff) Next() time.Duration {
	ceiling := b.base * time.Duration(1<<min(b.attempt, 10))
	if ceiling > b.cap || ceiling <= 0 {
		ceiling = b.cap
	}
	b.attempt++
	if ceiling <= 100*time.Millisecond {
		return ceiling
	}
	return 100*time.Millisecond + time.Duration(b.rng.Int63n(int64(ceiling-100*time.Millisecond)+1))
}

func (b *retryBackoff) Reset() { b.attempt = 0 }

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
