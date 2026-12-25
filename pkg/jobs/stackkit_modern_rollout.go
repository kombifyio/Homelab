package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	modernHomeNodeRef  = "home-main"
	modernCloudNodeRef = "cloud-edge"

	// modernCloudBringUpTimeout is the extra pre-apply budget the Cloud node
	// needs on top of the Home sequence: thirteen binding, custody and link
	// hand-off steps and the Cloud node's own generate and plan. Its Apply is
	// not part of it: it keeps its own apply allowance.
	modernCloudBringUpTimeout = 13*managedStackKitPlanTimeout + managedStackKitGenerateTimeout + managedStackKitPlanTimeout + 4*managedStackKitResultGrace
	// modernStackKitSequenceTimeout bounds the whole managed Modern rollout:
	// the Home sequence, the Cloud node's bring-up and the Cloud node's apply.
	modernStackKitSequenceTimeout = typedStackKitSequenceTimeout + modernCloudBringUpTimeout + managedStackKitApplyAllowance

	// Phases of a Modern rollout a modern_link failure names.
	modernLinkPhasePreflight = "preflight"
	modernLinkPhaseBinding   = "binding"
	modernLinkPhaseMember    = "member"
	modernLinkPhaseLink      = "link"
	modernLinkPhaseCloudPlan = "cloud_plan"
	modernLinkPhaseApply     = "apply"
	modernLinkPhaseVerify    = "verify"
)

// How modernNodeFailure reads a failed command.
type modernFailureMode int

const (
	// modernFailureCapability maps only a missing Guard capability.
	modernFailureCapability modernFailureMode = iota
	// modernFailureRecognized also maps a refusal the link classifier
	// recognizes (Apply on either node).
	modernFailureRecognized
	// modernFailureLinkStep maps every failure of a link step, an unknown one
	// to link_step_failed.
	modernFailureLinkStep
)

// StackKitNodeInventoryFacts carries the Guard-observed host facts of one
// enrolled node. Only observed, non-zero values are emitted into StackKits
// inventory.json so remote Fleet members that never locally probe themselves
// satisfy runtime admission without fabricating capacity.
type StackKitNodeInventoryFacts struct {
	Arch        string
	AMD64Level  int
	CPUCores    int
	RAMGB       int
	StorageGB   int
	SiteAddress string
}

func (f *StackKitNodeInventoryFacts) inventoryMap(siteKind string) map[string]any {
	if f == nil {
		return nil
	}
	out := map[string]any{}
	if arch := strings.TrimSpace(f.Arch); arch != "" {
		out["arch"] = arch
	}
	if f.AMD64Level >= 1 && f.AMD64Level <= 4 {
		out["amd64MicroarchitectureLevel"] = f.AMD64Level
	}
	if f.CPUCores > 0 {
		out["cpuCores"] = f.CPUCores
	}
	if f.RAMGB > 0 {
		out["ramGB"] = f.RAMGB
	}
	if f.StorageGB > 0 {
		out["storageGB"] = f.StorageGB
	}
	if addr := strings.TrimSpace(f.SiteAddress); addr != "" {
		out["siteAddress"] = addr
	}
	if len(out) == 0 {
		return nil
	}
	if kind := strings.TrimSpace(siteKind); kind != "" {
		out["observedSiteKind"] = kind
	}
	return out
}

// StackKitNodeAgent is the approved agent that owns one node of a stack: its
// server, the StackKit capabilities its Guard last reported (the stored
// heartbeat list), and the Guard-observed host inventory facts when available.
type StackKitNodeAgent struct {
	AgentID              string
	ServerID             string
	StackKitCapabilities []string
	Facts                *StackKitNodeInventoryFacts
}

// StackKitNodeAgentResolver resolves the enrolled agent that owns one node of a
// stack. Core binds each agent to the node its host name spells; a node with no
// approved agent, or with more than one, is an error and never a guess. A node
// without an approved agent returns an empty AgentID.
type StackKitNodeAgentResolver func(ctx context.Context, tenantID, ownerID, stackID, nodeRef string) (StackKitNodeAgent, error)

