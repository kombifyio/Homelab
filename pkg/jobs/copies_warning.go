package jobs

import (
	"strings"
	"time"
)

const (
	// CopiesWarningVersionHomeAssistantV1 identifies the advance warning shown
	// in Homelab before ending a home about retained Home Assistant copies held
	// by kombify (D-2026-12-29-03, ADR-041).
	CopiesWarningVersionHomeAssistantV1 = "home-assistant-copies-v1"

	// CopiesWarningVersionPayloadField records the versioned notice the owner
	// personally acknowledged before requesting deletion.
	CopiesWarningVersionPayloadField = "copies_warning_version"

	// CopiesWarnedAtPayloadField records the server-minted UTC timestamp
	// (time.RFC3339Nano) when the owner's personal acknowledgement was admitted
	// on the destroy request.
	CopiesWarnedAtPayloadField = "copies_warned_at"
)

// CopiesWarning is the server-admitted personal acknowledgement of the advance
// Home Assistant copies warning bound to one destroy job.
type CopiesWarning struct {
	Version  string
	WarnedAt time.Time
}

// ValidCopiesWarningVersion reports whether version names a recognized advance
// Home Assistant copies warning notice.
func ValidCopiesWarningVersion(version string) bool {
	return version == CopiesWarningVersionHomeAssistantV1
}

// CopiesWarningFromPayload extracts a validated advance warning pair from a
// persisted destroy job payload. Both fields must be present and valid:
// version must be known and warned_at must be a canonical UTC RFC3339Nano
// timestamp.
func CopiesWarningFromPayload(payload map[string]any) (CopiesWarning, bool) {
	if len(payload) == 0 {
		return CopiesWarning{}, false
	}
	version, ok := payload[CopiesWarningVersionPayloadField].(string)
	if !ok || !ValidCopiesWarningVersion(version) {
		return CopiesWarning{}, false
	}
	rawAt, ok := payload[CopiesWarnedAtPayloadField].(string)
	if !ok || !strings.HasSuffix(rawAt, "Z") {
		return CopiesWarning{}, false
	}
	warnedAt, err := time.Parse(time.RFC3339Nano, rawAt)
	if err != nil || warnedAt.IsZero() {
		return CopiesWarning{}, false
	}
	if warnedAt.UTC().Format(time.RFC3339Nano) != rawAt {
		return CopiesWarning{}, false
	}
	return CopiesWarning{
		Version:  version,
		WarnedAt: warnedAt.UTC(),
	}, true
}
