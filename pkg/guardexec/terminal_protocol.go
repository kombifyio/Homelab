package guardexec

import (
	"encoding/json"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// OpTerminalContainerSession opens one container terminal session. Only the
// terminal executor (guard-executor terminal-serve, on its own socket) serves
// it; the ordinary executor refuses it as an unknown operation. After the
// request line the same connection carries the session's records in both
// directions until the session ends.
const OpTerminalContainerSession = guardbinding.TerminalSessionOperation

// Denial codes of the terminal operation, beside the shared ones.
const (
	CodeTerminalOff          = "terminal_off"
	CodeContainerNotEligible = "container_not_eligible"
	CodeEngineUnsupported    = "engine_unsupported"
	CodeShellUnavailable     = "shell_unavailable"
	CodeTerminalBusy         = "terminal_busy"
)

// TerminalSessionParams is the request of a terminal session: the exact intent
// JSON the binding's payload digest names, and the binding.
type TerminalSessionParams struct {
	Intent  json.RawMessage      `json:"intent"`
	Binding guardbinding.Binding `json:"binding"`
}

// Records the daemon sends after the request line. Each is one JSON line of at
// most MaxTerminalRecordBytes.
const (
	TerminalRecordInput  = "in"
	TerminalRecordResize = "resize"
	TerminalRecordCredit = "credit"
	TerminalRecordClose  = "close"
)

// TerminalRecord is one daemon-to-executor record.
type TerminalRecord struct {
	Type string `json:"t"`
	// Data is the payload of an "in" record; JSON encodes it as base64.
	Data []byte `json:"d,omitempty"`
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
	N    int    `json:"n,omitempty"`
}

// Frames the terminal executor sends besides error and result.
const (
	FrameOpened = "opened"
	FrameOut    = "out"
)

// Bounds of the session channel.
const (
	MaxTerminalRecordBytes = 64 << 10
	MaxTerminalInputChunk  = 16 << 10
	MaxTerminalOutputChunk = 16 << 10
	MaxTerminalCreditGrant = 256 << 10
)

// TerminalOpened is the payload of the opened frame.
type TerminalOpened struct {
	ContainerID string `json:"container_id"`
}

// Session end reasons, a closed vocabulary shared with the relay.
const (
	EndClientClosed      = "client_closed"
	EndIdleLimit         = "idle_limit"
	EndHardLimit         = "hard_limit"
	EndProcessExited     = "process_exited"
	EndEngineEnded       = "engine_ended"
	EndDaemonGone        = "daemon_gone"
	EndTerminalOff       = "terminal_off"
	EndInputOverrun      = "input_overrun"
	EndInputStalled      = "input_stalled"
	EndProtocolViolation = "protocol_violation"
	EndFailed            = "failed"
)

// Cleanup outcomes of the kill sequence.
const (
	CleanupComplete   = "complete"
	CleanupIncomplete = "incomplete"
)

// TerminalSessionResult is the payload of the result frame, sent exactly once
// as the last frame of a session that opened.
type TerminalSessionResult struct {
	Reason    string `json:"reason"`
	DurationS int64  `json:"duration_s"`
	BytesIn   int64  `json:"bytes_in"`
	BytesOut  int64  `json:"bytes_out"`
	Cleanup   string `json:"cleanup"`
}