// StackKitServerPublicIPv4Resolver reads a tenant server's public IPv4 from
// its runtime record (ServerPublicIPv4); false when it has none.
type StackKitServerPublicIPv4Resolver func(ctx context.Context, tenantID, ownerID, serverID string) (netip.Addr, bool, error)

// FederationBindingRequest is what the binding issuer authors one inter-site
// link binding from.
type FederationBindingRequest struct {
	TenantID string
	StackID  string
	// SpecStackID is the committed StackSpec's stackId; the Home node's
	// requirement must name exactly it.
	SpecStackID      string
	Requirement      []byte
	StackKitsVersion string
	CandidateDigest  string
}

// FederationBinding is one issued binding with the public facts the link
// phase checks the nodes' results against.
type FederationBinding struct {
	JSON        []byte
	FabricRef   string
	BindingHash string
	// StackID is the binding's stackId (the committed StackSpec's), which
	// each statement and lease names.
	StackID string
	// HomeNodeRef and CloudNodeRef are the requirement's target nodes.
	HomeNodeRef, CloudNodeRef string
	// HomeAddress and CloudAddress are the stack's tunnel addresses, .1 and
	// .2 of one /30 inside 198.18.0.0/15.
	HomeAddress, CloudAddress string
}

// FederationBindingIssuer authors the opaque inter-site link binding Home
// adopts. It holds no link key: each node makes its own, and Homelab only
// relays the nodes' public statements and Home's lease between them.
type FederationBindingIssuer interface {
	Issue(context.Context, FederationBindingRequest) (FederationBinding, error)
}

// modernNode is one node of a Modern rollout, resolved before any command.
type modernNode struct {
	NodeRef  string
	AgentID  string
	ServerID string
	Facts    *StackKitNodeInventoryFacts
}

// modernRolloutSeam is set only by the managed Modern rollout. It is not an
// operator input and never travels in a job payload.
type modernRolloutSeam struct {
	Home, Cloud modernNode
	// CloudAddress is the Cloud server's public IPv4 Home's link points at.
	CloudAddress     string
	Issuer           FederationBindingIssuer
	StackKitsVersion string
	CandidateDigest  string
	// Resume is the record of the failed rollout this retry replaces, as the
	// orchestrator copied it from that validated job; nil for a new rollout.
	Resume *ModernRolloutCheckpoint
	// Publish writes this rollout's record into the job result.
	Publish func(map[string]interface{})
	// Persist writes the job, with this rollout's record, to the job store
	// before the member and link phases change a node (S6b).
	Persist func() error
	// Change is the later desired-state change this rollout carries out;
	// nil for the founding rollout.
	Change *ModernChange
	// attempt is this rollout's progress once the sequence started.
	attempt *modernAttempt
}

// modernLinkError is a Modern rollout failure in its preflight, link phase or
// Apply that the deploy job result reports as modern_link. A retry is always a
// new rollout job with new command ids.
type modernLinkError struct {
	Phase     string
	Step      string
	NodeRef   string
	ServerID  string
	Servers   []string
	Reason    string
	Retryable bool
	Err       error
}

func (e *modernLinkError) Error() string { return e.Err.Error() }
func (e *modernLinkError) Unwrap() error { return e.Err }

// resultMap is the modern_link object of the deploy job result.
func (e *modernLinkError) resultMap() map[string]interface{} {
	result := map[string]interface{}{"phase": e.Phase, "reason": e.Reason, "retryable": e.Retryable}
	if e.Step != "" {
		result["step"] = e.Step
	}
	if e.NodeRef != "" {
		result["node_ref"] = e.NodeRef
	}
	if len(e.Servers) != 0 {
		result["servers"] = append([]string(nil), e.Servers...)
	} else if e.ServerID != "" {
		result["server_id"] = e.ServerID
	}
	return result
}

