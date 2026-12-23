package stackkitcommand

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// One Authority step closes the Modern Cloud backup delivery (B1): the Cloud
// member prints a recipient statement signed by its member key
// (stackkit.member-recipient-statement/v1) and Home countersigns it with its
// Owner key (`stackkit fleet sign-member-recipient`), producing the ordinary
// host recipient statement a delivering authority seals to. Homelab relays
// the two public statements between the servers; it signs neither.
const (
	// HandoffMemberSignRecipient is the Home step that countersigns a Cloud
	// member's recipient statement. The challenge the statement answers rides
	// in handoff_ref; the member statement is the hand-off document.
	HandoffMemberSignRecipient = "member-sign-recipient"

	// MinMemberRecipientRelease is the first StackKits release whose CLI
	// carries `fleet sign-member-recipient`. While it is empty the step is
	// refused.
	MinMemberRecipientRelease = "v0.69.16"
)

// recipientChallengePattern is the challenge shape the delivering authority
// issues (16 random bytes, hex): the only challenge a countersign answers.
var recipientChallengePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func init() {
	handoffSteps = append(handoffSteps,
		HandoffStep{Name: HandoffMemberSignRecipient, Authority: true, RefPattern: recipientChallengePattern, NeedsDocument: true, ProducesDocument: true})
}

// IsMemberSignRecipientStep reports the countersign step.
func IsMemberSignRecipientStep(step string) bool {
	return step == HandoffMemberSignRecipient
}

// memberRecipientReleaseGate refuses the countersign step while no released
// StackKits carries the CLI command, and below the release that first does.
func memberRecipientReleaseGate(release string) error {
	if MinMemberRecipientRelease == "" {
		return errors.New("StackKit member recipient countersign is in no released StackKits yet")
	}
	if !ReleaseAtLeast(release, MinMemberRecipientRelease) {
		return fmt.Errorf("StackKit member recipient countersign needs StackKits %s or newer", MinMemberRecipientRelease)
	}
	return nil
}

// validateMemberSignRecipientCommand applies the release gate and requires
// the document to be a member recipient statement: Home countersigns nothing
// else.
func validateMemberSignRecipientCommand(command *agentpb.StackKitCommand) error {
	release := ""
	if command.Release != nil {
		release = command.Release.Version
	}
	if err := memberRecipientReleaseGate(release); err != nil {
		return err
	}
	var head struct {
		APIVersion string `json:"apiVersion"`
	}
	if json.Unmarshal(command.HandoffDocument, &head) != nil || head.APIVersion != MemberRecipientStatementAPIVersion {
		return fmt.Errorf("StackKit member recipient countersign needs a %s document", MemberRecipientStatementAPIVersion)
	}
	return nil
}
