// Package terminalrelay defines the Guard terminal relay protocol (v2) and the
// control plane's session hub. Local, BYO, and NAT servers connect outbound
// over HTTPS/WSS to the Homelab control plane, so a browser terminal needs no
// inbound SSH port. The control plane signs each open; the Guard's privileged
// terminal executor verifies it and runs the session inside the container
// (docs/APPLICATION-TERMINAL-GUARD-EXECUTOR.md).
package terminalrelay

import (
	"encoding/json"
	"time"

	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// Capability is advertised by Guards whose terminal executor can open a
	// container terminal session (design 8.2). The never-advertised v1
	// capability is not accepted.
	// The Guard reports it with its StackKit capabilities, which the control
	// plane stores on the worker (stackkit_capabilities).
	Capability = stackkitcommand.GuardTerminalCapability

	// Wire frame types exchanged between the Homelab control plane and Guard.
	FrameOpen   = "open"
	FrameOpened = "opened"
	FrameInput  = "input"
	FrameOutput = "output"
	FrameResize = "resize"
	FrameCredit = "credit"
	FrameClose  = "close"
	FrameClosed = "closed"
	FrameError  = "error"

	// MaxFrameBytes bounds one relay frame in either direction; a larger
	// frame closes the relay.
	MaxFrameBytes = 64 << 10
	// MaxChunkBytes bounds the decoded payload of one input or output frame.
	MaxChunkBytes = 16 << 10
	// MaxSessionsPerAgent is the host's session cap (the terminal socket's
	// MaxConnections).
	MaxSessionsPerAgent = 2
	MaxSessionLifetime  = guardbinding.TerminalMaxSession
	OpenSessionTimeout  = 15 * time.Second
	// CreditWindow is the most output credit outstanding per session, in
	// decoded output bytes; the control plane grants it with the open.
	CreditWindow = 256 << 10

	DefaultCols = 120
	DefaultRows = 40
	MinCols     = guardbinding.TerminalMinCols
	MaxCols     = guardbinding.TerminalMaxCols
	MinRows     = guardbinding.TerminalMinRows
	MaxRows     = guardbinding.TerminalMaxRows
)

// Closed end reasons of a relayed session (design 5.4). Host denial codes
// travel as the reason of an error frame.
const (
	EndClientClosed      = "client_closed"
	EndIdleLimit         = "idle_limit"
	EndHardLimit         = "hard_limit"
	EndProcessExited     = "process_exited"
	EndEngineEnded       = "engine_ended"
	EndTurnedOff         = "turned_off"
	EndIdentityRevoked   = "identity_revoked"
	EndControlPlaneGone  = "control_plane_gone"
	EndGuardDisconnected = "guard_disconnected"
	EndDaemonGone        = "daemon_gone"
	EndExecutorEnded     = "executor_ended"
	EndTerminalOff       = "terminal_off"
	EndInputOverrun      = "input_overrun"
	EndInputStalled      = "input_stalled"
	EndOutputStalled     = "output_stalled"
	EndProtocolViolation = "protocol_violation"
	EndTerminalBusy      = "terminal_busy"
)

// ClampSize constrains terminal dimensions to the executor's bounds.
func ClampSize(cols, rows int) (int, int) {
	return guardbinding.ClampTerminalSize(cols, rows)
}

// Frame is one multiplexed terminal relay message carried over the
// authenticated Guard WebSocket. Input and output payloads use base64
// (`data_b64`) so arbitrary binary or split UTF-8 sequences survive JSON
// framing. An open carries the signed intent, its binding and the initial
// output credit; a credit frame grants more; a closed frame reports whether
// the host cleaned up.
type Frame struct {
	Type      string                `json:"type"`
	SessionID string                `json:"session_id,omitempty"`
	Intent    json.RawMessage       `json:"intent,omitempty"`
	Binding   *guardbinding.Binding `json:"binding,omitempty"`
	Credit    int                   `json:"n,omitempty"`
	DataB64   string                `json:"data_b64,omitempty"`
	Cols      int                   `json:"cols,omitempty"`
	Rows      int                   `json:"rows,omitempty"`
	Reason    string                `json:"reason,omitempty"`
	Cleanup   string                `json:"cleanup,omitempty"`
}