// persistModernRecord writes the job and its rollout record to the job store
// before phase changes a node; without it the rollout changes nothing.
func persistModernRecord(seam *modernRolloutSeam, phase string) error {
	var err error
	if seam == nil || seam.Persist == nil {
		err = errors.New("the durable job record is not configured")
	} else {
		err = seam.Persist()
	}
	if err != nil {
		return &modernLinkError{Phase: phase, Reason: ModernReasonRecordUnavailable, Retryable: true,
			Err: fmt.Errorf("%s: write the rollout record before the %s phase: %w", ModernReasonRecordUnavailable, phase, err)}
	}
	return nil
}

// modernNodeFailure classifies a failed command on one Modern node: a
// missing Guard capability is guard_update_required for that node on every
// transport; per mode, a refusal the link classifier recognizes or any
// failure of a link step gets its closed reason. Other failures stay as they
// are.
func modernNodeFailure(err error, phase, step string, node modernNode, mode modernFailureMode) error {
	if err == nil {
		return nil
	}
	var linkErr *modernLinkError
	if errors.As(err, &linkErr) {
		return err
	}
	failure := &modernLinkError{Phase: phase, Step: step, NodeRef: node.NodeRef, ServerID: node.ServerID, Err: err}
	var missing *agentcontrol.MissingCapabilityError
	if errors.As(err, &missing) {
		failure.Reason = stackkitcommand.LinkReasonGuardUpdateRequired
		return failure
	}
	if mode == modernFailureCapability {
		return err
	}
	reason, class := stackkitcommand.ClassifyLinkRefusal(step, modernFailureText(err))
	if reason == stackkitcommand.LinkReasonStepFailed && mode != modernFailureLinkStep {
		return err
	}
	failure.Reason, failure.Retryable = reason, class.Retryable()
	return failure
}

// modernFailureText is the text the link classifier reads: the closed reason
// code and message of the command's failure envelope, then the error with the
// command's stderr. A code that exists only in the envelope is not lost.
func modernFailureText(err error) string {
	var operation *typedStackKitOperationError
	if !errors.As(err, &operation) || (operation.Failure.ReasonCode == "" && operation.Failure.Message == "") {
		return err.Error()
	}
	return operation.Failure.ReasonCode + ": \n" + operation.Failure.Message + "\n" + err.Error()
}

// memberAlreadyJoinedPattern is the pinned CLI's whole refusal of `fleet join`
// on a host that already joined this stack at another plan or binding (StackKits
// cmd/stackkit/commands/fleet_member.go currentFleetMember), at the start of a
// line or after ": ". The refusal comes before join changes anything and
// carries no closed code.
var memberAlreadyJoinedPattern = regexp.MustCompile(`(?m)(?:^|: )this workspace already joined as member [^\s/]+/[^\s/]+/\S+ at plan \S+; a changed plan or binding needs a new member lifecycle operation`)

// modernMemberAlreadyJoined reports a member-join refusal because the Cloud
// host joined in an earlier attempt. Only a failure the CLI returned counts.
func modernMemberAlreadyJoined(err error) bool {
	var operation *typedStackKitOperationError
	return errors.As(err, &operation) && operation.ExitCode != 0 && memberAlreadyJoinedPattern.MatchString(modernFailureText(operation))
}

// modernCloudNode is the Cloud member after bring-up: its agent and the plan
// hash it computed from the Inventory Home admitted.
type modernCloudNode struct {
	request  StackKitLifecycleRequest
	node     modernNode
	planHash string
}

// modernHandoffStep dispatches one hand-off step on one node.
type modernHandoffStep func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error)

