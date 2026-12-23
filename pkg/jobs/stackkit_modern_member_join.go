package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// The member variant of homelab_identity_join (brief
// docs/plans/modern-homelab-brief-s6a2-confirm-at-home.md, design 5.1 steps 8
// to 12): the person starts it from the homelab header after enrolling a
// passkey at home. The nodes, the plan and the fabric come from the homelab's
// link row, read when the job runs, exactly as the link renewal reads them; the
// job holds the stack's execution fence, so it never runs beside a deploy, a
// renewal or a deletion of the same homelab. It is never retried: an approval
// is the person's, and starting again returns the same request and code.

// normalizeHomelabMemberJoinRequest admits the member variant: Home and Cloud
// are two agents of one stack, and nothing the Cloud's request derives itself
// is given.
func normalizeHomelabMemberJoinRequest(req HomelabIdentityJoinRequest) (HomelabIdentityJoinRequest, error) {
	if req.AuthorityRoot != "" || len(req.Hostnames) != 0 || len(req.Others) != 0 {
		return req, errors.New("a Cloud member's identity join takes no root fingerprint, hostnames or other servers: Home derives them")
	}
	for _, node := range []*HomelabIdentityJoinNode{&req.Authority, &req.Joining} {
		node.StackID, node.AgentID = strings.TrimSpace(node.StackID), strings.TrimSpace(node.AgentID)
		if node.WorkingDirectory == "" {
			node.WorkingDirectory = defaultStackKitNodeWorkspace
		}
	}
	if req.Authority.StackID == "" || req.Authority.StackID != req.Joining.StackID || req.Authority.AgentID == "" ||
		req.Joining.AgentID == "" || req.Authority.AgentID == req.Joining.AgentID {
		return req, errors.New("a Cloud member joins the Authority of its own Modern Homelab: one stack, the Home and the Cloud agent")
	}
	return req, nil
}

// runHomelabMemberJoin confirms the Cloud member. The job fails when the
// member is not confirmed, so the header shows the reason; it changed nothing
// that a new start cannot repeat.
func runHomelabMemberJoin(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req HomelabIdentityJoinRequest) error {
	snapshot := job.Snapshot()
	outcome := map[string]interface{}{"homelab_id": req.HomelabID, "stack_id": req.Authority.StackID, "member": true}
	job.mutateResult(func(result map[string]interface{}) {
		result["schema_version"] = "homelab.homelab-identity-join-result/v1"
		result[HomelabIdentityJoinResultField] = outcome
		result["identity_join_request_sha256"] = snapshot.Result["identity_join_request_sha256"]
	})
	var provision *ProvisionConfig
	if cfg.ModernMember != nil {
		provision = cfg.ModernMember()
	}
	if provision == nil || provision.FederationLinks == nil || provision.StackKitCommander == nil || provision.StackKitNodeAgents == nil {
		return NewConfigError(errors.New("the Modern Homelab link configuration is not available"))
	}
	run := &modernLinkRenewalRun{
		cfg: provision, job: job, stackID: req.Authority.StackID, tenantID: req.TenantID, ownerID: req.OwnerID,
		record: ModernLinkRenewal{Version: modernLinkRenewalVersion, JobID: snapshot.ID, Due: []string{}, Renewed: []string{}},
		now:    func() time.Time { return time.Now().UTC() },
	}
	publish := func(record ModernMemberConfirmation, progress int, message string) {
		job.mutateResult(func(result map[string]interface{}) { result[ModernMemberConfirmationField] = record.Map() })
		if q != nil {
			q.UpdateProgress(job.ID, progress, message)
		}
	}
	refuse := func(reason, serverID string, err error) error {
		record := ModernMemberConfirmation{Version: modernMemberConfirmationVer, JobID: snapshot.ID, Status: ModernMemberWaiting,
			ReasonCode: reason, ReasonServerID: serverID, UpdatedAt: time.Now().UTC().Format(time.RFC3339)}
		if run.link != nil {
			record.FabricRef = run.link.FabricRef
		}
		publish(record, 100, "Not confirmed on your home server yet")
		job.mutateResult(func(result map[string]interface{}) { result["success"] = false })
		return NewPermanentError(err)
	}
	link, err := provision.FederationLinks.GetFederationLink(ctx, req.TenantID, req.Authority.StackID)
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && link.State != controlplane.FederationLinkActive) {
		// The homelab is being deleted, or its link was never set up: there is
		// nothing to confirm. Nothing was sent.
		publish(ModernMemberConfirmation{Version: modernMemberConfirmationVer, JobID: snapshot.ID, Status: ModernMemberSkipped,
			UpdatedAt: time.Now().UTC().Format(time.RFC3339)}, 100, "")
		job.mutateResult(func(result map[string]interface{}) { result["success"] = true })
		return nil
	}
	if err != nil {
		return refuse(ModernLinkReasonRecordUnavailable, "", err)
	}
	run.link = link
	if _, reason, server, err := run.prepare(ctx); err != nil {
		return refuse(reason, server, err)
	}
	confirm := &modernMemberConfirm{
		jobID: snapshot.ID, seam: run.seam, home: run.home, cloud: run.cloud, binding: run.binding,
		homeCapabilities: run.homeCapabilities, cloudCapabilities: run.cloudCapabilities,
		step: run.step(ctx, memberConfirmationStepPhase),
		verifyCloud: func() (string, error) {
			return run.verifyNode(ctx, "cloud", run.seam.Cloud, run.cloud)
		},
		stopped: func() (bool, error) { return run.stopped(ctx) },
		publish: publish,
	}
	record, err := confirm.run()
	success := err == nil && record.Status != ModernMemberWaiting
	job.mutateResult(func(result map[string]interface{}) { result["success"] = success })
	if err != nil {
		return NewPermanentError(fmt.Errorf("the Cloud server was not confirmed at home: %w", err))
	}
	return nil
}

// ApplyModernMemberConfirmation writes what a terminal member join job
// installed into the link row: the bundle's expiry and, once the Cloud's
// Verify saw Home's state, the member's sign-in. Nothing else changes: the
// link's lease, observation and renewal decision stay the renewal's. nil means
// no write: no install, another link (a re-founded member), a removed row or a
// newer write.
func ApplyModernMemberConfirmation(current *controlplane.FederationLink, record *ModernMemberConfirmation, jobID string, finishedAt time.Time) *controlplane.FederationLink {
	if current == nil || record == nil || record.Installed == "" || current.State != controlplane.FederationLinkActive ||
		current.FabricRef != record.FabricRef || current.SourceJobID == jobID || finishedAt.Before(current.SourceAt) {
		return nil
	}
	expires := parseOptionalTime(record.BundleExpiresAt)
	if expires == nil {
		return nil
	}
	next := *current
	next.BundleExpiresAt = expires
	if record.MemberIdentity != "" {
		next.MemberIdentity = record.MemberIdentity
	}
	next.SourceJobID, next.SourceAt = jobID, finishedAt.UTC()
	return &next
}
