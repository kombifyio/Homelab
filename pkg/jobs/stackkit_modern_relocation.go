package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A move inside one Modern Homelab (kombify-StackKits-q9rr): the application
// changes its place in the StackSpec both servers share. Home and the joined
// Cloud server run the same archive transfer as two deployments do. What
// differs follows from the Cloud server being a member: it holds no Owner key,
// no Advanced trust and no application secrets, so every plan it takes is one
// Home signed, and only Home takes capabilities (StackKits
// docs/plans/modern-homelab-application-relocation.md).

// modernInterSiteLinkBinding is the Inventory key of the binding of the link
// between Home and the Cloud server.
const modernInterSiteLinkBinding = "inter-site-link"

// Values of the outcome's member_return: whether the Cloud server runs the
// plan again it had before a move that stopped.
const (
	memberReturnField   = "member_return"
	memberReturnDone    = "done"
	memberReturnPending = "pending"
)

// RelocatedPlacement is a finished or intended move inside one Modern Homelab
// as the saved setup records it.
type RelocatedPlacement struct {
	TenantID, OwnerID, StackID string
	// Workloads are the applications that moved.
	Workloads []string
	// Spec is the canonical StackSpec the move ends in.
	Spec []byte
	// PlanHash and LinkBindingHash name the plan and the inter-site link
	// binding both servers hold after the move.
	PlanHash, LinkBindingHash string
}

// RelocatedPlacementStore keeps the saved setup of a Modern Homelab on the
// placement its servers run.
type RelocatedPlacementStore interface {
	// AdmitRelocatedPlacement refuses a move whose saved setup holds changes
	// the servers do not run yet. It writes nothing.
	AdmitRelocatedPlacement(ctx context.Context, placement RelocatedPlacement) error
	// CommitRelocatedPlacement saves the new place of the moved applications
	// and nothing else.
	CommitRelocatedPlacement(ctx context.Context, placement RelocatedPlacement) error
	// SettleRelocatedLink records the plan and binding the link renewal of
	// this homelab checks.
	SettleRelocatedLink(ctx context.Context, placement RelocatedPlacement) error
}

// ModernHomelabStackKit is the kit whose applications move between its own
// servers.
const ModernHomelabStackKit = "modern-homelab"

// ModernCloudMemberOwnerRef is the Owner reference the joined Cloud server
// signs its transfer documents under.
func ModernCloudMemberOwnerRef() string {
	nodes, err := localExecutionNodes(ModernHomelabStackKit)
	if err != nil || len(nodes) != 2 {
		return ""
	}
	return "member:" + nodes[1].SiteRef + "/" + nodes[1].NodeRef
}

// ModernRelocationNodes reports whether two node references are the Home and
// the Cloud server of one Modern Homelab, in either order.
func ModernRelocationNodes(a, b string) bool {
	return (a == modernHomeNodeRef && b == modernCloudNodeRef) || (a == modernCloudNodeRef && b == modernHomeNodeRef)
}

// insideModernHomelab reports a move between the two servers of one
// deployment.
func (req WorkloadRelocationRequest) insideModernHomelab() bool {
	return req.Engine == RelocationEngineNative && req.Source.StackID == req.Destination.StackID
}

// modernSides are the Home and the Cloud server of such a move.
func (req WorkloadRelocationRequest) modernSides() (home, cloud WorkloadRelocationNode, toCloud bool) {
	if req.Destination.NodeRef == modernCloudNodeRef {
		return req.Source, req.Destination, true
	}
	return req.Destination, req.Source, false
}