// bringUpModernCloudNode drives both nodes through the pinned StackKits CLI,
// one phase after another (docs/plans/modern-homelab-fabric-end-to-end.md 5.1
// and 6.6), and records each phase in the deploy job result:
//
//  3. home: Home's own link requirement, the binding the issuer authors for
//     it, its adoption on Home, then a new Home generate and plan. Adoption
//     changes the Inventory, so it comes before the admission that binds the
//     Inventory hash.
//  4. member, issued by Home: admit-member, then the Cloud host joins, Home
//     certifies its evidence key, the Cloud host imports it. A certified
//     member must exist before Home applies; otherwise Home would run the
//     Cloud node's local owners in-process on Home. A Cloud host that joined
//     in an earlier rollout holds that rollout's plan: its join is refused
//     before it changes anything, and Home's fresh admission moves it to this
//     rollout's plan with member-update-plan instead (design 4.3 "Plan
//     update"). After a plan update Home renews the member's identity bundle
//     for the hostnames its plan now routes from the member.
//  5. link: each node makes its link key and signed statement, binds the
//     peer's statement, Home signs one lease and it is installed on Home,
//     then on the Cloud. Every statement and lease is the exact document the
//     producing step returned in this attempt; none is cached or sent twice.
//  6. The Cloud node generates and plans from the admitted StackSpec and
//     Inventory and must compute Home's plan hash.
//
// A retry carries the phases the failed rollout completed (the attempt checked
// Home's plan before): it skips them and still signs and installs a new lease.
// Every document that crosses a node is public. The Home key id the member
// compares comes from Home's own result, not from the admission document.
func bringUpModernCloudNode(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	home StackKitLifecycleRequest,
	release stackkitrelease.Release,
	homePlanHash string,
	attempt *modernAttempt,
) (*modernCloudNode, string, error) {
	seam := home.modern
	if seam == nil || seam.Cloud.AgentID == "" || seam.Issuer == nil {
		return nil, "", errors.New("the Modern Cloud node has no enrolled agent or the binding issuer is missing")
	}
	cloud := home
	cloud.AgentID, cloud.NodeRef = seam.Cloud.AgentID, modernCloudNodeRef
	cloud.modern = nil
	cloud.CandidateSpecJSON, cloud.InventoryJSON = nil, nil
	cloud.AdvancedTrustBundle = nil
	cloud.ExpectedSpecHash = ""
	// `fleet join` persists the admitted StackSpec at the conventional path.
	cloud.SpecPath, cloud.BoundSpecPath = defaultStackKitSpecPath, ""
	// Home adopts the binding into its own Inventory below. No later Home
	// request carries the rollout's Inventory, which would replace the
	// node's and drop the adopted binding.
	home.InventoryJSON = nil

	phase := modernLinkPhaseBinding
	step := func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
		request.Operation = StackKitLifecycleFederationHandoff
		request.HandoffStep, request.HandoffRef, request.HandoffRef2, request.HandoffDocument = name, ref, ref2, document
		request.OwnerApproved = true
		mode := modernFailureCapability
		if stackkitcommand.IsFederationLinkStep(name) || stackkitcommand.IsMemberRenewalStep(name) {
			mode = modernFailureLinkStep
		}
		result, err := dispatchModernHandoff(ctx, sender, modernHandoffCommandID(jobID, seam, node, name), request, release)
		return result, modernNodeFailure(err, phase, name, node, mode)
	}

	var binding FederationBinding
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseHome) {
		binding = carried.Binding.federationBinding()
		attempt.carry(modernPhaseHome)
	} else {
		attempt.begin(modernPhaseHome)
		var err error
		if homePlanHash, binding, err = adoptModernFederationBinding(ctx, sender, jobID, home, release, seam, step); err != nil {
			return nil, "", err
		}
		attempt.complete(modernPhaseHome, func(record *ModernRolloutCheckpoint) {
			record.PlanHash, record.Binding = homePlanHash, modernBindingRecord(binding)
		})
	}

	phase = modernLinkPhaseMember
	member := ""
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseMember) {
		member = carried.Member
		attempt.carry(modernPhaseMember)
	} else {
		attempt.begin(modernPhaseMember)
		if err := persistModernRecord(seam, modernLinkPhaseMember); err != nil {
			return nil, "", err
		}
		var err error
		var certificateValidUntil string
		if member, certificateValidUntil, err = runModernMemberPhase(jobID, seam, home, cloud, homePlanHash, binding, step); err != nil {
			return nil, "", err
		}
		attempt.complete(modernPhaseMember, func(record *ModernRolloutCheckpoint) {
			record.Member, record.CertificateValidUntil = member, certificateValidUntil
		})
	}
	if attempt.carries(modernPhaseRenewal) {
		attempt.carry(modernPhaseRenewal)
	} else {
		attempt.begin(modernPhaseRenewal)
		// Only a host that joined in this rollout has no identity bundle to
		// renew; every member admitted before is renewed (design 4.3).
		renewal, bundleExpiresAt := modernRenewalNotNeeded, ""
		if member != modernMemberJoined {
			var err error
			if renewal, bundleExpiresAt, err = renewModernMemberIdentity(jobID, seam, home, cloud, binding, step); err != nil {
				return nil, "", err
			}
		}
		attempt.complete(modernPhaseRenewal, func(record *ModernRolloutCheckpoint) {
			record.IdentityRenewal, record.BundleExpiresAt = renewal, bundleExpiresAt
		})
	}

	phase = modernLinkPhaseLink
	leaseOnly := attempt.carries(modernPhaseLink)
	if leaseOnly {
		attempt.show(modernPhaseLink)
	} else {
		attempt.begin(modernPhaseLink)
	}
	if err := persistModernRecord(seam, modernLinkPhaseLink); err != nil {
		return nil, "", err
	}
	lease, pending, err := runModernLinkPhase(jobID, seam, home, cloud, binding, leaseOnly, step)
	if err != nil {
		return nil, "", err
	}
	// A Home whose kernel link is gone (after a reboot) installed the lease for
	// its next Apply, which therefore runs again; the Cloud's always does.
	if pending.home {
		attempt.reopen(modernPhaseHomeApply)
	}
	attempt.complete(modernPhaseLink, func(record *ModernRolloutCheckpoint) {
		record.LeaseIssuedAt, record.LeaseNotAfter = lease.IssuedAt, lease.NotAfter
	})

	attempt.begin(modernPhaseCloudPlan)
	cloudPlanHash := ""
	for _, operation := range []string{StackKitLifecycleGenerate, StackKitLifecyclePlan} {
		request := cloud
		request.Operation = operation
		request, err = NormalizeStackKitLifecycleRequest(request)
		if err != nil {
			return nil, "", err
		}
		result, commandID, dispatchErr := dispatchTypedStackKitOperation(ctx, sender, jobID+"-cloud", request, release, nil)
		if dispatchErr != nil {
			return nil, "", modernNodeFailure(dispatchErr, modernLinkPhaseCloudPlan, operation, seam.Cloud, modernFailureCapability)
		}
		if operation == StackKitLifecyclePlan {
			if cloudPlanHash, err = typedStackKitPlanHash(result); err != nil {
				return nil, "", &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
			}
			if blockers := typedStackKitApplyBlockers(result); len(blockers) != 0 {
				return nil, "", &typedStackKitOperationError{Operation: StackKitLifecycleApply, CommandID: commandID, Err: modernApplyBlockedError(blockers)}
			}
		}
	}
	if cloudPlanHash != homePlanHash {
		// The member holds another plan than Home's: the next retry admits it
		// again from Home's plan.
		attempt.truncate(modernPhaseMember)
		return nil, "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: jobID + "-cloud-" + StackKitLifecyclePlan,
			Err: fmt.Errorf("the Cloud member computed plan %s, not the Home plan %s it was admitted under", cloudPlanHash, homePlanHash)}
	}
	attempt.complete(modernPhaseCloudPlan, nil)
	cloud.AdvancedTrustBundle = nil
	return &modernCloudNode{request: cloud, node: seam.Cloud, planHash: cloudPlanHash}, homePlanHash, nil
}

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

