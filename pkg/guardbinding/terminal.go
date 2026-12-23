package guardbinding

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// TerminalSessionOperation is the operation a signed binding names to open one
// container terminal session through the privileged terminal executor. The
// executor operation carries the same name, as stackkit.runtime.install does.
const TerminalSessionOperation = "terminal.container.session"

// TerminalIntentSchema identifies the open intent the binding's payload digest
// covers.
const TerminalIntentSchema = "kombify.guard-terminal-intent/v1"

// Bounds of a terminal authority. The control plane issues a short window; the
// host refuses anything longer than TerminalMaxOpenWindow even when it is
// signed, so a pre-minted authority cannot be stockpiled.
const (
	TerminalIssueWindow   = 120 * time.Second
	TerminalMaxOpenWindow = 5 * time.Minute
	TerminalClockSkew     = 60 * time.Second
	TerminalMaxSession    = 60 * time.Minute
)

// Window size bounds. Sizes outside them are clamped, never refused.
const (
	TerminalMinCols = 20
	TerminalMaxCols = 400
	TerminalMinRows = 5
	TerminalMaxRows = 200
)

// TerminalIntent is the open intent of one container terminal session. Its
// canonical digest is the binding's payload digest. It names a container by
// name only; the host resolves the name itself.
type TerminalIntent struct {
	Schema    string    `json:"schema"`
	SessionID string    `json:"session_id"`
	ServerID  string    `json:"server_id"`
	WorkerID  string    `json:"worker_id"`
	Container string    `json:"container"`
	Cols      int       `json:"cols"`
	Rows      int       `json:"rows"`
	IssuedAt  time.Time `json:"issued_at"`
	NotAfter  time.Time `json:"not_after"`
	AuditRef  string    `json:"audit_ref"`
}

var (
	terminalSessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// terminalContainerName is Docker's container name grammar. It never
	// starts with a dash, so it cannot be read as a flag, and it never names
	// an ID prefix on its own: the host resolves it by exact name.
	terminalContainerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	terminalAuditRef      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

// TerminalCommandID is the binding command ID of a session.
func TerminalCommandID(sessionID string) string { return "terminal-" + sessionID }

// DecodeTerminalIntent strictly decodes one intent and checks its shape: the
// schema, the session ID, the two labels, the container name grammar and the
// audit reference. It does not judge time; the executor does, against its own
// clock.
func DecodeTerminalIntent(raw []byte) (TerminalIntent, error) {
	var intent TerminalIntent
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil {
		return TerminalIntent{}, fmt.Errorf("terminal intent: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return TerminalIntent{}, errors.New("terminal intent has trailing data")
	}
	switch {
	case intent.Schema != TerminalIntentSchema:
		return TerminalIntent{}, fmt.Errorf("terminal intent schema %q is not %s", intent.Schema, TerminalIntentSchema)
	case !terminalSessionID.MatchString(intent.SessionID):
		return TerminalIntent{}, errors.New("terminal intent session_id is not a lower-case UUID")
	case !(GuardIdentity{ServerID: intent.ServerID, WorkerID: intent.WorkerID}).Valid():
		return TerminalIntent{}, errors.New("terminal intent server_id or worker_id is not a Guard label")
	case !terminalContainerName.MatchString(intent.Container):
		return TerminalIntent{}, errors.New("terminal intent container is not a Docker container name")
	case intent.AuditRef != "" && !terminalAuditRef.MatchString(intent.AuditRef):
		return TerminalIntent{}, errors.New("terminal intent audit_ref is not a plain reference")
	case intent.IssuedAt.IsZero() || intent.NotAfter.IsZero():
		return TerminalIntent{}, errors.New("terminal intent needs issued_at and not_after")
	}
	return intent, nil
}

// ClampTerminalSize bounds a window size; zero or out-of-range values take the
// nearest bound.
func ClampTerminalSize(cols, rows int) (int, int) {
	return clampInt(cols, TerminalMinCols, TerminalMaxCols), clampInt(rows, TerminalMinRows, TerminalMaxRows)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ValidTerminalContainerName reports Docker's container name grammar.
func ValidTerminalContainerName(name string) bool {
	return terminalContainerName.MatchString(strings.TrimSpace(name)) && name == strings.TrimSpace(name)
}
