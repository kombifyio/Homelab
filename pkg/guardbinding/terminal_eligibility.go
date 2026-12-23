package guardbinding

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
)

// Terminal eligibility reasons: the closed vocabulary of the container rule
// (design section 6), shared by the executor, the inventory fact (design
// 9.5) and the control plane.
const (
	TerminalReasonNotFound       = "not_found"
	TerminalReasonAmbiguous      = "ambiguous"
	TerminalReasonNotRunning     = "not_running"
	TerminalReasonPlatform       = "platform"
	TerminalReasonNotManaged     = "not_managed"
	TerminalReasonOneShot        = "one_shot"
	TerminalReasonHostEquivalent = "host_equivalent"
)

// MaxTerminalEligibility bounds how many running containers one inventory
// fact reports. The executor answers probe_truncated above it instead of a
// partial list.
const MaxTerminalEligibility = 200

// TerminalEligibility is one running container in the answer of the
// executor's probe.docker kind terminal and in the daemon's inventory: its
// full ID, its name, and whether the terminal rule admits it, with the
// closed reason when it does not. Nothing else about the container is
// reported.
type TerminalEligibility struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason,omitempty"`
}

var terminalContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// terminalInventoryReasons are the reasons a running container can carry in
// the inventory. Resolution reasons (not_found, ambiguous) only exist at open.
var terminalInventoryReasons = map[string]bool{
	TerminalReasonNotRunning: true, TerminalReasonPlatform: true, TerminalReasonNotManaged: true,
	TerminalReasonOneShot: true, TerminalReasonHostEquivalent: true,
}

// Valid reports a well-formed entry: a full 64-hex ID, a Docker container
// name, and either eligible without a reason or refused with an inventory
// reason.
func (e TerminalEligibility) Valid() bool {
	if !terminalContainerID.MatchString(e.ID) || !ValidTerminalContainerName(e.Name) {
		return false
	}
	if e.Eligible {
		return e.Reason == ""
	}
	return terminalInventoryReasons[e.Reason]
}

// DecodeTerminalEligibility strictly decodes an inventory fact: a JSON array
// of at most MaxTerminalEligibility valid entries with no unknown field, no
// trailing data and no container named twice. Any defect rejects the whole
// fact, so a partial or malformed answer never stands for the host.
func DecodeTerminalEligibility(raw []byte) ([]TerminalEligibility, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []TerminalEligibility
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("terminal eligibility: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("terminal eligibility: trailing data")
	}
	if entries == nil {
		return nil, errors.New("terminal eligibility: not an array")
	}
	if err := ValidateTerminalEligibility(entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// ValidateTerminalEligibility checks a decoded inventory fact with the rules
// of DecodeTerminalEligibility.
func ValidateTerminalEligibility(entries []TerminalEligibility) error {
	if len(entries) > MaxTerminalEligibility {
		return fmt.Errorf("terminal eligibility: more than %d containers", MaxTerminalEligibility)
	}
	seenID := make(map[string]bool, len(entries))
	seenName := make(map[string]bool, len(entries))
	for i, entry := range entries {
		if !entry.Valid() {
			return fmt.Errorf("terminal eligibility: entry %d is malformed", i)
		}
		if seenID[entry.ID] || seenName[entry.Name] {
			return fmt.Errorf("terminal eligibility: entry %d repeats a container", i)
		}
		seenID[entry.ID], seenName[entry.Name] = true, true
	}
	return nil
}