// modernLeasePending names the nodes whose lease install reported
// `pending-apply`: the kernel link is not up, and the node's next Apply
// creates it from the installed lease.
type modernLeasePending struct {
	home, cloud bool
}

// runModernLinkPhase runs the link steps of one attempt in the order of the
// step table and checks each result against what this attempt holds. A
// failed step ends the job. With leaseOnly the keys and binds of the carried
// link stay as the failed rollout left them (same binding, same nodes) and
// only a new lease is signed and installed; otherwise the whole phase runs
// from link-key-home. Every attempt signs one new lease, which it returns.
func runModernLinkPhase(jobID string, seam *modernRolloutSeam, home, cloud StackKitLifecycleRequest, binding FederationBinding, leaseOnly bool, step modernHandoffStep) (stackkitcommand.LinkFacts, modernLeasePending, error) {
	var pending modernLeasePending
	held := stackkitcommand.LinkAttempt{FabricRef: binding.FabricRef, BindingHash: binding.BindingHash, StackID: binding.StackID,
		HomeNodeRef: binding.HomeNodeRef, CloudNodeRef: binding.CloudNodeRef}
	run := func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
		result, err := step(node, request, name, ref, ref2, document)
		if err != nil {
			return result, err
		}
		if result.Link == nil {
			err = fmt.Errorf("%s: the %s result carries no link facts", stackkitcommand.LinkReasonFabricMismatch, name)
		} else {
			err = stackkitcommand.CheckLinkStepFacts(name, *result.Link, held)
		}
		if err != nil {
			commandID := modernHandoffCommandID(jobID, seam, node, name) + "-" + StackKitLifecycleFederationHandoff
			return result, &modernLinkError{Phase: modernLinkPhaseLink, Step: name, NodeRef: node.NodeRef, ServerID: node.ServerID,
				Reason: stackkitcommand.LinkReasonFabricMismatch, Err: &typedStackKitOperationError{Operation: StackKitLifecycleFederationHandoff, CommandID: commandID, Err: err}}
		}
		return result, nil
	}
	if !leaseOnly {
		homeKey, err := run(seam.Home, home, stackkitcommand.HandoffLinkKeyHome, binding.HomeAddress, binding.CloudAddress, nil)
		if err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
		held.HomePublicKey = homeKey.Link.PublicKey
		cloudKey, err := run(seam.Cloud, cloud, stackkitcommand.HandoffLinkKeyCloud, "", "", nil)
		if err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
		held.CloudPublicKey = cloudKey.Link.PublicKey
		if _, err = run(seam.Home, home, stackkitcommand.HandoffLinkBindHome, seam.CloudAddress, "", cloudKey.Document); err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
		if _, err = run(seam.Cloud, cloud, stackkitcommand.HandoffLinkBindCloud, "", "", homeKey.Document); err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
	}
	lease, err := run(seam.Home, home, stackkitcommand.HandoffLinkLeaseSign, "", "", nil)
	if err != nil {
		return stackkitcommand.LinkFacts{}, pending, err
	}
	held.LeaseIssuedAt, held.LeaseNotAfter = lease.Link.IssuedAt, lease.Link.NotAfter
	homeInstall, err := run(seam.Home, home, stackkitcommand.HandoffLinkLeaseInstall, "", "", lease.Document)
	if err != nil {
		return stackkitcommand.LinkFacts{}, pending, err
	}
	cloudInstall, err := run(seam.Cloud, cloud, stackkitcommand.HandoffLinkLeaseInstall, "", "", lease.Document)
	if err != nil {
		return stackkitcommand.LinkFacts{}, pending, err
	}
	pending.home = homeInstall.Link.Kernel == stackkitcommand.LinkKernelPendingApply
	pending.cloud = cloudInstall.Link.Kernel == stackkitcommand.LinkKernelPendingApply
	return *lease.Link, pending, nil
}

