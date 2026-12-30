package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// The home's own kombify.me address, for a homelab without a kombify account.
// StackKits owns the registration: the Guard runs `stackkit reach` with a fixed
// argv in the node's own workspace. A caller names the Owner's e-mail address
// and a DNS label, both strictly validated, and nothing else. The registration
// key stays on that server and is in no answer.
const (
	// HomeAddressCapability marks a Guard that runs as root and can register
	// and open a kombify.me address with its pinned StackKits release.
	HomeAddressCapability = "stackkit.home-address.v1"
	// HomeAddressAppHostsCapability marks a Guard that can prove the sign-in of
	// a home whose phone apps have server addresses of their own. An earlier
	// Guard takes such a home for unsafe and closes it, so a home of
	// MinHomeAddressAppHostsRelease or newer is opened only by this one.
	HomeAddressAppHostsCapability = "stackkit.home-address.app-hosts.v1"
	// MinHomeAddressAppHostsRelease is the first release with such addresses.
	MinHomeAddressAppHostsRelease = "v0.70.19"
	// HomeAddressSchema names the document of every answer.
	HomeAddressSchema = "homelab.home-address/v1"

	homeAddressCommandName = "stackkit reach"
	homeAddressZone        = ".kombify.me"
)

// What is known about the address.
const (
	// HomeAddressNone: this home has no address and none was asked for.
	HomeAddressNone = "none"
	// HomeAddressWaiting: the confirmation mail is out and not confirmed.
	HomeAddressWaiting = "waiting"
	// HomeAddressConfirmed: the address belongs to this home. Nothing of the
	// home is reachable from the internet yet.
	HomeAddressConfirmed = "confirmed"
	// HomeAddressOpen: the home is reachable from the internet at the address.
	HomeAddressOpen = "open"
)

// Why a step did not get further. These are the only reasons an answer carries;
// the text of the CLI stays on the server.
const (
	HomeAddressReasonExpired        = "confirmation_expired"
	HomeAddressReasonUnreachable    = "kombify_me_unreachable"
	HomeAddressReasonMail           = "mail_not_sent"
	HomeAddressReasonTooOften       = "too_many_requests"
	HomeAddressReasonLimit          = "address_limit_reached"
	HomeAddressReasonSuspended      = "address_account_suspended"
	HomeAddressReasonTaken          = "address_taken"
	HomeAddressReasonNoHome         = "home_not_installed"
	HomeAddressReasonOtherAddress   = "home_has_another_address"
	HomeAddressReasonSignInNotReady = "sign_in_not_ready"
	HomeAddressReasonRefused        = "address_refused"
	// HomeAddressReasonInUse: the home on this server answers at the address.
	HomeAddressReasonInUse = "address_in_use"
	// HomeAddressReasonNotClosed: the way in could not be closed, whatever the
	// state says. The home may still be reachable from the internet.
	HomeAddressReasonNotClosed = "address_not_closed"
)

var homeAddressReasons = map[string]bool{
	HomeAddressReasonExpired: true, HomeAddressReasonUnreachable: true, HomeAddressReasonMail: true,
	HomeAddressReasonTooOften: true, HomeAddressReasonLimit: true, HomeAddressReasonSuspended: true,
	HomeAddressReasonTaken: true, HomeAddressReasonNoHome: true, HomeAddressReasonOtherAddress: true,
	HomeAddressReasonSignInNotReady: true, HomeAddressReasonRefused: true, HomeAddressReasonInUse: true,
	HomeAddressReasonNotClosed: true,
}

