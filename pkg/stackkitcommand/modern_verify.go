package stackkitcommand

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// The Cloud member's sign-in from Home as the live Verify of a Modern Homelab
// reports it (StackKits owner.member.identity.status). Waiting is the expected
// state of a new member until the person confirms it at Home.
const (
	ModernMemberIdentityWaiting = "waiting-for-home-confirmation"
	ModernMemberIdentityJoined  = "joined"
)

const (
	verifyResultSchema         = "stackkit.verify-result/v1"
	federationLinkPartVerified = "verified"
)

// ModernVerifyEvidence is what one node's live Verify proved for the plan the
// rollout applied. MemberIdentity is set only for the Cloud member.
type ModernVerifyEvidence struct {
	PlanHash       string
	SiteKind       string
	FabricRef      string
	MemberIdentity string
}

type modernVerifyFederationLink struct {
	Status        string `json:"status"`
	SiteKind      string `json:"siteKind"`
	FabricRef     string `json:"fabricRef"`
	Configuration string `json:"configuration"`
	Handshake     string `json:"handshake"`
	Relay         string `json:"relay"`
	ObservedAt    string `json:"observedAt"`
	Code          string `json:"code"`
	Message       string `json:"message"`
}

type modernVerifyIdentity struct {
	Status  string `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type modernVerifyReport struct {
	SchemaVersion string `json:"schemaVersion"`
	Offline       *bool  `json:"offline"`
	PlanHash      string `json:"planHash"`
	Apply         struct {
		PlanHash string `json:"planHash"`
	} `json:"apply"`
	Owner struct {
		Member *struct {
			Identity *modernVerifyIdentity `json:"identity"`
		} `json:"member"`
	} `json:"owner"`
	Runtime *struct {
		Live           bool                        `json:"live"`
		FederationLink *modernVerifyFederationLink `json:"federationLink"`
	} `json:"runtime"`
}

// ParseModernVerify admits one node's live Verify of a Modern Homelab only as
// evidence for the plan the command was bound to and for the link of the
// rollout's binding (fabricRef). The pinned CLI's verify
// report has no overall status of its own: success is the envelope's status
// together with these report fields, and nothing defaults to verified. A
// refusal keeps the link or identity code the node reported (StackKits S2a),
// so the link classifier can name it.
func ParseModernVerify(command *agentpb.StackKitCommand, result *agentpb.StackKitResult, siteKind, fabricRef string) (ModernVerifyEvidence, error) {
	if command == nil || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY || command.Offline ||
		!specHashPattern.MatchString(command.ExpectedPlanHash) || (siteKind != "home" && siteKind != "cloud") || strings.TrimSpace(fabricRef) == "" {
		return ModernVerifyEvidence{}, errors.New("a live Verify bound to the rollout's plan and binding is required")
	}
	if result == nil || result.CommandId != command.CommandId {
		return ModernVerifyEvidence{}, errors.New("the Verify result does not answer the Verify command")
	}
	if err := requireMatchingRelease(result.Release, command.Release); err != nil {
		return ModernVerifyEvidence{}, err
	}
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return ModernVerifyEvidence{}, fmt.Errorf("decode Verify result: %w", err)
	}
	var report modernVerifyReport
	if len(envelope.Data) != 0 {
		if err := json.Unmarshal(envelope.Data, &report); err != nil {
			return ModernVerifyEvidence{}, fmt.Errorf("decode Verify report: %w", err)
		}
	}
	// A node refusal comes first: its code names what is wrong.
	if reason := modernVerifyRefusal(report); reason != "" {
		return ModernVerifyEvidence{}, errors.New(reason)
	}
	if !result.Success || result.ExitCode != 0 {
		return ModernVerifyEvidence{}, fmt.Errorf("StackKits verify failed with exit code %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	if envelope.Status != "success" {
		return ModernVerifyEvidence{}, fmt.Errorf("the Verify result reports status %q, not success", envelope.Status)
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || report.SchemaVersion != verifyResultSchema {
		return ModernVerifyEvidence{}, errors.New("the Verify result is not a StackKits verify report")
	}
	if report.Offline == nil || *report.Offline {
		return ModernVerifyEvidence{}, errors.New("the Verify report checked recorded evidence only, not the running node")
	}
	if report.PlanHash != command.ExpectedPlanHash || report.Apply.PlanHash != command.ExpectedPlanHash {
		return ModernVerifyEvidence{}, fmt.Errorf("the Verify report is for plan %q, not the rollout's plan %s", report.PlanHash, command.ExpectedPlanHash)
	}
	if report.Runtime == nil || !report.Runtime.Live {
		return ModernVerifyEvidence{}, errors.New("the Verify report has no live runtime")
	}
	link := report.Runtime.FederationLink
	if link == nil {
		return ModernVerifyEvidence{}, errors.New("the Verify report has no inter-site link")
	}
	if link.Status != federationLinkPartVerified || link.Configuration != federationLinkPartVerified ||
		link.Handshake != federationLinkPartVerified || link.Relay != federationLinkPartVerified || link.Code != "" {
		return ModernVerifyEvidence{}, errors.New("the Verify report does not verify every part of the inter-site link")
	}
	if link.SiteKind != siteKind || strings.TrimSpace(link.ObservedAt) == "" {
		return ModernVerifyEvidence{}, fmt.Errorf("the Verify report is for the %q side of the link, not %s", link.SiteKind, siteKind)
	}
	if link.FabricRef != fabricRef {
		return ModernVerifyEvidence{}, fmt.Errorf("the Verify report is for link %q, not the rollout's binding %s", link.FabricRef, fabricRef)
	}
	// The pinned CLI's own evidence: the attested result binds the approved
	// plan and the applied result.
	planEvidence, err := ParseVerifyPlanEvidence(command, result)
	if err != nil {
		return ModernVerifyEvidence{}, err
	}
	if planEvidence.Offline {
		return ModernVerifyEvidence{}, errors.New("the Verify report checked recorded evidence only, not the running node")
	}
	evidence := ModernVerifyEvidence{PlanHash: report.PlanHash, SiteKind: link.SiteKind, FabricRef: link.FabricRef}
	member := report.Owner.Member
	switch siteKind {
	case "home":
		if member != nil {
			return ModernVerifyEvidence{}, errors.New("the Home Verify report names a member")
		}
	case "cloud":
		if member == nil || member.Identity == nil {
			return ModernVerifyEvidence{}, errors.New("the Cloud Verify report has no member sign-in state")
		}
		switch member.Identity.Status {
		case ModernMemberIdentityWaiting, ModernMemberIdentityJoined:
			evidence.MemberIdentity = member.Identity.Status
		default:
			return ModernVerifyEvidence{}, fmt.Errorf("the Cloud member's sign-in state is %q", member.Identity.Status)
		}
	}
	return evidence, nil
}

// modernVerifyRefusal is the coded refusal a Verify report carries: the
// link's, then the member sign-in's. Each starts with its code.
func modernVerifyRefusal(report modernVerifyReport) string {
	var reasons []string
	if report.Runtime != nil && report.Runtime.FederationLink != nil && report.Runtime.FederationLink.Code != "" {
		reasons = append(reasons, codedMessage(report.Runtime.FederationLink.Code, report.Runtime.FederationLink.Message))
	}
	if member := report.Owner.Member; member != nil && member.Identity != nil && member.Identity.Code != "" {
		reasons = append(reasons, codedMessage(member.Identity.Code, member.Identity.Message))
	}
	return strings.Join(reasons, "\n")
}

func codedMessage(code, message string) string {
	message = strings.TrimSpace(message)
	if strings.HasPrefix(message, code+":") {
		return message
	}
	return code + ": " + message
}
