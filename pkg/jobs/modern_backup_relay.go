package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// isMemberRecipientStatement reports whether a recipient statement is the
// Cloud member's own (signed by its member key, plain Site and node). Such a
// statement seals nothing until Home countersigns it.
func isMemberRecipientStatement(statement []byte) bool {
	var head struct {
		APIVersion string `json:"apiVersion"`
	}
	return json.Unmarshal(statement, &head) == nil && head.APIVersion == stackkitcommand.MemberRecipientStatementAPIVersion
}

// countersignModernMemberRecipient relays a Modern Cloud member's recipient
// statement to Home, where the pinned CLI countersigns it with Home's Owner
// key, and returns the countersigned host recipient statement. Only the two
// public statements move: the member statement in, the countersigned
// statement out. Both servers are addressed by the agents the backup node
// resolver bound to this job; a missing Home agent refuses before anything
// is sealed.
//
// A refusal by Home (member not confirmed, revoked, another node) fails the
// delivery with that refusal named, so the copy job records it and the next
// night retries. Nothing is sealed to an uncountersigned statement.
func countersignModernMemberRecipient(ctx context.Context, sender StackKitCommandSender, jobID string, base StackKitLifecycleRequest, release stackkitrelease.Release, challenge string, memberStatement []byte) ([]byte, error) {
	if base.ModernHomeAgentID == "" {
		return nil, &typedStackKitOperationError{Operation: stackkitcommand.HandoffMemberSignRecipient, CommandID: jobID + "-member-recipient",
			Err: errors.New("the Modern backup delivery has no Home server agent to countersign the Cloud recipient statement")}
	}
	request := base
	request.AgentID = base.ModernHomeAgentID
	request.NodeRef = modernHomeNodeRef
	request.Operation = StackKitLifecycleFederationHandoff
	request.HandoffStep = stackkitcommand.HandoffMemberSignRecipient
	request.HandoffRef = challenge
	request.HandoffRef2 = ""
	request.HandoffDocument = memberStatement
	request.OwnerApproved = true
	request.InventoryJSON = nil
	request.CandidateSpecJSON = nil
	request.AdvancedTrustBundle = nil
	request.remoteCopy = nil
	request.managedBackupDelivery = nil
	request.replacementBackupCustody = nil
	result, err := dispatchModernHandoff(ctx, sender, jobID+"-member-recipient", request, release)
	if err != nil {
		return nil, err
	}
	var countersigned struct {
		APIVersion string `json:"apiVersion"`
		SiteRef    string `json:"siteRef"`
		NodeRef    string `json:"nodeRef"`
		Challenge  string `json:"challenge"`
	}
	if json.Unmarshal(result.Document, &countersigned) != nil ||
		countersigned.APIVersion != "stackkit.host-recipient-statement/v1" ||
		countersigned.SiteRef != "cloud" || countersigned.NodeRef != modernCloudNodeRef ||
		countersigned.Challenge != challenge {
		return nil, &typedStackKitOperationError{Operation: stackkitcommand.HandoffMemberSignRecipient, CommandID: jobID + "-member-recipient",
			Err: fmt.Errorf("%s: Home returned no countersigned statement for this challenge and Cloud node", "member_recipient_invalid")}
	}
	return result.Document, nil
}