// validateModernRelocation admits a move inside one deployment only between
// the Home and the joined Cloud server of a Modern Homelab, each under the
// authority it holds.
func validateModernRelocation(req WorkloadRelocationRequest) error {
	home, cloud, _ := req.modernSides()
	if !ModernRelocationNodes(home.NodeRef, cloud.NodeRef) ||
		NormalizeStackKitRef(home.StackKit) != ModernHomelabStackKit || NormalizeStackKitRef(cloud.StackKit) != ModernHomelabStackKit {
		return errors.New("an application moves inside one deployment only between the Home and the Cloud server of a Modern Homelab")
	}
	if home.StackKitInstanceID != cloud.StackKitInstanceID || cloud.OwnerRef != ModernCloudMemberOwnerRef() || home.OwnerRef == cloud.OwnerRef {
		return errors.New("the two servers of a Modern Homelab need their Home Owner and their joined Cloud member")
	}
	return nil
}

// modernRelocation is the state of one move inside a Modern Homelab.
type modernRelocation struct {
	home, cloud WorkloadRelocationNode
	toCloud     bool
	candidate   receivingCandidate
	workloads   []string
	// admission is the last admission of the move's StackSpec Home signed.
	admission memberAdmission
	// cloudChanged marks a Cloud server that was told to take the move's plan
	// before its application stopped.
	cloudChanged bool
	// keyRequest is the Cloud server's key request for the plan its last
	// transfer step ended in.
	keyRequest json.RawMessage
}

// memberAdmission is what Homelab reads of an admission Home signed. The Cloud
// server verifies the signature.
type memberAdmission struct {
	raw                                    []byte
	stackID, planHash, homeKeyID, linkHash string
}

