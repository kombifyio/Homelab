package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/agent/hostidentity"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/guardlayout"
)

// guardTerminalRelayCheck is how often the daemon re-reads whether the
// executor can open container terminal sessions; the executor's capability
// answer is cached for the same minute.
const guardTerminalRelayCheck = time.Minute

func guardTerminalSocket() string {
	return envDefault("HOMELAB_GUARD_TERMINAL_SOCKET", guardlayout.TerminalSocketPath)
}

// startGuardTerminalRelay runs the outbound terminal relay while the
// privileged executor advertises guardexec.terminal.container.v1, so local,
// BYO and NAT servers serve container terminals without an inbound port. The
// daemon carries each session's bytes to the terminal executor socket; it
// never execs anything. capable reports whether the relay runs, which the
// daemon advertises as guard.terminal.v2.
func startGuardTerminalRelay(
	ctx context.Context,
	enrollment agentEnrollment,
	identity guardIdentityRuntime,
	manager *hostidentity.Manager,
	execution guardExecution,
	capable *atomic.Bool,
	log *slog.Logger,
) {
	if execution.remote == nil {
		return
	}
	relayURL := derivedAgentControlURL(enrollment.HeartbeatURL, "terminal/relay")
	if strings.TrimSpace(relayURL) == "" {
		return
	}
	var authorize func(context.Context, string, string, bool) (http.Header, error)
	if identity.client != nil {
		authorize = identity.client.AuthorizeHeaders
	}
	socket := guardTerminalSocket()
	relay, err := agentpkg.NewTerminalRelay(agentpkg.TerminalRelayConfig{
		RelayURL:         relayURL,
		AgentToken:       enrollment.AgentToken,
		AuthorizeHeaders: authorize,
		AuthorityRevoked: func() bool { return guardIdentityRevoked(manager) },
		HTTPClient:       &http.Client{Timeout: 30 * time.Second},
		OpenStream: func(ctx context.Context, intent json.RawMessage, binding guardbinding.Binding) (agentpkg.TerminalStream, error) {
			return guardexec.OpenTerminalStream(ctx, socket, intent, binding)
		},
		Logger: log,
	})
	if err != nil {
		log.Warn("guard_terminal_relay_unavailable", "error", err.Error())
		return
	}
	go func() {
		var (
			cancel context.CancelFunc
			done   chan struct{}
		)
		stop := func() {
			capable.Store(false)
			if cancel != nil {
				cancel()
				<-done
				cancel, done = nil, nil
			}
		}
		check := func() {
			if done != nil {
				select {
				case <-done:
					// The relay ended on its own (identity revoked).
					capable.Store(false)
					cancel, done = nil, nil
					return
				default:
				}
			}
			available := execution.remote.TerminalContainerAvailable() && !guardIdentityRevoked(manager)
			switch {
			case available && cancel == nil:
				relayCtx, relayCancel := context.WithCancel(ctx) // #nosec G118 -- kept in cancel and called by stop().
				cancel, done = relayCancel, make(chan struct{})
				capable.Store(true)
				go func(done chan struct{}) {
					defer close(done)
					if runErr := relay.Run(relayCtx); runErr != nil && relayCtx.Err() == nil {
						log.Warn("guard_terminal_relay_stopped", "error", runErr.Error())
					}
				}(done)
			case !available && cancel != nil:
				stop()
			}
		}
		ticker := time.NewTicker(guardTerminalRelayCheck)
		defer ticker.Stop()
		for {
			check()
			select {
			case <-ctx.Done():
				stop()
				return
			case <-ticker.C:
			}
		}
	}()
}
