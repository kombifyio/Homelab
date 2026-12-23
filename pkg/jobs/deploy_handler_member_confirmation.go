package jobs

import (
	"context"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// confirmModernMember asks the person to confirm the Cloud server at home at
// the end of a Modern rollout whose Verify reported the member waiting (design
// 5.2; on a fresh Home without a passkey Home refuses at once, which is 5.1
// step 7). It never fails the rollout: the record in the job result says what
// happened, the rollout record carries an installed bundle into the link row,
// and the person can start the confirmation again from the header.
func (r *deployRollout) confirmModernMember(ctx context.Context) {
	if r == nil || r.modernSeam == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.actionReq.HomelabEnrollment == nil ||
		r.modernMemberIdentity != stackkitcommand.ModernMemberIdentityWaiting {
		return
	}
	attempt := r.modernSeam.attempt
	record := attempt.snapshot()
	if record.Binding == nil || record.PlanHash == "" {
		return
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil || release == nil {
		return
	}
	nodeSpec, err := r.nodeSpecFile()
	if err != nil {
		return
	}
	homeAgent := r.actionReq.HomelabEnrollment.RuntimeAgentID
	home := StackKitLifecycleRequest{StackID: r.job.TargetID, TenantID: r.actionReq.TenantID, OwnerID: r.actionReq.OwnerID,
		WorkingDirectory: defaultStackKitNodeWorkspace, StackKit: r.unifiedSpec.StackKit}
	cloud := home
	home.AgentID, home.NodeRef, home.SpecPath = homeAgent, PrimaryStackKitNodeRef(r.unifiedSpec.StackKit), nodeSpec
	cloud.AgentID, cloud.NodeRef, cloud.SpecPath = r.modernSeam.Cloud.AgentID, modernCloudNodeRef, defaultStackKitSpecPath
	binding := FederationBinding{FabricRef: record.Binding.FabricRef, BindingHash: record.Binding.BindingHash, StackID: record.Binding.StackID,
		HomeNodeRef: record.Binding.HomeNodeRef, CloudNodeRef: record.Binding.CloudNodeRef, CloudAddress: record.Binding.CloudAddress}
	seam := r.modernSeam
	confirm := &modernMemberConfirm{
		jobID: r.job.ID, seam: seam, home: home, cloud: cloud, binding: binding,
		step: func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
			request.Operation = StackKitLifecycleFederationHandoff
			request.HandoffStep, request.HandoffRef, request.HandoffRef2, request.HandoffDocument = name, ref, ref2, document
			request.OwnerApproved = true
			result, err := dispatchModernHandoff(ctx, r.cfg.StackKitCommander, modernHandoffCommandID(r.job.ID, seam, node, name), request, *release)
			return result, modernNodeFailure(err, memberConfirmationStepPhase, name, node, modernFailureLinkStep)
		},
		verifyCloud: func() (string, error) {
			_, identity, err := r.runModernNodeVerify(ctx, *release, seam.Cloud.AgentID, modernCloudNodeRef, defaultStackKitSpecPath,
				r.job.ID+"-member-verify", record.PlanHash, record.Binding.FabricRef, "cloud", seam.Cloud)
			return identity, err
		},
		publish: func(confirmation ModernMemberConfirmation, _ int, message string) {
			r.job.mutateResult(func(result map[string]interface{}) { result[ModernMemberConfirmationField] = confirmation.Map() })
			if message != "" && r.q != nil {
				r.q.UpdateProgress(r.job.ID, 94, message)
			}
		},
	}
	r.job.setStep(memberConfirmationStepPhase)
	confirmation, _ := confirm.run()
	if confirmation.Installed == "" {
		return
	}
	attempt.note(func(checkpoint *ModernRolloutCheckpoint) {
		checkpoint.BundleExpiresAt = confirmation.BundleExpiresAt
		if confirmation.MemberIdentity != "" {
			checkpoint.MemberIdentity = confirmation.MemberIdentity
		}
	})
}
