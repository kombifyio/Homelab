package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Switching a home that runs between "only at home" and its own kombify.me
// address. StackKits owns the change: the Guard runs `stackkit user owner
// migrate-domain` with one of three fixed argv in the home's workspace. A
// caller names the step and nothing else; what the home is called comes from
// its own registration.
const (
	// HomeReachCapability marks a Guard that runs as root and whose StackKits
	// release changes the address of a home that keeps its sign-in address.
	HomeReachCapability = "stackkit.home-reach.v1"
	// MinHomeReachRelease is the first release that does.
	MinHomeReachRelease = "v0.70.9"
	// HomeReachSchema names the document of every answer.
	HomeReachSchema = "homelab.home-reach/v1"

	homeReachCommandName = "stackkit user owner migrate-domain"
	homeReachLocalZone   = "lab.home"
)

// The steps.
const (
	// HomeReachCheck reads the home's setup and changes nothing.
	HomeReachCheck = "check"
	// HomeReachAway gives the home its kombify.me address.
	HomeReachAway = "away"
	// HomeReachHome makes it home-only again.
	HomeReachHome = "home"
	// HomeReachAbort gives up a change that is not finished.
	HomeReachAbort = "abort"
)

// How a step ended.
const (
	// HomeReachStateRead: the answer to check.
	HomeReachStateRead = "read"
	// HomeReachStateDone: the home runs at the address that was asked for.
	HomeReachStateDone = "done"
	// HomeReachStateNotChanged: the home is as it was before the step.
	HomeReachStateNotChanged = "not_changed"
	// HomeReachStateUnfinished: the change is open. The same step finishes it
	// and abort takes it back; the home may not answer until then.
	HomeReachStateUnfinished = "unfinished"
	// HomeReachStateWayInMissing: the home runs at its kombify.me address, but
	// nothing leads to it from outside yet. The same step opens it.
	HomeReachStateWayInMissing = "way_in_missing"
	// HomeReachStateNothingOpen: there is no change abort could take back.
	HomeReachStateNothingOpen = "nothing_open"
)

// Why a step did not get further, besides the reasons of kombify Me
// (HomeAddressReason). The text of the CLI is not part of the answer.
const (
	HomeReachReasonSignInDown   = "home_not_running"
	HomeReachReasonOtherServer  = "has_other_server"
	HomeReachReasonOlderSignIn  = "older_sign_in"
	HomeReachReasonFullLocal    = "full_local"
	HomeReachReasonNotPossible  = "setup_not_possible"
	HomeReachReasonTooLong      = "took_too_long"
	HomeReachReasonChangeFailed = "change_failed"
	// HomeReachReasonServerBusy: the server's own work held the lock the step
	// needs. The same step goes on when that is done.
	HomeReachReasonServerBusy = "server_busy"
	// HomeReachReasonLocalBackup: a local backup snapshot held the lifecycle
	// lock the step needs. The same step goes on when the backup finishes.
	HomeReachReasonLocalBackup = "local_backup_running"
)

var homeReachReasons = map[string]bool{
	HomeReachReasonSignInDown: true, HomeReachReasonOtherServer: true, HomeReachReasonOlderSignIn: true,
	HomeReachReasonFullLocal: true, HomeReachReasonNotPossible: true, HomeReachReasonTooLong: true,
	HomeReachReasonChangeFailed: true, HomeReachReasonServerBusy: true, HomeReachReasonLocalBackup: true,
}

// HomeReachWaysInReason reports a reason that comes from kombify Me, which only
// the way in from outside needs once a home runs at its address.
func HomeReachWaysInReason(reason string) bool { return homeAddressReasons[reason] }

// ValidHomeReachReason reports a reason an answer may carry.
func ValidHomeReachReason(reason string) bool {
	return homeReachReasons[reason] || homeAddressReasons[reason]
}

// HomeReach is the answer to every step. The home's setup travels beside it
// (CommittedBaselineSpec).
type HomeReach struct {
	APIVersion string `json:"apiVersion"`
	Step       string `json:"step"`
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
}

// IsHomeReachOperation reports the change between "only at home" and the
// home's own kombify.me address.
func IsHomeReachOperation(operation agentpb.StackKitOperation) bool {
	return operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE
}

func validateHomeReachCommand(command *agentpb.StackKitCommand) error {
	switch command.HomeReach {
	case HomeReachCheck, HomeReachAway, HomeReachHome, HomeReachAbort:
	default:
		return fmt.Errorf("StackKit home reach change requires check, away, home or abort")
	}
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit home reach change requires Owner approval")
	}
	if strings.TrimSpace(command.StackkitInstanceId) == "" {
		return fmt.Errorf("StackKit home reach change requires stackkit_instance_id")
	}
	if len(command.CandidateSpecJson) != 0 || len(command.InventoryJson) != 0 || len(command.AdvancedCapability) != 0 ||
		strings.TrimSpace(command.Domain) != "" || strings.TrimSpace(command.ServiceKey) != "" || strings.TrimSpace(command.ExpectedPlanHash) != "" ||
		strings.TrimSpace(command.TargetRelease) != "" || command.RilExecutionProof != nil || command.DryRun || command.Offline {
		return fmt.Errorf("StackKit home reach change takes no other inputs")
	}
	return nil
}

