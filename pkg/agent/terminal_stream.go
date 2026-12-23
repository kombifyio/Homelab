package agent

import (
	"context"
	"encoding/json"

	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// Terminal executor events, as the daemon reads them from one session's
// stream on the terminal executor socket.
const (
	TerminalEventOpened = "opened"
	TerminalEventOut    = "out"
	TerminalEventError  = "error"
	TerminalEventResult = "result"
)

// TerminalEvent is one frame of the terminal executor: opened, a chunk of
// output, a refusal before anything started (Code), or the session's result
// (Reason and Cleanup), which is always last.
type TerminalEvent struct {
	Type    string
	Data    []byte
	Code    string
	Reason  string
	Cleanup string
}

// TerminalStream is one container terminal session on the privileged terminal
// executor's socket. The daemon carries its bytes; it never execs anything.
type TerminalStream interface {
	ReadEvent() (TerminalEvent, error)
	SendInput(data []byte) error
	SendResize(cols, rows int) error
	SendCredit(n int) error
	SendClose() error
	Close() error
}

// TerminalStreamOpener connects one session to the terminal executor with the
// signed intent and binding the control plane sent.
type TerminalStreamOpener func(ctx context.Context, intent json.RawMessage, binding guardbinding.Binding) (TerminalStream, error)
