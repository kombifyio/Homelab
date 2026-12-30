package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// receivingCandidate is the StackSpec the destination receives the
// applications under and the one it replaces.
type receivingCandidate struct {
	SpecHash         string
	PreviousSpecHash string
	Spec             json.RawMessage
}

// authorReceiving has the destination of a move between two deployments
// author its own StackSpec with the applications added.
func (m *nativeRelocation) authorReceiving(ctx context.Context, configuration stackkitcommand.ApplicationTransferConfiguration, exported json.RawMessage, presignedRelay bool) (receivingCandidate, []string, error) {
	req := m.req
	refuse := func(err error) (receivingCandidate, []string, error) { return receivingCandidate{}, nil, err }
	request := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepCandidate, PortableConfiguration: exported, PresignedRelay: presignedRelay}
	if req.UseCase != "" {
		request.UseCase = req.UseCase
	} else {
		request.Workloads = req.Workloads
	}
	authored, err := m.dispatch(ctx, "candidate", req.Destination, request, nil)
	if err != nil {
		return refuse(err)
	}
	var candidate struct {
		APIVersion       string          `json:"apiVersion"`
		SpecHash         string          `json:"specHash"`
		PreviousSpecHash string          `json:"previousSpecHash"`
		Outcome          string          `json:"outcome"`
		RuntimeApplied   bool            `json:"runtimeApplied"`
		PreviousSpec     json.RawMessage `json:"previousCanonicalSpec"`
		CandidateSpec    json.RawMessage `json:"candidate_spec"`
	}
	if json.Unmarshal(authored, &candidate) != nil || candidate.APIVersion != "stackkit.intent-change/v1" || candidate.Outcome != "candidate" || candidate.RuntimeApplied ||
		!strings.HasPrefix(candidate.SpecHash, "sha256:") || !strings.HasPrefix(candidate.PreviousSpecHash, "sha256:") || len(candidate.CandidateSpec) == 0 {
		return refuse(fmt.Errorf("the destination did not author a receiving candidate"))
	}
	added, err := addedTransferWorkloads(candidate.PreviousSpec, candidate.CandidateSpec)
	if err == nil && len(req.Workloads) != 0 && !sameWorkloads(added, req.Workloads) {
		err = fmt.Errorf("the application belongs to a use case with other applications; move the whole use case")
	}
	if err == nil && !sameWorkloads(added, configuration.Workloads) {
		err = fmt.Errorf("the receiving candidate adds other applications than the source portable configuration names")
	}
	if err != nil {
		return refuse(err)
	}
	return receivingCandidate{SpecHash: candidate.SpecHash, PreviousSpecHash: candidate.PreviousSpecHash, Spec: candidate.CandidateSpec}, added, nil
}

// admitDestination has the destination persist and generate the candidate
// and issue its signed admission. A managed destination does so under its
// admit grant.
func (m *nativeRelocation) admitDestination(ctx context.Context, candidate receivingCandidate, configurationDigest string) (json.RawMessage, error) {
	request := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepTarget, CandidateSpec: candidate.Spec, ExpectedSpecHash: candidate.PreviousSpecHash,
		SourceOwner: m.req.Source.OwnerRef, PortableConfigurationDigest: configurationDigest}
	if m.modern != nil {
		request.Step, request.Member = stackkitcommand.TransferStepRelocateTarget, m.modern.toCloud
		if m.modern.toCloud {
			if err := m.admitCloudCandidate(ctx, candidate); err != nil {
				return nil, err
			}
		}
	}
	capability, err := m.receiveGrant(ctx, "admit", candidate.SpecHash)
	if err != nil {
		return nil, err
	}
	return m.dispatch(ctx, "admit", m.req.Destination, request, capability)
}

// receiveGrant is the capability of one receiving step, or nil on the joined
// Cloud server of a Modern Homelab, which takes none.
func (m *nativeRelocation) receiveGrant(ctx context.Context, step, candidateSpecHash string) ([]byte, error) {
	if m.modern != nil && m.modern.toCloud {
		return nil, nil
	}
	return m.issueReceive(ctx, step, candidateSpecHash)
}