// modernHandoffCommandID is the job-scoped prefix of one node's hand-off
// step; the dispatch appends the operation. A re-dispatch after "runtime
// convergence is pending" appends an attempt number.
func modernHandoffCommandID(jobID string, seam *modernRolloutSeam, node modernNode, name string) string {
	role := "home"
	if node.NodeRef == seam.Cloud.NodeRef {
		role = "cloud"
	}
	return jobID + "-" + role + "-" + name
}

// adoptModernFederationBinding issues the inter-site link binding for Home's
// own requirement and has Home adopt it, then regenerates and plans Home. It
// returns Home's new plan hash and the binding.
func adoptModernFederationBinding(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	home StackKitLifecycleRequest,
	release stackkitrelease.Release,
	seam *modernRolloutSeam,
	step modernHandoffStep,
) (string, FederationBinding, error) {
	fail := func(err error) (string, FederationBinding, error) {
		return "", FederationBinding{}, &typedStackKitOperationError{Operation: StackKitLifecycleFederationHandoff, CommandID: jobID + "-binding", Err: err}
	}
	requirement, err := step(seam.Home, home, stackkitcommand.HandoffLinkRequirement, "", "", nil)
	if err != nil {
		return "", FederationBinding{}, err
	}
	specStackID, err := committedSpecStackID(home.CandidateSpecJSON)
	if err != nil {
		return fail(err)
	}
	binding, err := seam.Issuer.Issue(ctx, FederationBindingRequest{
		TenantID: home.TenantID, StackID: home.StackID, SpecStackID: specStackID, Requirement: requirement.Document,
		StackKitsVersion: seam.StackKitsVersion, CandidateDigest: seam.CandidateDigest,
	})
	if err != nil {
		return fail(fmt.Errorf("issue the inter-site link binding: %w", err))
	}
	if _, adoptErr := step(seam.Home, home, stackkitcommand.HandoffBindingAdopt, "", "", binding.JSON); adoptErr != nil {
		return "", FederationBinding{}, adoptErr
	}
	planHash := ""
	for _, operation := range []string{StackKitLifecycleGenerate, StackKitLifecyclePlan} {
		request := home
		request.Operation = operation
		request.ExpectedSpecHash = ""
		if request.BoundSpecPath != "" {
			request.SpecPath = request.BoundSpecPath
		}
		if request, err = NormalizeStackKitLifecycleRequest(request); err != nil {
			return "", FederationBinding{}, err
		}
		result, commandID, dispatchErr := dispatchTypedStackKitOperation(ctx, sender, jobID+"-home-adopted", request, release, nil)
		if dispatchErr != nil {
			return "", FederationBinding{}, modernNodeFailure(dispatchErr, modernLinkPhaseBinding, operation, seam.Home, modernFailureCapability)
		}
		if operation == StackKitLifecyclePlan {
			if planHash, err = typedStackKitPlanHash(result); err != nil {
				return "", FederationBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
			}
		}
	}
	return planHash, binding, nil
}