// HomeReachArgs renders the fixed argv of one validated step. check has none:
// the Guard reads the setup itself.
func HomeReachArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if err := validateHomeReachCommand(command); err != nil {
		return nil, err
	}
	switch command.HomeReach {
	case HomeReachAway:
		return []string{"user", "owner", "migrate-domain", "--to", "kombify.me", "--owner-approve", "--quiesce-runtime", "--json"}, nil
	case HomeReachHome:
		return []string{"user", "owner", "migrate-domain", "--to", homeReachLocalZone, "--owner-approve", "--quiesce-runtime", "--json"}, nil
	case HomeReachAbort:
		return []string{"user", "owner", "migrate-domain", "--abort", "--owner-approve", "--json"}, nil
	default:
		return nil, nil
	}
}

// HomeReachDomain reports whether domain is the address of a home after step.
func HomeReachDomain(step, domain string) bool {
	if step == HomeReachAway {
		return ValidHomeAddressDomain(domain)
	}
	return step == HomeReachHome && domain == homeReachLocalZone
}

// HomeReachFailure names the closed state and reason of a step that failed.
// message is what the CLI said, domain what the home's setup names now. Only a
// setup that names another address than the one asked for, with no open change,
// counts as unchanged.
func HomeReachFailure(step, message, domain string) (state, reason string) {
	text := strings.ToLower(message)
	says := func(parts ...string) bool {
		for _, part := range parts {
			if strings.Contains(text, part) {
				return true
			}
		}
		return false
	}
	switch {
	case step == HomeReachAbort && says("no change of the address is open", "no change of the sign-in domain is open", "is finished; to change the address back"):
		return HomeReachStateNothingOpen, ""
	case says("only the way in from outside is missing"):
		state = HomeReachStateWayInMissing
	case step == HomeReachAbort, HomeReachDomain(step, domain),
		says("the change stays open", "is not finished", "not rolled out", "resume domain migration", "prepared domain migration"):
		state = HomeReachStateUnfinished
	default:
		state = HomeReachStateNotChanged
	}
	switch {
	case says("local backup is running"):
		reason = HomeReachReasonLocalBackup
	case says("output lock busy"):
		reason = HomeReachReasonServerBusy
	case says("pocket id does not run", "pocket id does not answer", "pocket id answers, but no container"):
		reason = HomeReachReasonSignInDown
	case says("has another server", "belongs to a homelab on another server"):
		reason = HomeReachReasonOtherServer
	case says("so its passkeys would not work at", "name the whole address of this homelab"):
		reason = HomeReachReasonOlderSignIn
	case says("is set up as full-local"):
		reason = HomeReachReasonFullLocal
	case says("cannot run at"):
		reason = HomeReachReasonNotPossible
	case says("stackkits command timed out"):
		reason = HomeReachReasonTooLong
	case says("kombify me"):
		if reason = HomeAddressReason(message); reason == "" {
			// The address waits for a mail nobody confirmed.
			reason = HomeAddressReasonExpired
		} else if reason == HomeAddressReasonRefused {
			reason = HomeReachReasonChangeFailed
		}
	default:
		reason = HomeReachReasonChangeFailed
	}
	return state, reason
}

// HomeReachWayInStaysClosed reports what the CLI says when it gave a change up
// and could not open the way in from outside as it was.
func HomeReachWayInStaysClosed(message string) bool {
	text := strings.ToLower(message)
	return strings.Contains(text, "the way in from outside stays closed") || strings.Contains(text, "so the way in stays closed") ||
		strings.Contains(text, "led into this homelab, and the change disconnected it")
}

// ParseHomeReach reads the closed answer of one step and refuses anything a
// server could add to it.
func ParseHomeReach(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (HomeReach, error) {
	if command == nil || result == nil || !IsHomeReachOperation(command.Operation) {
		return HomeReach{}, fmt.Errorf("a StackKit home reach answer is required")
	}
	if !result.Success {
		return HomeReach{}, fmt.Errorf("the home reach step did not run: %.300s", strings.TrimSpace(result.Stderr))
	}
	var envelope struct {
		SchemaVersion string    `json:"schemaVersion"`
		Command       string    `json:"command"`
		Status        string    `json:"status"`
		Data          HomeReach `json:"data"`
	}
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil ||
		envelope.SchemaVersion != CommandResultVersion || envelope.Command != homeReachCommandName || envelope.Status != commandResultStatusSuccess ||
		envelope.Data.Step != command.HomeReach {
		return HomeReach{}, fmt.Errorf("StackKit home reach answer is invalid")
	}
	return envelope.Data, envelope.Data.validate()
}

func (a HomeReach) validate() error {
	known := false
	switch a.State {
	case HomeReachStateRead:
		known = a.Step == HomeReachCheck && a.Reason == ""
	case HomeReachStateDone:
		known = a.Step != HomeReachCheck && a.Reason == ""
	case HomeReachStateNothingOpen:
		known = a.Step == HomeReachAbort && a.Reason == ""
	case HomeReachStateNotChanged:
		known = (a.Step == HomeReachAway || a.Step == HomeReachHome) && ValidHomeReachReason(a.Reason)
	case HomeReachStateUnfinished, HomeReachStateWayInMissing:
		known = a.Step != HomeReachCheck && ValidHomeReachReason(a.Reason)
	}
	if a.APIVersion != HomeReachSchema || !known {
		return fmt.Errorf("StackKit home reach answer is not a %s document", HomeReachSchema)
	}
	return nil
}

// HomeReachEnvelope is the command result the Guard answers with.
func HomeReachEnvelope(answer HomeReach) ([]byte, error) {
	answer.APIVersion = HomeReachSchema
	if err := answer.validate(); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"schemaVersion": CommandResultVersion, "command": homeReachCommandName,
		"status": commandResultStatusSuccess, "data": answer,
	})
}