var (
	homeAddressNamePattern   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
	homeAddressDomainPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.kombify\.me$`)
	homeAddressKeyPattern    = regexp.MustCompile(`^[a-f0-9]{8,32}$`)
)

// HomeAddress is the answer to every home address step.
type HomeAddress struct {
	APIVersion string `json:"apiVersion"`
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	// Domain is <base>.kombify.me once the address belongs to the home.
	Domain string `json:"domain,omitempty"`
	// Email is where the confirmation mail went, KeyLabel what it names the home.
	Email    string `json:"email,omitempty"`
	KeyLabel string `json:"keyLabel,omitempty"`
}

// ValidHomeAddressLanguage reports one of the seven kombify languages.
func ValidHomeAddressLanguage(language string) bool {
	switch language {
	case "en", "de", "es", "fr", "ar", "hi", "zh-Hans":
		return true
	default:
		return false
	}
}

// ValidHomeAddressName reports a name the address can be made from.
func ValidHomeAddressName(name string) bool { return homeAddressNamePattern.MatchString(name) }

// ValidHomeAddressDomain reports <base>.kombify.me with one base label.
func ValidHomeAddressDomain(domain string) bool { return homeAddressDomainPattern.MatchString(domain) }

// IsHomeAddressOperation reports the steps of the home's own kombify.me address.
func IsHomeAddressOperation(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW:
		return true
	default:
		return false
	}
}

// HomeAddressArgs renders the fixed argv of one validated step.
func HomeAddressArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if err := validateHomeAddressCommand(command); err != nil {
		return nil, err
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST:
		// With a wait the CLI sends the mail again for a request that is still
		// open. Whether it was confirmed is asked with STATUS, so the wait ends
		// at once.
		return []string{"reach", "registration", "enroll", "--email=" + command.OwnerEmail, "--name=" + command.StackName, "--wait", "--timeout=2s"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS:
		return []string{"reach", "registration", "enroll", "--non-interactive"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN:
		return []string{"reach", "enable", "--kombify-me"}, nil
	default:
		return []string{"reach", "registration", "remove"}, nil
	}
}

func validateHomeAddressCommand(command *agentpb.StackKitCommand) error {
	if len(command.CandidateSpecJson) != 0 || len(command.InventoryJson) != 0 || len(command.AdvancedCapability) != 0 ||
		strings.TrimSpace(command.SpecPath) != "" || strings.TrimSpace(command.StackkitInstanceId) != "" ||
		strings.TrimSpace(command.ServiceKey) != "" || strings.TrimSpace(command.ExpectedPlanHash) != "" ||
		strings.TrimSpace(command.Domain) != "" || strings.TrimSpace(command.WorkingDirectory) != "" ||
		command.RilExecutionProof != nil || command.DryRun {
		return fmt.Errorf("StackKit home address steps take no stack inputs")
	}
	if command.HomeRemoval && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW {
		return fmt.Errorf("StackKit home removal is only valid for giving the home's address back")
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS {
		if command.OwnerApproved || command.StackName != "" || command.MailLanguage != "" {
			return fmt.Errorf("StackKit home address status takes no name and no approval")
		}
		return nil
	}
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit home address changes require Owner approval")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST {
		if command.StackName != "" || command.MailLanguage != "" {
			return fmt.Errorf("StackKit home address name and mail language are only valid for a request")
		}
		return nil
	}
	if !ValidOwnerEmail(command.OwnerEmail) {
		return fmt.Errorf("StackKit home address request requires the Owner's e-mail address")
	}
	if command.MailLanguage != "" && !ValidHomeAddressLanguage(command.MailLanguage) {
		return fmt.Errorf("StackKit home address request requires a kombify language for its mail")
	}
	if !ValidHomeAddressName(command.StackName) {
		return fmt.Errorf("StackKit home address request requires a DNS label as the home's name")
	}
	return nil
}

// ParseHomeAddress reads the closed answer of one successful step and refuses
// anything a server could add to it.
func ParseHomeAddress(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (HomeAddress, error) {
	if command == nil || result == nil || !IsHomeAddressOperation(command.Operation) {
		return HomeAddress{}, fmt.Errorf("a StackKit home address answer is required")
	}
	if !result.Success {
		// Why the Guard did not run the step. What the CLI prints is never in it.
		return HomeAddress{}, fmt.Errorf("the home address step did not run: %.300s", strings.TrimSpace(result.Stderr))
	}
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if len(result.CommandResultJson) > 16<<10 || json.Unmarshal(result.CommandResultJson, &envelope) != nil ||
		envelope.SchemaVersion != CommandResultVersion || envelope.Command != homeAddressCommandName || envelope.Status != commandResultStatusSuccess {
		return HomeAddress{}, fmt.Errorf("StackKit home address answer is invalid")
	}
	var answer HomeAddress
	if err := json.Unmarshal(envelope.Data, &answer); err != nil {
		return HomeAddress{}, fmt.Errorf("decode StackKit home address answer: %w", err)
	}
	return answer, answer.validate()
}

func (a HomeAddress) validate() error {
	owned := a.State == HomeAddressConfirmed || a.State == HomeAddressOpen
	switch {
	case a.APIVersion != HomeAddressSchema,
		!owned && a.State != HomeAddressNone && a.State != HomeAddressWaiting,
		a.Reason != "" && !homeAddressReasons[a.Reason],
		// An open home that should be closed says so; no other open one has a
		// reason, so "open" never hides a step that was refused.
		a.State == HomeAddressOpen && a.Reason != "" && a.Reason != HomeAddressReasonNotClosed && a.Reason != HomeAddressReasonInUse,
		owned != (a.Domain != ""), owned && !ValidHomeAddressDomain(a.Domain),
		a.Email != "" && !ValidOwnerEmail(a.Email),
		a.KeyLabel != "" && !homeAddressKeyPattern.MatchString(a.KeyLabel):
		return fmt.Errorf("StackKit home address answer is not a %s document", HomeAddressSchema)
	}
	return nil
}

// HomeAddressEnvelope is the command result the Guard answers with.
func HomeAddressEnvelope(answer HomeAddress) ([]byte, error) {
	answer.APIVersion = HomeAddressSchema
	if err := answer.validate(); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"schemaVersion": CommandResultVersion, "command": homeAddressCommandName,
		"status": commandResultStatusSuccess, "data": answer,
	})
}

// HomeAddressReason names the closed reason for what the pinned CLI said. Its
// messages carry the English sentence of the typed error in brackets, whatever
// language the rest has.
func HomeAddressReason(message string) string {
	for _, known := range []struct{ text, reason string }{
		{"email verification is still pending", ""},
		{"awaiting email verification", ""},
		{"did not complete before timeout", ""},
		{"no verified kombify me registration", ""},
		{"pending email verification expired", HomeAddressReasonExpired},
		{"enrollment key was revoked", HomeAddressReasonExpired},
		{"is suspended", HomeAddressReasonSuspended},
		{"cap reached", HomeAddressReasonLimit},
		{"limit reached", HomeAddressReasonLimit},
		{"me_ingress_plan_required", HomeAddressReasonLimit},
		{"already taken", HomeAddressReasonTaken},
		{"rate-limited", HomeAddressReasonTooOften},
		{"delivery_failed", HomeAddressReasonMail},
		{"provider_offline", HomeAddressReasonMail},
		{"kombify me answered 502", HomeAddressReasonUnreachable},
		{"kombify me answered 503", HomeAddressReasonUnreachable},
		{"kombify me answered 504", HomeAddressReasonUnreachable},
		{"is unreachable", HomeAddressReasonUnreachable},
		{"no such host", HomeAddressReasonUnreachable},
		{"connection refused", HomeAddressReasonUnreachable},
		{"i/o timeout", HomeAddressReasonUnreachable},
		{"context deadline exceeded", HomeAddressReasonUnreachable},
		{"no identity runtime in this workspace", HomeAddressReasonNoHome},
		{"does not exist; apply the basement core first", HomeAddressReasonNoHome},
		{"is local-only", HomeAddressReasonOtherAddress},
		{"is not a kombify.me name", HomeAddressReasonOtherAddress},
		{"the me registration is for", HomeAddressReasonOtherAddress},
	} {
		if strings.Contains(strings.ToLower(message), known.text) {
			return known.reason
		}
	}
	return HomeAddressReasonRefused
}