// applyNode applies the plan a node already generated, and only that plan.
func (m *nativeRelocation) applyNode(ctx context.Context, name string, node WorkloadRelocationNode, plan string) error {
	return relocationApply(ctx, m.cfg.Sender, m.job.ID+"-"+name, m.req, node, m.release, plan)
}

// retireSource ends the move on its source.
func (m *nativeRelocation) retireSource(ctx context.Context, docs transferDocuments) (json.RawMessage, error) {
	if m.modern != nil {
		return m.retireRelocated(ctx, docs)
	}
	return m.retire(ctx, m.req.Source, "finish", stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFinish, SourceReceipt: docs.receipt, TargetOutcome: docs.outcome, DestinationFingerprint: docs.destFP}, docs)
}

// receivedRequest is the common admission of the receiving steps.
func (m *nativeRelocation) receivedRequest(docs transferDocuments) stackkitcommand.ApplicationTransferRequest {
	return stackkitcommand.ApplicationTransferRequest{SourceReceipt: docs.receipt, SourceOwner: m.req.Source.OwnerRef, SourceFingerprint: docs.sourceFP,
		TransferID: docs.transferID, ArchiveSHA256: docs.archive, ExpectedPlanHash: docs.plan, Member: m.modern != nil && m.modern.toCloud}
}

// retire runs the source's finish step. A managed node first names the exact
// retirement scope it awaits; Core checks every field it can reconstruct,
// issues the retire capability for exactly that scope and runs the same step
// once more with it. The destination's abort is the unwind's (section 7).
func (m *nativeRelocation) retire(ctx context.Context, node WorkloadRelocationNode, name string, request stackkitcommand.ApplicationTransferRequest, docs transferDocuments) (json.RawMessage, error) {
	document, err := m.dispatch(ctx, name, node, request, nil)
	if err == nil {
		return document, nil
	}
	var denial struct {
		ReasonCode         string                   `json:"reasonCode"`
		Status             string                   `json:"status"`
		TransferRetirement *wire.TransferRetirement `json:"transferRetirement"`
	}
	if json.Unmarshal(document, &denial) != nil || denial.Status != "awaiting-capability" || denial.TransferRetirement == nil {
		return document, err
	}
	scope := *denial.TransferRetirement
	if scope.TransferID != docs.transferID || scope.Role != unwindSideSource || scope.OperationID != docs.receiptOperation() {
		return nil, fmt.Errorf("the node asked to retire another transfer")
	}
	if m.modern != nil && scope.CandidateSpecHash != m.modern.candidate.SpecHash {
		return nil, fmt.Errorf("the node asked to adopt another StackSpec than this move's")
	}
	digest := sha256.Sum256(docs.outcome)
	if scope.OutcomeDigest != "sha256:"+hex.EncodeToString(digest[:]) {
		return nil, fmt.Errorf("the source retirement names another destination outcome")
	}
	capability, err := m.issueRetirement(ctx, node, scope)
	if err != nil {
		return nil, err
	}
	return m.dispatch(ctx, name+"-granted", node, request, capability)
}

// withdraw returns an unused destination admission and the intent it
// replaced. It never touches a consumed admission. A Cloud server that took
// Home's admission of the move's StackSpec returns to the prior one.
func (m *nativeRelocation) withdraw(ctx context.Context, nonce string) error {
	err := m.withdrawAdmission(ctx, nonce)
	if m.modern == nil || !m.modern.cloudChanged {
		return err
	}
	return errors.Join(err, m.returnCloud(ctx))
}

func (m *nativeRelocation) withdrawAdmission(ctx context.Context, nonce string) error {
	if nonce == "" {
		return nil
	}
	_, err := m.dispatch(ctx, "withdraw", m.req.Destination, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepWithdraw, Nonce: nonce}, nil)
	if err != nil {
		return fmt.Errorf("withdraw the destination admission: %w", err)
	}
	return nil
}
