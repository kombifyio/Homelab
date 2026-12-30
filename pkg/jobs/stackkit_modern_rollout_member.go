package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// runModernMemberPhase admits the Cloud member under Home's plan (5.1 step 4):
// a host that has not joined joins; one that joined in an earlier rollout is
// moved to this admission with the plan update. It returns how it ended.
//
// It also returns the validUntil of the evidence certificate Home issued
// (RFC 3339), which the link renewal renews before it runs out.
func runModernMemberPhase(jobID string, seam *modernRolloutSeam, home, cloud StackKitLifecycleRequest, homePlanHash string, binding FederationBinding, step modernHandoffStep) (string, string, error) {
	admission, err := step(seam.Home, home, stackkitcommand.HandoffMemberAdmit, modernCloudNodeRef, "", nil)
	if err != nil {
		return "", "", err
	}
	outcome := ""
	joined, err := step(seam.Cloud, cloud, stackkitcommand.HandoffMemberJoin, admission.HomeKeyID, "", admission.Document)
	switch {
	case err != nil && modernMemberAlreadyJoined(err):
		outcome = modernMemberUpdated
		joined, err = updateModernMemberPlan(jobID, seam, cloud, admission, homePlanHash, binding, step)
	case err == nil && joined.MemberOutcome == stackkitcommand.MemberAlreadyJoined:
		// The host joined this exact admission before, in a rollout that
		// stopped before its checkpoint (perhaps right after a plan update).
		outcome = modernMemberRejoined
	case err == nil:
		outcome = modernMemberJoined
	}
	if err != nil {
		return "", "", err
	}
	certificate, err := step(seam.Home, home, stackkitcommand.HandoffMemberCertify, modernCloudNodeRef, "", joined.Document)
	if err != nil {
		return "", "", err
	}
	validUntil, err := modernCertificateValidUntil(certificate.Document, binding.StackID)
	if err != nil {
		commandID := modernHandoffCommandID(jobID, seam, seam.Home, stackkitcommand.HandoffMemberCertify) + "-" + StackKitLifecycleFederationHandoff
		return "", "", &modernLinkError{Phase: modernLinkPhaseMember, Step: stackkitcommand.HandoffMemberCertify, NodeRef: seam.Home.NodeRef, ServerID: seam.Home.ServerID,
			Reason: stackkitcommand.LinkReasonFabricMismatch, Err: &typedStackKitOperationError{Operation: StackKitLifecycleFederationHandoff, CommandID: commandID,
				Err: fmt.Errorf("%s: %w", stackkitcommand.LinkReasonFabricMismatch, err)}}
	}
	if _, err = step(seam.Cloud, cloud, stackkitcommand.HandoffMemberImport, "", "", certificate.Document); err != nil {
		return "", "", err
	}
	return outcome, validUntil, nil
}

// modernCertificateValidUntil reads the window of the member evidence
// certificate Home issued (StackKits fleetmember.EvidenceKeyCertificate): a
// public document; only its stack and validity are read here, the member
// verifies the signature when it imports it.
func modernCertificateValidUntil(document []byte, stackID string) (string, error) {
	var certificate struct {
		StackID    string `json:"stackId"`
		IssuedAt   string `json:"issuedAt"`
		ValidUntil string `json:"validUntil"`
	}
	if err := json.Unmarshal(document, &certificate); err != nil {
		return "", fmt.Errorf("the member certificate is not a JSON document: %w", err)
	}
	issued, issuedErr := time.Parse(time.RFC3339Nano, certificate.IssuedAt)
	until, untilErr := time.Parse(time.RFC3339Nano, certificate.ValidUntil)
	if certificate.StackID != stackID || issuedErr != nil || untilErr != nil || !until.After(issued) {
		return "", errors.New("the member certificate names another stack or has no valid window")
	}
	return until.UTC().Format(time.RFC3339Nano), nil
}