// inspectModernHomePlan plans Home's current generation read-only, from the
// node's own StackSpec and Inventory (the adopted binding included), and
// returns its plan hash and the release the node made that plan with. A retry
// carries Home's phase only when the hash equals the plan the failed rollout
// recorded.
func inspectModernHomePlan(ctx context.Context, sender StackKitCommandSender, jobID string, home StackKitLifecycleRequest, release stackkitrelease.Release) (string, *agentpb.StackKitReleasePin, error) {
	request := home
	request.Operation = StackKitLifecyclePlan
	request.InventoryJSON = nil
	request.ExpectedSpecHash = ""
	request.inspectCurrentIntent = false
	if request.BoundSpecPath != "" {
		request.SpecPath = request.BoundSpecPath
	}
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return "", nil, err
	}
	var dispatched *agentpb.StackKitCommand
	result, commandID, err := dispatchTypedStackKitOperation(ctx, sender, jobID+"-home-resume", request, release, func(command *agentpb.StackKitCommand) {
		dispatched = command
	})
	if err != nil {
		return "", nil, err
	}
	planHash, err := typedStackKitPlanHash(result)
	if err != nil {
		return "", nil, &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID, Err: err}
	}
	return planHash, dispatched.GetRelease(), nil // sending it addressed it
}