func readMemberAdmission(raw []byte) (memberAdmission, error) {
	var wire struct {
		StackID  string `json:"stackId"`
		PlanHash string `json:"planHash"`
		Member   struct {
			NodeRef string `json:"nodeRef"`
		} `json:"member"`
		Verifier struct {
			KeyID string `json:"keyId"`
		} `json:"verifier"`
		Inventory struct {
			Content string `json:"content"`
		} `json:"inventory"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Member.NodeRef != modernCloudNodeRef || wire.StackID == "" ||
		!strings.HasPrefix(wire.PlanHash, "sha256:") || wire.Verifier.KeyID == "" {
		return memberAdmission{}, errors.New("Home signed no admission of the Cloud server")
	}
	var inventory struct {
		Bindings map[string]struct {
			BindingHash string `yaml:"bindingHash"`
		} `yaml:"externalFederationLinkBindings"`
	}
	if err := yaml.Unmarshal([]byte(wire.Inventory.Content), &inventory); err != nil {
		return memberAdmission{}, errors.New("the admission Home signed carries no readable Inventory")
	}
	return memberAdmission{raw: raw, stackID: wire.StackID, planHash: wire.PlanHash, homeKeyID: wire.Verifier.KeyID,
		linkHash: inventory.Bindings[modernInterSiteLinkBinding].BindingHash}, nil
}

// prepareModernRelocation recognizes a move inside one Modern Homelab and
// admits it on the pinned release before anything is sent.
func (m *nativeRelocation) prepareModernRelocation(catalog stackkitrelease.AdvancedOperationsCatalog) error {
	if !m.req.insideModernHomelab() {
		return nil
	}
	if err := admitModernRelocationRelease(catalog); err != nil {
		return err
	}
	if m.cfg.RelocatedPlacements == nil {
		return errors.New("this installation cannot save the new place of a moved application")
	}
	m.modern = &modernRelocation{}
	m.modern.home, m.modern.cloud, m.modern.toCloud = m.req.modernSides()
	return nil
}

func admitModernRelocationRelease(catalog stackkitrelease.AdvancedOperationsCatalog) error {
	for _, operation := range stackkitcommand.ApplicationRelocationOperations {
		if err := catalog.Dispatchable(operation); err != nil {
			return &AdvancedOperationUnavailableError{Operation: operation, Err: err}
		}
	}
	return nil
}

// authorRelocation has Home author the shared StackSpec with the applications
// on the other server and checks that the saved setup can follow. Nothing
// changes.
func (m *nativeRelocation) authorRelocation(ctx context.Context, configuration stackkitcommand.ApplicationTransferConfiguration, _ json.RawMessage, presignedRelay bool) (receivingCandidate, []string, error) {
	refuse := func(err error) (receivingCandidate, []string, error) { return receivingCandidate{}, nil, err }
	request := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepRelocateCandidate, NodeRef: m.req.Destination.NodeRef, PresignedRelay: presignedRelay}
	if m.req.UseCase != "" {
		request.UseCase = m.req.UseCase
	} else {
		request.Workloads = m.req.Workloads
	}
	authored, err := m.dispatch(ctx, "candidate", m.modern.home, request, nil)
	if err != nil {
		return refuse(err)
	}
	var candidate struct {
		APIVersion       string          `json:"apiVersion"`
		SpecHash         string          `json:"specHash"`
		PreviousSpecHash string          `json:"previousSpecHash"`
		DestinationNode  string          `json:"destinationNode"`
		Workloads        []string        `json:"workloads"`
		Outcome          string          `json:"outcome"`
		RuntimeApplied   bool            `json:"runtimeApplied"`
		CandidateSpec    json.RawMessage `json:"candidate_spec"`
	}
	if json.Unmarshal(authored, &candidate) != nil || candidate.APIVersion != "stackkit.application-relocation-candidate/v1" || candidate.Outcome != "candidate" ||
		candidate.RuntimeApplied || candidate.DestinationNode != m.req.Destination.NodeRef || !strings.HasPrefix(candidate.SpecHash, "sha256:") ||
		!strings.HasPrefix(candidate.PreviousSpecHash, "sha256:") || len(candidate.CandidateSpec) == 0 {
		return refuse(errors.New("Home did not author the new place of the application"))
	}
	if len(m.req.Workloads) != 0 && !sameWorkloads(candidate.Workloads, m.req.Workloads) {
		return refuse(errors.New("the application belongs to a use case with other applications; move the whole use case"))
	}
	if !sameWorkloads(candidate.Workloads, configuration.Workloads) {
		return refuse(errors.New("the candidate moves other applications than the source portable configuration names"))
	}
	m.modern.candidate = receivingCandidate{SpecHash: candidate.SpecHash, PreviousSpecHash: candidate.PreviousSpecHash, Spec: candidate.CandidateSpec}
	m.modern.workloads = candidate.Workloads
	m.outcome["within_homelab"], m.outcome["candidate_spec_hash"] = true, candidate.SpecHash
	if err := m.cfg.RelocatedPlacements.AdmitRelocatedPlacement(ctx, m.placement()); err != nil {
		m.outcome["reason_code"] = "saved_setup_not_applied"
		return refuse(err)
	}
	return m.modern.candidate, candidate.Workloads, nil
}

// placement is this move as the saved setup records it.
func (m *nativeRelocation) placement() RelocatedPlacement {
	return RelocatedPlacement{TenantID: m.req.TenantID, OwnerID: m.req.OwnerID, StackID: m.req.Source.StackID, Workloads: m.modern.workloads,
		Spec: m.modern.candidate.Spec, PlanHash: m.modern.admission.planHash, LinkBindingHash: m.modern.admission.linkHash}
}

// admitCloudCandidate has Home admit the Cloud server under the candidate and
// the Cloud server take that plan, with its key certified for it. Home itself
// stays on its StackSpec until the application runs on the Cloud server.
func (m *nativeRelocation) admitCloudCandidate(ctx context.Context, candidate receivingCandidate) error {
	capability, err := m.issueReceive(ctx, "admit", candidate.SpecHash)
	if err != nil {
		return err
	}
	document, err := m.dispatch(ctx, "admit-member", m.modern.home, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepAdmitMember,
		NodeRef: modernCloudNodeRef, CandidateSpec: candidate.Spec}, capability)
	if err != nil {
		return err
	}
	admission, err := readMemberAdmission(document)
	if err != nil {
		return err
	}
	m.modern.admission = admission
	// From here on the Cloud server may hold the move's plan: every ending
	// before the application stopped returns it to Home's.
	m.modern.cloudChanged = true
	keyRequest, err := m.updateCloudPlan(ctx, "", admission)
	if err != nil {
		return err
	}
	certificate, err := m.dispatch(ctx, "certify-member", m.modern.home, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepCertifyMember,
		NodeRef: modernCloudNodeRef, CandidateSpec: candidate.Spec, MemberKeyRequest: keyRequest}, nil)
	if err != nil {
		return err
	}
	_, err = m.handoff(ctx, "member-import", m.modern.cloud, stackkitcommand.HandoffMemberImport, "", "", certificate)
	return err
}

// updateCloudPlan moves the Cloud server to an admission and returns its key
// request for that plan.
func (m *nativeRelocation) updateCloudPlan(ctx context.Context, prefix string, admission memberAdmission) (json.RawMessage, error) {
	name := stackkitcommand.HandoffMemberUpdatePlan
	updated, err := m.handoff(ctx, prefix+name, m.modern.cloud, name, "", "", admission.raw)
	if err != nil {
		return nil, err
	}
	if updated.Link == nil {
		return nil, fmt.Errorf("%s: the %s result carries no link facts", stackkitcommand.LinkReasonFabricMismatch, name)
	}
	if err := stackkitcommand.CheckLinkStepFacts(name, *updated.Link, stackkitcommand.LinkAttempt{AdmissionHomeKeyID: admission.homeKeyID,
		HomePlanHash: admission.planHash, StackID: admission.stackID, CloudNodeRef: modernCloudNodeRef}); err != nil {
		return nil, err
	}
	return updated.Document, nil
}

func (m *nativeRelocation) handoff(ctx context.Context, name string, node WorkloadRelocationNode, step, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
	return relocationHandoff(ctx, m.cfg.Sender, m.job.ID+"-"+name, m.req, node, m.release, step, ref, ref2, document)
}

// relocationHandoff sends one document between Home and its Cloud server under
// the move's own command ids.
func relocationHandoff(ctx context.Context, sender StackKitCommandSender, id string, req WorkloadRelocationRequest, node WorkloadRelocationNode, release stackkitrelease.Release, step, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
	request := req.step(node, StackKitLifecycleFederationHandoff)
	request.HandoffStep, request.HandoffRef, request.HandoffRef2, request.HandoffDocument = step, ref, ref2, document
	result, err := dispatchModernHandoff(ctx, sender, id, request, release)
	if err != nil {
		return result, fmt.Errorf("%s: %w", step, err)
	}
	return result, nil
}

// relocationApply applies the plan a node already generated, and only that
// plan.
func relocationApply(ctx context.Context, sender StackKitCommandSender, id string, req WorkloadRelocationRequest, node WorkloadRelocationNode, release stackkitrelease.Release, plan string) error {
	apply := req.step(node, StackKitLifecycleApply)
	planned, err := planStackKitLifecycleApply(ctx, sender, id, apply, release)
	if err != nil {
		return err
	}
	if planned != plan {
		return fmt.Errorf("the plan of %s changed after its admission", node.NodeRef)
	}
	_, _, err = dispatchTypedStackKitOperation(ctx, sender, id, apply, release, func(command *agentpb.StackKitCommand) { command.ExpectedPlanHash = plan })
	return err
}

// certifyCloud has Home certify the Cloud server's key for the plan both hold
// now, and the Cloud server apply that plan.
func certifyCloud(ctx context.Context, sender StackKitCommandSender, prefix string, req WorkloadRelocationRequest, release stackkitrelease.Release, keyRequest []byte, plan string) error {
	home, cloud, _ := req.modernSides()
	certificate, err := relocationHandoff(ctx, sender, prefix+"member-certify", req, home, release, stackkitcommand.HandoffMemberCertify, modernCloudNodeRef, "", keyRequest)
	if err != nil {
		return err
	}
	if _, err = relocationHandoff(ctx, sender, prefix+"member-import", req, cloud, release, stackkitcommand.HandoffMemberImport, "", "", certificate.Document); err != nil {
		return err
	}
	return relocationApply(ctx, sender, prefix+"cloud", req, cloud, release, plan)
}

// returnCloud takes the Cloud server back to Home's unchanged StackSpec after a
// move that ended before its application stopped. Its applications never
// stopped.
func (m *nativeRelocation) returnCloud(ctx context.Context) error {
	err := func() error {
		admitted, err := m.handoff(ctx, "return-member-admit", m.modern.home, stackkitcommand.HandoffMemberAdmit, modernCloudNodeRef, "", nil)
		if err != nil {
			return err
		}
		admission, err := readMemberAdmission(admitted.Document)
		if err != nil {
			return err
		}
		keyRequest, err := m.updateCloudPlan(ctx, "return-", admission)
		if err != nil {
			return err
		}
		if _, _, err := dispatchTypedStackKitOperation(ctx, m.cfg.Sender, m.job.ID+"-return-cloud", m.req.step(m.modern.cloud, StackKitLifecycleGenerate), m.release, nil); err != nil {
			return err
		}
		return certifyCloud(ctx, m.cfg.Sender, m.job.ID+"-return-", m.req, m.release, keyRequest, admission.planHash)
	}()
	m.outcome[memberReturnField] = memberReturnDone
	if err != nil {
		m.outcome[memberReturnField] = memberReturnPending
		return fmt.Errorf("the Cloud server did not return to the setup it had before the move: %w", err)
	}
	return nil
}

// retireRelocated ends a move inside one Modern Homelab on its source: the
// application's runtime leaves it, its data stays, and it adopts the StackSpec
// the destination already runs.
func (m *nativeRelocation) retireRelocated(ctx context.Context, docs transferDocuments) (json.RawMessage, error) {
	request := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepRelocateFinish, SourceReceipt: docs.receipt, TargetOutcome: docs.outcome,
		DestinationFingerprint: docs.destFP, CandidateSpec: m.modern.candidate.Spec}
	if m.modern.toCloud {
		finished, err := m.retire(ctx, m.modern.home, "finish", request, docs)
		if err != nil {
			return nil, err
		}
		// Home generated the plan of the admission it signed for the Cloud
		// server, which the Cloud server already runs.
		return finished, m.applyNode(ctx, "source-finish", m.modern.home, docs.plan)
	}
	admitted, err := m.handoff(ctx, "member-admit", m.modern.home, stackkitcommand.HandoffMemberAdmit, modernCloudNodeRef, "", nil)
	if err != nil {
		return nil, err
	}
	if m.modern.admission, err = readMemberAdmission(admitted.Document); err != nil {
		return nil, err
	}
	request.Member, request.MemberAdmission = true, admitted.Document
	for _, workload := range docs.workloads {
		grant, grantErr := m.handoff(ctx, "member-removal-"+workload, m.modern.home, stackkitcommand.HandoffMemberRemovalAuthorize, modernCloudNodeRef, workload, nil)
		if grantErr != nil {
			return nil, grantErr
		}
		parsed, parseErr := stackkitcommand.ParseMemberRemovalGrant(grant.Document)
		if parseErr != nil {
			return nil, parseErr
		}
		if parsed.NodeRef != modernCloudNodeRef || parsed.WorkloadRef != workload || parsed.DataDisposition != "retain" {
			return nil, errors.New("the removal grant Home signed is not the one this move asked for")
		}
		request.RemovalGrants = append(request.RemovalGrants, grant.Document)
	}
	finished, err := m.dispatch(ctx, "finish", m.modern.cloud, request, nil)
	if err != nil {
		return nil, err
	}
	return finished, certifyCloud(ctx, m.cfg.Sender, m.job.ID+"-", m.req, m.release, m.modern.keyRequest, m.modern.admission.planHash)
}

// recordPlacement saves the new place of the applications once they run there.
func (m *nativeRelocation) recordPlacement(ctx context.Context) error {
	if m.modern == nil {
		return nil
	}
	err := m.cfg.RelocatedPlacements.CommitRelocatedPlacement(ctx, m.placement())
	m.outcome["placement_saved"] = err == nil
	if err != nil {
		return fmt.Errorf("save the new place of the application: %w", err)
	}
	return nil
}

// settlePlacement repeats a save that failed and records the plan the link
// renewal checks.
func (m *nativeRelocation) settlePlacement(ctx context.Context, recordErr error) error {
	if m.modern == nil {
		return nil
	}
	if recordErr != nil {
		if err := m.recordPlacement(ctx); err != nil {
			return fmt.Errorf("the application runs on its new server, but the saved setup still names the old one: %w", err)
		}
	}
	if err := m.cfg.RelocatedPlacements.SettleRelocatedLink(ctx, m.placement()); err != nil {
		return fmt.Errorf("the application runs on its new server, but the link between the servers was not recorded: %w", err)
	}
	return nil
}

// cloudReceives reports an unwind whose destination is the joined Cloud server.
func (a *unwindAttempt) cloudReceives() bool {
	if !a.req.insideModernHomelab() {
		return false
	}
	_, _, toCloud := a.req.modernSides()
	return toCloud
}

// returnAdmission has Home admit the Cloud server under its unchanged
// StackSpec: the only plan the Cloud server may return to when it stops.
func (a *unwindAttempt) returnAdmission(ctx context.Context) error {
	if !a.cloudReceives() || len(a.memberAdmission) != 0 {
		return nil
	}
	wait := min(a.deadline.Sub(a.clock.Now()), unwindQueuedWait)
	if wait <= managedStackKitResultGrace {
		return errUnwindNoTime
	}
	sendCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	a.admissions++
	home, _, _ := a.req.modernSides()
	admitted, err := relocationHandoff(sendCtx, a.cfg.Sender, fmt.Sprintf("%s-return-member-admit-%d", a.host, a.admissions), a.req, home, a.release,
		stackkitcommand.HandoffMemberAdmit, modernCloudNodeRef, "", nil)
	if errors.Is(err, agentcontrol.ErrExecutionFenced) || errors.Is(err, agentcontrol.ErrExecutionFenceUnavailable) || ctx.Err() != nil {
		return errors.Join(errUnwindInterrupted, err, ctx.Err())
	}
	if err != nil {
		return err
	}
	a.memberAdmission = admitted.Document
	return nil
}

// recordMemberReturn keeps what the Cloud server still needs once it stopped
// the transfer: its key request and the plan it returned to.
func (a *unwindAttempt) recordMemberReturn(result unwindStepResult) {
	if !a.cloudReceives() {
		return
	}
	a.set("member_key_request", string(result.keyRequest))
	a.set("member_plan_hash", result.memberPlan)
	a.set(memberReturnField, memberReturnPending)
}

// memberReturnPlan is the plan of the admission a stop command carried: the
// plan the Cloud server holds after it. It is read from the durable command, so
// a later attempt finds it too.
func memberReturnPlan(command *agentpb.StackKitCommand) string {
	request, err := stackkitcommand.DecodeApplicationTransferRequest(command.GetApplicationTransferJson())
	if err != nil || len(request.MemberAdmission) == 0 {
		return ""
	}
	admission, err := readMemberAdmission(request.MemberAdmission)
	if err != nil {
		return ""
	}
	return admission.planHash
}

// finishMemberReturn certifies and applies the plan the Cloud server returned
// to. The source already runs again, so a failure here never changes how the
// unwind ends: the next change of this homelab admits the Cloud server anew.
func (a *unwindAttempt) finishMemberReturn(ctx context.Context) {
	if !a.cloudReceives() || a.outcome[memberReturnField] != memberReturnPending {
		return
	}
	keyRequest, _ := a.outcome["member_key_request"].(string)
	plan, _ := a.outcome["member_plan_hash"].(string)
	if keyRequest == "" || plan == "" {
		return
	}
	if err := certifyCloud(ctx, a.cfg.Sender, a.host+"-return-", a.req, a.release, []byte(keyRequest), plan); err != nil {
		a.set("member_return_error", truncateUnwindError(err.Error()))
		return
	}
	a.set(memberReturnField, memberReturnDone)
}