// renewModernMemberIdentity follows a plan update (design 4.3 "Identity bundle
// renewal", 5.3 "Hostnames"): Home re-signs the member's identity bundle for
// the client key the person approved, with the hostnames its plan now routes
// from the member, and the member installs it after checking Home's signature
// against the Home key it pinned. A member the person has not confirmed at
// home yet has no bundle to renew: that is not a failure, the identity join
// (S6a2) issues its first bundle from the current plan.
//
// It also returns the renewed bundle's expiresAt (RFC 3339); empty when the
// member has no bundle yet.
func renewModernMemberIdentity(jobID string, seam *modernRolloutSeam, home, cloud StackKitLifecycleRequest, binding FederationBinding, step modernHandoffStep) (string, string, error) {
	ref := binding.StackID + "/" + seam.Cloud.NodeRef
	sites, err := modernMemberRenewalSites()
	if err != nil {
		return "", "", err
	}
	renewed, err := step(seam.Home, home, stackkitcommand.HandoffIdentityJoinRenew, ref, "", nil)
	if err != nil {
		return "", "", err
	}
	mismatch := func(node modernNode, name string, err error) error {
		commandID := modernHandoffCommandID(jobID, seam, node, name) + "-" + StackKitLifecycleFederationHandoff
		return &modernLinkError{Phase: modernLinkPhaseMember, Step: name, NodeRef: node.NodeRef, ServerID: node.ServerID,
			Reason: stackkitcommand.LinkReasonFabricMismatch, Err: &typedStackKitOperationError{Operation: StackKitLifecycleFederationHandoff, CommandID: commandID, Err: err}}
	}
	renewal, err := stackkitcommand.ParseMemberRenewal(ref, sites, renewed.Document)
	if err != nil {
		return "", "", mismatch(seam.Home, stackkitcommand.HandoffIdentityJoinRenew, fmt.Errorf("%s: %w", stackkitcommand.LinkReasonFabricMismatch, err))
	}
	if renewal.NotIdentityJoined {
		// StackKits answered before it loaded any Home trust: the person has
		// not confirmed this member at home yet, so nothing is installed.
		return modernRenewalNotJoined, "", nil
	}
	installed, err := step(seam.Cloud, cloud, stackkitcommand.HandoffIdentityJoinInstallRenewal, "", "", renewed.Document)
	if err != nil {
		return "", "", err
	}
	if err := stackkitcommand.CheckMemberRenewalInstalled(installed.Document, sites, renewal); err != nil {
		return "", "", mismatch(seam.Cloud, stackkitcommand.HandoffIdentityJoinInstallRenewal, fmt.Errorf("%s: %w", stackkitcommand.LinkReasonFabricMismatch, err))
	}
	return modernRenewalRenewed, renewal.ExpiresAt.UTC().Format(time.RFC3339Nano), nil
}

// modernMemberRenewalSites are the Authority and member sites of the Modern
// plan (localExecutionBindings), which a renewed bundle must name.
func modernMemberRenewalSites() (stackkitcommand.MemberRenewalSites, error) {
	nodes, err := localExecutionNodes("modern-homelab")
	if err != nil || len(nodes) != 2 {
		return stackkitcommand.MemberRenewalSites{}, errors.New("the Modern plan names no Home and Cloud site")
	}
	return stackkitcommand.MemberRenewalSites{Authority: nodes[0].SiteRef, Member: nodes[1].SiteRef}, nil
}

// updateModernMemberPlan moves a Cloud host that joined in an earlier attempt
// to this attempt's admission. The pinned CLI verifies Home's signature, the
// newer admission and its validity window; the result must name Home's key of
// this admission and Home's plan, and the evidence-key request this stack and
// its Cloud member.
func updateModernMemberPlan(jobID string, seam *modernRolloutSeam, cloud StackKitLifecycleRequest, admission stackkitcommand.HandoffResult, homePlanHash string, binding FederationBinding, step modernHandoffStep) (stackkitcommand.HandoffResult, error) {
	name := stackkitcommand.HandoffMemberUpdatePlan
	updated, err := step(seam.Cloud, cloud, name, "", "", admission.Document)
	if err != nil {
		return updated, err
	}
	if updated.Link == nil {
		err = fmt.Errorf("%s: the %s result carries no link facts", stackkitcommand.LinkReasonFabricMismatch, name)
	} else {
		err = stackkitcommand.CheckLinkStepFacts(name, *updated.Link, stackkitcommand.LinkAttempt{
			AdmissionHomeKeyID: admission.HomeKeyID, HomePlanHash: homePlanHash, StackID: binding.StackID, CloudNodeRef: binding.CloudNodeRef})
	}
	if err != nil {
		commandID := modernHandoffCommandID(jobID, seam, seam.Cloud, name) + "-" + StackKitLifecycleFederationHandoff
		return updated, &modernLinkError{Phase: modernLinkPhaseMember, Step: name, NodeRef: seam.Cloud.NodeRef, ServerID: seam.Cloud.ServerID,
			Reason: stackkitcommand.LinkReasonFabricMismatch, Err: &typedStackKitOperationError{Operation: StackKitLifecycleFederationHandoff, CommandID: commandID, Err: err}}
	}
	return updated, nil
}