// committedSpecStackID is the stackId of the StackSpec the rollout commits.
func committedSpecStackID(candidate []byte) (string, error) {
	var spec struct {
		Metadata struct {
			StackID string `json:"stackId"`
		} `json:"metadata"`
	}
	if len(candidate) == 0 || json.Unmarshal(candidate, &spec) != nil || strings.TrimSpace(spec.Metadata.StackID) == "" {
		return "", errors.New("the Modern rollout has no committed StackSpec stackId to bind the inter-site link to")
	}
	return spec.Metadata.StackID, nil
}

// dispatchModernHandoff sends one hand-off step and returns its verified
// result. The dispatched command is read back so the result is checked against
// the step it answers.
func dispatchModernHandoff(ctx context.Context, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release) (stackkitcommand.HandoffResult, error) {
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return stackkitcommand.HandoffResult{}, err
	}
	var dispatched *agentpb.StackKitCommand
	result, commandID, err := dispatchTypedStackKitOperation(ctx, sender, jobID, request, release, func(command *agentpb.StackKitCommand) { dispatched = command })
	if err != nil {
		return stackkitcommand.HandoffResult{}, err
	}
	handoff, err := stackkitcommand.ParseHandoffResult(dispatched, result)
	if err != nil {
		return stackkitcommand.HandoffResult{}, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
	}
	return handoff, nil
}

// apply runs the Cloud member's Apply under the plan hash it computed.
func (node *modernCloudNode) apply(ctx context.Context, sender StackKitCommandSender, jobID string, release stackkitrelease.Release) (map[string]interface{}, error) {
	request := node.request
	request.Operation = StackKitLifecycleApply
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return nil, err
	}
	result, _, err := dispatchTypedStackKitOperation(ctx, sender, jobID+"-cloud", request, release, func(command *agentpb.StackKitCommand) {
		command.ExpectedPlanHash = node.planHash
	})
	err = modernNodeFailure(err, modernLinkPhaseApply, StackKitLifecycleApply, node.node, modernFailureRecognized)
	if result == nil {
		return nil, err
	}
	normalized, normErr := normalizeStackKitLifecycleResult(request, result)
	if normErr != nil {
		if err != nil {
			return nil, err
		}
		return nil, normErr
	}
	return normalized, err
}

// typedStackKitApplyBlockers lists the codes of the Apply readiness blockers a
// plan reported.
func typedStackKitApplyBlockers(result *agentpb.StackKitResult) []string {
	var envelope struct {
		Data struct {
			Output string `json:"output"`
		} `json:"data"`
	}
	if result == nil || json.Unmarshal(result.CommandResultJson, &envelope) != nil {
		return nil
	}
	var inspection struct {
		Readiness struct {
			Apply struct {
				Blockers []struct {
					Code string `json:"code"`
				} `json:"blockers"`
			} `json:"apply"`
		} `json:"readiness"`
	}
	if json.Unmarshal([]byte(envelope.Data.Output), &inspection) != nil {
		return nil
	}
	codes := make([]string, 0, len(inspection.Readiness.Apply.Blockers))
	for _, blocker := range inspection.Readiness.Apply.Blockers {
		codes = append(codes, blocker.Code)
	}
	return codes
}

func modernApplyBlockedError(blockers []string) error {
	return errors.New("the Modern plan is not apply-ready: " + strings.Join(blockers, ", "))
}
