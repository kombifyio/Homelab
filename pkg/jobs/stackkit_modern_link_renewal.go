package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The renewal of a Modern Homelab's inter-site link (design
// docs/plans/modern-homelab-fabric-end-to-end.md 4.3 and 6.10, brief
// docs/plans/modern-homelab-brief-s7-link-renewal.md). The sweeper in the
// orchestrator enqueues one job per due homelab; the job holds the stack's
// execution fence like every job of the stack, so it never runs beside a
// deploy, a retry, a deletion or another renewal of it.
const JobTypeModernLinkRenew JobType = "modern_link_renew"

const (
	// ModernLinkRenewalField is the renewal job result's record.
	ModernLinkRenewalField   = "modern_link_renewal"
	modernLinkRenewalVersion = "homelab.modern-link-renewal/v1"

	// What is renewed before it runs out (design 6.10), and how often the
	// link is checked when nothing is due.
	ModernLinkLeaseRenewBefore       = 12 * time.Hour
	ModernLinkCertificateRenewBefore = 10 * 24 * time.Hour
	ModernLinkBundleRenewBefore      = 14 * 24 * time.Hour
	ModernLinkCheckEvery             = 60 * time.Minute
	// ModernLinkFreshFor is how long a verified link counts as connected.
	ModernLinkFreshFor = 90 * time.Minute
	// ModernLinkRecheckNeedsPerson is how often a renewal that needs the
	// person is tried again when its refusal is decided before any command
	// (an old Guard, a pinned release below the link contract, another Cloud
	// address): the fix, or the recorded address coming back, is then picked up
	// without a rollout.
	ModernLinkRecheckNeedsPerson = time.Hour

	ModernLinkDueLease       = "lease"
	ModernLinkDueCertificate = "certificate"
	ModernLinkDueBundle      = "bundle"
	ModernLinkDueCheck       = "check"

	// ModernLinkOutcomeSkipped: the row was removed or is missing; nothing was
	// sent. It is never written to the row.
	ModernLinkOutcomeSkipped = "skipped"

	// ModernLinkReasonApplyRequired: a node answered pending-apply (its kernel
	// link is gone, after a reboot) and the link did not verify.
	ModernLinkReasonApplyRequired = "link_apply_required"
	// ModernLinkReasonAddressChanged: the Cloud server has a usable public IPv4
	// that is not the one the link is bound to; re-binding is the rollout's link
	// phase. A server without a usable address now is not a changed address.
	ModernLinkReasonAddressChanged = "modern_cloud_address_changed"
	// ModernLinkReasonServerOffline: the sweeper found a node's Guard offline.
	ModernLinkReasonServerOffline = "server_offline"
	// ModernLinkReasonRecordUnavailable: the link or server record could not be read.
	ModernLinkReasonRecordUnavailable = "modern_link_record_unavailable"
)

// FederationLinkReader reads a Modern Homelab's link row.
type FederationLinkReader interface {
	GetFederationLink(ctx context.Context, tenantID, stackID string) (*controlplane.FederationLink, error)
}

// ModernLinkDue lists what is due for an active link at now, in the order the
// job runs it; the sweeper adds the backoff and the claim. A bundle whose expiry is unknown is due once the member's
// sign-in is joined: Home identity-joined it after the rollout, and only a
// renewal learns the window.
//
// The lease comes first: it does not need a renewed certificate or bundle, so
// a member step that keeps failing (Home's identity service down) never lets
// a healthy link run out. Only a certificate that already ran out goes first:
// a lapsed member gets no lease until its certificate is renewed.
func ModernLinkDue(link controlplane.FederationLink, now time.Time) []string {
	due := []string{}
	certificateDue := link.CertificateValidUntil != nil && link.CertificateValidUntil.Sub(now) < ModernLinkCertificateRenewBefore
	lapsed := ModernLinkCertificateLapsed(link, now)
	if lapsed {
		due = append(due, ModernLinkDueCertificate)
	}
	// A link whose last check failed gets a new lease on each try: a fresh
	// lease is what restarts the link on a node that lost it (S3), and the
	// Verify after it says whether it did.
	if link.LeaseNotAfter.Sub(now) < ModernLinkLeaseRenewBefore || !link.LinkUp {
		due = append(due, ModernLinkDueLease)
	}
	if certificateDue && !lapsed {
		due = append(due, ModernLinkDueCertificate)
	}
	if (link.BundleExpiresAt != nil && link.BundleExpiresAt.Sub(now) < ModernLinkBundleRenewBefore) ||
		(link.BundleExpiresAt == nil && link.MemberIdentity == stackkitcommand.ModernMemberIdentityJoined) {
		due = append(due, ModernLinkDueBundle)
	}
	if len(due) == 0 && now.Sub(link.ObservedAt) >= ModernLinkCheckEvery {
		due = append(due, ModernLinkDueCheck)
	}
	return due
}

// ModernLinkCertificateLapsed: the Cloud member's certificate already ran out,
// so its renewal must succeed before the member gets a new lease.
func ModernLinkCertificateLapsed(link controlplane.FederationLink, now time.Time) bool {
	return link.CertificateValidUntil != nil && !now.Before(*link.CertificateValidUntil)
}

// ModernLinkRenewal is the record a renewal job leaves in its result; the
// terminal-job observer writes the link row from it. Times are RFC 3339.
type ModernLinkRenewal struct {
	Version               string   `json:"version"`
	JobID                 string   `json:"job_id"`
	Due                   []string `json:"due"`
	Renewed               []string `json:"renewed"`
	LeaseIssuedAt         string   `json:"lease_issued_at,omitempty"`
	LeaseNotAfter         string   `json:"lease_not_after,omitempty"`
	HomeKernel            string   `json:"home_kernel,omitempty"`
	CloudKernel           string   `json:"cloud_kernel,omitempty"`
	CertificateValidUntil string   `json:"certificate_valid_until,omitempty"`
	BundleExpiresAt       string   `json:"bundle_expires_at,omitempty"`
	MemberIdentity        string   `json:"member_identity,omitempty"`
	// Observed is set when both nodes' live Verify ran to an answer.
	Observed       bool   `json:"observed"`
	LinkUp         bool   `json:"link_up"`
	LinkCode       string `json:"link_code,omitempty"`
	ObservedAt     string `json:"observed_at,omitempty"`
	Outcome        string `json:"outcome"`
	ReasonCode     string `json:"reason_code,omitempty"`
	ReasonServerID string `json:"reason_server_id,omitempty"`
}

// ParseModernLinkRenewal reads the record from a job result.
func ParseModernLinkRenewal(result map[string]interface{}) (*ModernLinkRenewal, bool) {
	raw, ok := result[ModernLinkRenewalField]
	if !ok || raw == nil {
		return nil, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	var record ModernLinkRenewal
	if json.Unmarshal(encoded, &record) != nil || record.Version != modernLinkRenewalVersion || record.JobID == "" {
		return nil, false
	}
	return &record, true
}

// RegisterModernLinkRenewHandler registers the renewal job.
func RegisterModernLinkRenewHandler(q *Queue, cfg *ProvisionConfig) {
	q.RegisterHandler(JobTypeModernLinkRenew, ModernLinkRenewHandler(cfg))
}

// ModernLinkRenewHandler renews what is due of one homelab's link, then
// verifies the link on both nodes. "Lease installed" is never "link up": only
// a verified link is up. A renewal that did not end renewed fails the job
// permanently; the sweeper's backoff, not the queue, retries it.
func ModernLinkRenewHandler(cfg *ProvisionConfig) JobHandler {
	return func(ctx context.Context, job *Job, q *Queue) error {
		snapshot := job.Snapshot()
		renewal := &modernLinkRenewalRun{
			cfg: cfg, job: job, stackID: strings.TrimSpace(snapshot.TargetID),
			tenantID: payloadString(snapshot.Payload, tenantIDField), ownerID: payloadString(snapshot.Payload, "owner_id"),
			record: ModernLinkRenewal{Version: modernLinkRenewalVersion, JobID: snapshot.ID, Due: []string{}, Renewed: []string{}},
		}
		err := renewal.run(ctx, q)
		job.mutateResult(func(result map[string]interface{}) { result[ModernLinkRenewalField] = renewal.recordMap() })
		if err != nil {
			if renewal.record.ReasonCode == ModernLinkReasonAddressChanged {
				// The home names this and what its owner can do about it.
				err = &expectedServerStateError{Err: err}
			}
			return NewPermanentError(err)
		}
		return nil
	}
}

type modernLinkRenewalRun struct {
	cfg                        *ProvisionConfig
	job                        *Job
	stackID, tenantID, ownerID string
	record                     ModernLinkRenewal
	link                       *controlplane.FederationLink
	// memberFailure is a certificate or bundle failure the job reports once
	// the lease and the Verify ran (a Verify that finds the link down wins).
	memberFailure             *modernLinkStepFailure
	seam                      *modernRolloutSeam
	home, cloud               StackKitLifecycleRequest
	release                   stackkitrelease.Release
	binding                   FederationBinding
	pendingHome, pendingCloud bool
	now                       func() time.Time
	// homeCapabilities and cloudCapabilities are the nodes' stored Guard
	// capabilities as prepare read them.
	homeCapabilities, cloudCapabilities []string
}

func (r *modernLinkRenewalRun) recordMap() map[string]interface{} {
	encoded, _ := json.Marshal(r.record)
	out := map[string]interface{}{}
	_ = json.Unmarshal(encoded, &out)
	return out
}

func (r *modernLinkRenewalRun) end(outcome, reason, serverID string, err error) error {
	r.record.Outcome, r.record.ReasonCode, r.record.ReasonServerID = outcome, reason, serverID
	if outcome == controlplane.FederationLinkRenewed || outcome == ModernLinkOutcomeSkipped {
		return nil
	}
	if err == nil {
		err = errors.New(reason)
	}
	return err
}

// stopped reads the row again: a removed or missing row means a deletion of
// the homelab began, and nothing more is sent.
func (r *modernLinkRenewalRun) stopped(ctx context.Context) (bool, error) {
	link, err := r.cfg.FederationLinks.GetFederationLink(ctx, r.tenantID, r.stackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return link.State != controlplane.FederationLinkActive, nil
}

func (r *modernLinkRenewalRun) run(ctx context.Context, q *Queue) error {
	if r.now == nil {
		r.now = func() time.Time { return time.Now().UTC() }
	}
	if r.cfg == nil || r.cfg.FederationLinks == nil || r.cfg.StackKitCommander == nil || r.cfg.StackKitNodeAgents == nil {
		return r.end(controlplane.FederationLinkFailed, ModernLinkReasonRecordUnavailable, "", errors.New("the link renewal is not configured"))
	}
	if r.tenantID == "" || r.ownerID == "" || r.stackID == "" {
		return r.end(controlplane.FederationLinkNeedsPerson, stackkitcommand.LinkReasonFabricMismatch, "", errors.New("the renewal job names no tenant, owner or stack"))
	}
	link, err := r.cfg.FederationLinks.GetFederationLink(ctx, r.tenantID, r.stackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return r.end(ModernLinkOutcomeSkipped, "", "", nil)
	}
	if err != nil {
		return r.end(controlplane.FederationLinkFailed, ModernLinkReasonRecordUnavailable, "", err)
	}
	if link.State != controlplane.FederationLinkActive {
		return r.end(ModernLinkOutcomeSkipped, "", "", nil)
	}
	r.link = link
	r.record.Due = ModernLinkDue(*link, r.now())
	if q != nil {
		q.UpdateProgress(r.job.ID, 10, "Checking the connection between home and cloud")
	}
	if outcome, reason, server, err := r.prepare(ctx); err != nil {
		return r.end(outcome, reason, server, err)
	}
	// A certificate or bundle step that fails does not stop the lease or the
	// Verify; the job ends with the first such failure after them. Only a
	// lapsed certificate (it runs first) ends the job at once.
	// Order and guard use one time, read after the prechecks.
	now := r.now()
	r.record.Due = ModernLinkDue(*link, now)
	lapsed := ModernLinkCertificateLapsed(*link, now)
	var memberErr error
	var memberOutcome, memberReason, memberServer string
	for _, due := range r.record.Due {
		if stop, err := r.stopped(ctx); err != nil || stop {
			if err != nil {
				return r.end(controlplane.FederationLinkFailed, ModernLinkReasonRecordUnavailable, "", err)
			}
			return r.end(ModernLinkOutcomeSkipped, "", "", nil)
		}
		var stepErr error
		switch due {
		case ModernLinkDueCertificate:
			var validUntil string
			if _, validUntil, stepErr = runModernMemberPhase(r.job.ID, r.seam, r.home, r.cloud, link.PlanHash, r.binding, r.step(ctx, modernLinkPhaseMember)); stepErr == nil {
				r.record.CertificateValidUntil = validUntil
			}
		case ModernLinkDueBundle:
			var outcome, expires string
			if outcome, expires, stepErr = renewModernMemberIdentity(r.job.ID, r.seam, r.home, r.cloud, r.binding, r.step(ctx, modernLinkPhaseMember)); stepErr == nil {
				r.record.BundleExpiresAt = expires
				if outcome == modernRenewalNotJoined {
					r.record.MemberIdentity = stackkitcommand.ModernMemberIdentityWaiting
				}
			}
		case ModernLinkDueLease:
			var lease stackkitcommand.LinkFacts
			var pending modernLeasePending
			if lease, pending, stepErr = runModernLinkPhase(r.job.ID, r.seam, r.home, r.cloud, r.binding, true, r.step(ctx, modernLinkPhaseLink)); stepErr == nil {
				r.record.LeaseIssuedAt, r.record.LeaseNotAfter = lease.IssuedAt, lease.NotAfter
				r.pendingHome, r.pendingCloud = pending.home, pending.cloud
				r.record.HomeKernel, r.record.CloudKernel = kernelAnswer(pending.home), kernelAnswer(pending.cloud)
			}
		default:
			continue
		}
		if stepErr != nil {
			outcome, reason, server := modernLinkRenewalFailure(stepErr)
			if due == ModernLinkDueLease || (due == ModernLinkDueCertificate && lapsed) || outcome == controlplane.FederationLinkNeedsPerson {
				return r.end(outcome, reason, server, stepErr)
			}
			if memberErr == nil {
				memberErr, memberOutcome, memberReason, memberServer = stepErr, outcome, reason, server
			}
			continue
		}
		r.record.Renewed = append(r.record.Renewed, due)
	}
	if q != nil {
		q.UpdateProgress(r.job.ID, 80, "Verifying the connection between home and cloud")
	}
	if memberErr != nil {
		r.memberFailure = &modernLinkStepFailure{memberOutcome, memberReason, memberServer, memberErr}
	}
	return r.verify(ctx)
}

// modernLinkStepFailure is a certificate or bundle failure kept until the
// lease and the Verify ran.
type modernLinkStepFailure struct {
	outcome, reason, serverID string
	err                       error
}

func kernelAnswer(pending bool) string {
	if pending {
		return stackkitcommand.LinkKernelPendingApply
	}
	return "installed"
}

// prepare runs the checks before any command: the release gate, both nodes'
// agents and servers against the recorded ones, the stored Guard capability
// and the Cloud's public address. It builds the requests the steps use.
func (r *modernLinkRenewalRun) prepare(ctx context.Context) (string, string, string, error) {
	link := r.link
	release, err := TargetStackKitReleaseForStack(ctx, r.tenantID, r.stackID)
	if err != nil || release == nil {
		if err == nil {
			err = errors.New("pinned published StackKits release is not configured")
		}
		return controlplane.FederationLinkFailed, stackkitcommand.LinkReasonStackKitsUnavailable, "", err
	}
	r.release = *release
	version := release.Receipt().Version
	if err := stackkitcommand.ModernLinkPreflight(version, nil); err != nil {
		return controlplane.FederationLinkNeedsPerson, stackkitcommand.LinkReasonStackKitsUnavailable, "", err
	}
	resolve := func(nodeRef, agentID, serverID string) (StackKitNodeAgent, string, string, string, error) {
		agent, err := r.cfg.StackKitNodeAgents(ctx, r.tenantID, r.ownerID, r.stackID, nodeRef)
		if err != nil {
			return agent, controlplane.FederationLinkFailed, stackkitcommand.LinkReasonNodeUnavailable, serverID, err
		}
		if strings.TrimSpace(agent.AgentID) != agentID || strings.TrimSpace(agent.ServerID) != serverID {
			return agent, controlplane.FederationLinkNeedsPerson, stackkitcommand.LinkReasonNodeMismatch, serverID,
				fmt.Errorf("the Modern node %q is no longer the agent and server the link is bound to", nodeRef)
		}
		return agent, "", "", "", nil
	}
	homeAgent, outcome, reason, server, err := resolve(link.HomeNodeRef, link.HomeAgentID, link.HomeServerID)
	if err != nil {
		return outcome, reason, server, err
	}
	cloudAgent, outcome, reason, server, err := resolve(link.CloudNodeRef, link.CloudAgentID, link.CloudServerID)
	if err != nil {
		return outcome, reason, server, err
	}
	r.homeCapabilities, r.cloudCapabilities = homeAgent.StackKitCapabilities, cloudAgent.StackKitCapabilities
	nodes := []stackkitcommand.ModernLinkNode{
		{NodeRef: link.HomeNodeRef, ServerID: link.HomeServerID, Capabilities: homeAgent.StackKitCapabilities},
		{NodeRef: link.CloudNodeRef, ServerID: link.CloudServerID, Capabilities: cloudAgent.StackKitCapabilities},
	}
	// Each step runs on the release its own server has.
	for _, agentID := range []string{link.HomeAgentID, link.CloudAgentID} {
		if version = AddressedStackKitVersion(ctx, r.tenantID, agentID, *release); stackkitcommand.ModernLinkPreflight(version, nil) != nil {
			break
		}
	}
	if err := stackkitcommand.ModernLinkPreflight(version, nodes); err != nil {
		var refusal *stackkitcommand.ModernLinkRefusal
		if errors.As(err, &refusal) && len(refusal.Servers) != 0 {
			return controlplane.FederationLinkNeedsPerson, refusal.Reason, refusal.Servers[0], err
		}
		return controlplane.FederationLinkNeedsPerson, stackkitcommand.LinkReasonStackKitsUnavailable, "", err
	}
	if r.cfg.StackKitServerPublicIPv4 == nil {
		return controlplane.FederationLinkFailed, ModernLinkReasonRecordUnavailable, link.CloudServerID,
			errors.New("the Cloud server's public address cannot be read")
	}
	address, ok, err := r.cfg.StackKitServerPublicIPv4(ctx, r.tenantID, r.ownerID, link.CloudServerID)
	if err != nil {
		return controlplane.FederationLinkFailed, ModernLinkReasonRecordUnavailable, link.CloudServerID, err
	}
	// No usable address now (an incomplete inventory, for example) says nothing
	// about the binding: the check failed and the backoff tries it again.
	if !ok || !stackkitcommand.ValidLinkPeerAddress(address.String()) {
		return controlplane.FederationLinkFailed, stackkitcommand.LinkReasonCloudNoPublicAddress, link.CloudServerID,
			errors.New(stackkitcommand.LinkReasonCloudNoPublicAddress + ": the Cloud server reports no directly routable public IPv4 address now")
	}
	// Another address is never adopted here.
	if bound, parseErr := netip.ParseAddr(link.CloudAddress); parseErr != nil || address != bound {
		return controlplane.FederationLinkNeedsPerson, ModernLinkReasonAddressChanged, link.CloudServerID,
			errors.New(ModernLinkReasonAddressChanged + ": the Cloud server's public address is not the one the link is bound to")
	}
	r.seam = &modernRolloutSeam{
		Home:         modernNode{NodeRef: link.HomeNodeRef, AgentID: link.HomeAgentID, ServerID: link.HomeServerID},
		Cloud:        modernNode{NodeRef: link.CloudNodeRef, AgentID: link.CloudAgentID, ServerID: link.CloudServerID},
		CloudAddress: link.CloudAddress, StackKitsVersion: version,
	}
	r.binding = FederationBinding{FabricRef: link.FabricRef, BindingHash: link.BindingHash, StackID: link.SpecStackID,
		HomeNodeRef: link.HomeNodeRef, CloudNodeRef: link.CloudNodeRef, CloudAddress: link.CloudAddress}
	base := StackKitLifecycleRequest{StackID: r.stackID, TenantID: r.tenantID, OwnerID: r.ownerID,
		WorkingDirectory: defaultStackKitNodeWorkspace, StackKit: "modern-homelab"}
	r.home, r.cloud = base, base
	r.home.AgentID, r.home.NodeRef, r.home.SpecPath = link.HomeAgentID, link.HomeNodeRef, link.HomeSpecPath
	r.cloud.AgentID, r.cloud.NodeRef, r.cloud.SpecPath = link.CloudAgentID, link.CloudNodeRef, defaultStackKitSpecPath
	return "", "", "", nil
}

// step dispatches one hand-off step on a node, as the rollout does.
func (r *modernLinkRenewalRun) step(ctx context.Context, phase string) modernHandoffStep {
	return func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
		request.Operation = StackKitLifecycleFederationHandoff
		request.HandoffStep, request.HandoffRef, request.HandoffRef2, request.HandoffDocument = name, ref, ref2, document
		request.OwnerApproved = true
		result, err := dispatchModernHandoff(ctx, r.cfg.StackKitCommander, modernHandoffCommandID(r.job.ID, r.seam, node, name), request, r.release)
		return result, modernNodeFailure(err, phase, name, node, modernFailureLinkStep)
	}
}

// verify runs the live Verify of both nodes, bound to the recorded plan and
// fabric. A failed Verify is a down link, never a person's task: the next try
// waits for the backoff.
func (r *modernLinkRenewalRun) verify(ctx context.Context) error {
	link := r.link
	identity := ""
	for _, node := range []struct {
		siteKind string
		node     modernNode
		request  StackKitLifecycleRequest
	}{{"home", r.seam.Home, r.home}, {"cloud", r.seam.Cloud, r.cloud}} {
		member, err := r.verifyNode(ctx, node.siteKind, node.node, node.request)
		if err != nil {
			r.record.Observed, r.record.LinkUp, r.record.ObservedAt = true, false, r.now().Format(time.RFC3339Nano)
			_, reason, _ := modernLinkRenewalFailure(err)
			r.record.LinkCode = reason
			if r.pendingHome || r.pendingCloud {
				reason = ModernLinkReasonApplyRequired
			}
			server := node.node.ServerID
			if r.pendingHome {
				server = link.HomeServerID
			} else if r.pendingCloud {
				server = link.CloudServerID
			}
			return r.end(controlplane.FederationLinkFailed, reason, server, err)
		}
		if node.siteKind == "cloud" {
			identity = member
		}
	}
	r.record.Observed, r.record.LinkUp, r.record.LinkCode = true, true, ""
	r.record.ObservedAt = r.now().Format(time.RFC3339Nano)
	if identity != "" {
		r.record.MemberIdentity = identity
	}
	if f := r.memberFailure; f != nil {
		return r.end(f.outcome, f.reason, f.serverID, f.err)
	}
	return r.end(controlplane.FederationLinkRenewed, "", "", nil)
}

func (r *modernLinkRenewalRun) verifyNode(ctx context.Context, siteKind string, node modernNode, base StackKitLifecycleRequest) (string, error) {
	fail := func(err error) error {
		return modernNodeFailure(err, modernLinkPhaseVerify, StackKitLifecycleVerify, node, modernFailureRecognized)
	}
	base.Operation = StackKitLifecycleVerify
	request, err := NormalizeStackKitLifecycleRequest(base)
	if err != nil {
		return "", err
	}
	command, err := stackKitLifecycleCommand(r.job.ID+"-"+siteKind+"-link-verify", request, r.release)
	if err != nil {
		return "", err
	}
	command.ExpectedPlanHash = r.link.PlanHash
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return "", fmt.Errorf("build bound %s verify: %w", siteKind, err)
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, r.cfg.StackKitCommander, request.TenantID, request.AgentID, command)
	if err != nil {
		return "", fail(fmt.Errorf("typed StackKits verify dispatch failed: %w", err))
	}
	if _, err := normalizeStackKitLifecycleResult(request, result); err != nil {
		return "", fail(err)
	}
	evidence, err := stackkitcommand.ParseModernVerify(command, result, siteKind, r.link.FabricRef)
	if err != nil {
		return "", fail(err)
	}
	return evidence.MemberIdentity, nil
}

// modernLinkRenewalFailure maps a failed renewal step to the row's outcome:
// a trust, contract or person refusal, or an old Guard, needs the person; a
// retryable refusal and every unrecognized failure (a transport error, a node
// going offline) is retried with backoff.
func modernLinkRenewalFailure(err error) (outcome, reason, serverID string) {
	var linkErr *modernLinkError
	if !errors.As(err, &linkErr) || linkErr.Reason == "" {
		return controlplane.FederationLinkFailed, stackkitcommand.LinkReasonStepFailed, ""
	}
	reason, serverID = linkErr.Reason, linkErr.ServerID
	if len(linkErr.Servers) != 0 {
		serverID = linkErr.Servers[0]
	}
	switch reason {
	case stackkitcommand.LinkReasonGuardUpdateRequired, stackkitcommand.LinkReasonNodeMismatch:
		return controlplane.FederationLinkNeedsPerson, reason, serverID
	case stackkitcommand.LinkReasonStepFailed:
		return controlplane.FederationLinkFailed, reason, serverID
	}
	if _, class := stackkitcommand.ClassifyLinkRefusal("", reason+": "); class.Retryable() {
		return controlplane.FederationLinkFailed, reason, serverID
	}
	return controlplane.FederationLinkNeedsPerson, reason, serverID
}

// ModernLinkFromRollout builds the link row a completed Modern rollout leaves:
// ok is false when the result holds no rollout record that completed Verify.
// completedAt is the deploy's terminal time; the rollout's Verify is the
// row's first observation.
func ModernLinkFromRollout(tenantID, stackID, jobID string, completedAt time.Time, result map[string]interface{}) (*controlplane.FederationLink, bool, error) {
	record := modernCheckpointFromValue(result[ModernRolloutField])
	if record == nil || !slices.Contains(record.Completed, modernPhaseVerify) {
		return nil, false, nil
	}
	if record.Binding == nil || strings.TrimSpace(record.PlanHash) == "" {
		return nil, false, errors.New("the Modern rollout record names no binding or plan")
	}
	proof, _ := result["e2e_proof"].(map[string]interface{})
	specPath := ""
	if proof != nil {
		specPath, _ = proof["stack_spec_path"].(string)
	}
	if strings.TrimSpace(specPath) == "" {
		return nil, false, errors.New("the Modern rollout names no Home node spec")
	}
	issued, err := time.Parse(time.RFC3339Nano, record.LeaseIssuedAt)
	if err != nil {
		return nil, false, fmt.Errorf("the Modern rollout's lease issue time: %w", err)
	}
	notAfter, err := time.Parse(time.RFC3339Nano, record.LeaseNotAfter)
	if err != nil || !notAfter.After(issued) {
		return nil, false, fmt.Errorf("the Modern rollout's lease window is not valid")
	}
	link := &controlplane.FederationLink{
		TenantID: tenantID, StackID: stackID,
		FabricRef: record.Binding.FabricRef, BindingHash: record.Binding.BindingHash, SpecStackID: record.Binding.StackID,
		HomeNodeRef: record.Binding.HomeNodeRef, CloudNodeRef: record.Binding.CloudNodeRef,
		PlanHash: record.PlanHash, HomeSpecPath: specPath,
		HomeServerID: record.HomeServerID, CloudServerID: record.CloudServerID,
		HomeAgentID: record.HomeAgentID, CloudAgentID: record.CloudAgentID,
		// The server's public IPv4, which the renewal compares with the server;
		// the binding's Cloud address is the one inside the link.
		CloudAddress:  record.CloudAddress,
		LeaseIssuedAt: issued.UTC(), LeaseNotAfter: notAfter.UTC(),
		HomeKernel: "installed", CloudKernel: "installed",
		CertificateValidUntil: parseOptionalTime(record.CertificateValidUntil),
		BundleExpiresAt:       parseOptionalTime(record.BundleExpiresAt),
		MemberIdentity:        record.MemberIdentity,
		LinkUp:                true, ObservedAt: completedAt.UTC(),
		State: controlplane.FederationLinkActive, Outcome: controlplane.FederationLinkRenewed,
		NextAttemptAt: completedAt.UTC(), SourceJobID: jobID, SourceAt: completedAt.UTC(),
	}
	return link, true, nil
}

// MergeModernLinkFromRollout decides the write of a completed rollout: a
// removed row is never brought back, an older job never overwrites a newer
// write, and a lease only moves forward. nil means no write.
func MergeModernLinkFromRollout(current, next *controlplane.FederationLink) *controlplane.FederationLink {
	if current == nil {
		return next
	}
	// The same job observed again writes nothing (the store keeps times in
	// microseconds, so the job id, not its time, says it is the same write).
	if current.State != controlplane.FederationLinkActive || current.SourceJobID == next.SourceJobID ||
		next.SourceAt.Before(current.SourceAt) {
		return nil
	}
	if current.LeaseIssuedAt.After(next.LeaseIssuedAt) {
		next.LeaseIssuedAt, next.LeaseNotAfter = current.LeaseIssuedAt, current.LeaseNotAfter
	}
	return next
}

// ModernLinkRecheckable reports whether a needs-person row is tried again:
// only refusals decided before any command, which clear outside the homelab
// (updating Guard, a newer pinned release, the Cloud server showing the
// recorded address again). The new try runs every check of prepare first, so
// a Cloud address that still differs is refused again with nothing sent.
func ModernLinkRecheckable(link controlplane.FederationLink) bool {
	if link.Outcome != controlplane.FederationLinkNeedsPerson {
		return false
	}
	switch link.ReasonCode {
	case stackkitcommand.LinkReasonGuardUpdateRequired, stackkitcommand.LinkReasonStackKitsUnavailable, ModernLinkReasonAddressChanged:
		return true
	}
	return false
}

// ModernLinkBackoff is the wait before the next try after attempts failures:
// min(5 min · 2^(attempts-1), 6 h).
func ModernLinkBackoff(attempts int) time.Duration {
	if attempts < 1 {
		return 0
	}
	wait := 5 * time.Minute
	for i := 1; i < attempts && wait < 6*time.Hour; i++ {
		wait *= 2
	}
	if wait > 6*time.Hour {
		wait = 6 * time.Hour
	}
	return wait
}

// ApplyModernLinkRenewal writes a terminal renewal job's record into the
// row. A job without a record (lost before it wrote one, or cancelled) only
// releases the claim and counts as a failed try. nil means no write: the row
// is missing or removed, or a newer write is already there.
func ApplyModernLinkRenewal(current *controlplane.FederationLink, record *ModernLinkRenewal, jobID string, finishedAt time.Time) *controlplane.FederationLink {
	if current == nil || current.State != controlplane.FederationLinkActive || finishedAt.Before(current.SourceAt) ||
		current.SourceJobID == jobID {
		return nil
	}
	next := *current
	next.ClaimedUntil = nil
	next.SourceJobID, next.SourceAt = jobID, finishedAt.UTC()
	if record == nil {
		next.Outcome, next.ReasonCode, next.ReasonServerID = controlplane.FederationLinkFailed, stackkitcommand.LinkReasonStepFailed, ""
		next.Attempts++
		next.NextAttemptAt = finishedAt.UTC().Add(ModernLinkBackoff(next.Attempts))
		return &next
	}
	if record.Outcome == ModernLinkOutcomeSkipped {
		return &next
	}
	if issued, err := time.Parse(time.RFC3339Nano, record.LeaseIssuedAt); err == nil && issued.After(next.LeaseIssuedAt) {
		if notAfter, err := time.Parse(time.RFC3339Nano, record.LeaseNotAfter); err == nil && notAfter.After(issued) {
			next.LeaseIssuedAt, next.LeaseNotAfter = issued.UTC(), notAfter.UTC()
		}
	}
	if record.HomeKernel != "" {
		next.HomeKernel = record.HomeKernel
	}
	if record.CloudKernel != "" {
		next.CloudKernel = record.CloudKernel
	}
	if t := parseOptionalTime(record.CertificateValidUntil); t != nil {
		next.CertificateValidUntil = t
	}
	if t := parseOptionalTime(record.BundleExpiresAt); t != nil {
		next.BundleExpiresAt = t
	}
	if record.MemberIdentity != "" {
		next.MemberIdentity = record.MemberIdentity
	}
	if record.Observed {
		if observed, err := time.Parse(time.RFC3339Nano, record.ObservedAt); err == nil {
			next.LinkUp, next.LinkCode, next.ObservedAt = record.LinkUp, record.LinkCode, observed.UTC()
		}
	}
	next.Outcome, next.ReasonCode, next.ReasonServerID = record.Outcome, record.ReasonCode, record.ReasonServerID
	switch record.Outcome {
	case controlplane.FederationLinkRenewed:
		next.Attempts, next.NextAttemptAt = 0, finishedAt.UTC()
	case controlplane.FederationLinkNeedsPerson:
		next.Attempts++
		next.NextAttemptAt = finishedAt.UTC().Add(ModernLinkRecheckNeedsPerson)
	default:
		next.Outcome = controlplane.FederationLinkFailed
		next.Attempts++
		next.NextAttemptAt = finishedAt.UTC().Add(ModernLinkBackoff(next.Attempts))
	}
	return &next
}

func parseOptionalTime(value string) *time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	parsed = parsed.UTC()
	return &parsed
}

// What the homelab header shows for a link (decision 12).
const (
	ModernLinkShownConnected    = "connected"
	ModernLinkShownChecking     = "checking"
	ModernLinkShownDisconnected = "disconnected"
	ModernLinkShownNeedsPerson  = "needs_person"

	// ModernLinkReasonLeaseLapsed: the newest installed lease has run out.
	ModernLinkReasonLeaseLapsed = "lease_lapsed"
)

// ModernLinkShown decides what the header shows for an active link row, with
// whether each server is online now. Nothing is shown as connected without
// a verified observation younger than ModernLinkFreshFor.
func ModernLinkShown(link controlplane.FederationLink, homeOnline, cloudOnline bool, now time.Time) (status, reason, serverID string) {
	status, reason, serverID = modernLinkShown(link, homeOnline, cloudOnline, now)
	if reason == "link_handshake_timeout" {
		// "Your home server cannot reach <server>": whichever side's Verify
		// timed out, the server named is the Cloud server.
		serverID = link.CloudServerID
	}
	return status, reason, serverID
}

func modernLinkShown(link controlplane.FederationLink, homeOnline, cloudOnline bool, now time.Time) (status, reason, serverID string) {
	switch {
	case link.Outcome == controlplane.FederationLinkNeedsPerson:
		return ModernLinkShownNeedsPerson, link.ReasonCode, link.ReasonServerID
	case !homeOnline:
		return ModernLinkShownDisconnected, ModernLinkReasonServerOffline, link.HomeServerID
	case !cloudOnline:
		return ModernLinkShownDisconnected, ModernLinkReasonServerOffline, link.CloudServerID
	case link.Outcome == controlplane.FederationLinkFailed && link.ReasonCode == stackkitcommand.LinkReasonCloudNoPublicAddress &&
		(!link.LinkUp || !now.Before(link.LeaseNotAfter)):
		return ModernLinkShownDisconnected, link.ReasonCode, link.CloudServerID
	case !now.Before(link.LeaseNotAfter):
		return ModernLinkShownDisconnected, ModernLinkReasonLeaseLapsed, ""
	case !link.LinkUp:
		// Both servers are online now, so a recorded "server offline" is stale:
		// the link's own code says why it is down.
		reason, serverID := link.ReasonCode, link.ReasonServerID
		if reason == ModernLinkReasonServerOffline {
			reason, serverID = "", ""
		}
		return ModernLinkShownDisconnected, firstNonEmpty(reason, link.LinkCode, stackkitcommand.LinkReasonStepFailed), serverID
	case now.Sub(link.ObservedAt) >= ModernLinkFreshFor:
		return ModernLinkShownChecking, "", ""
	}
	return ModernLinkShownConnected, "", ""
}

// ModernLinkServerOnline is the one online test of the sweeper and the header:
// a connected Guard with a heartbeat younger than guardcompat.StaleAfter on a
// server that has a worker and is not being retired. A server missing from
// runtimes is offline.
func ModernLinkServerOnline(serverID string, runtimes []controlplane.ServerRuntime, now time.Time) bool {
	freshAfter := now.Add(-guardcompat.StaleAfter)
	for _, rt := range runtimes {
		if rt.ID != serverID {
			continue
		}
		return strings.TrimSpace(rt.WorkerID) != "" &&
			rt.ConnectionState == string(serverregistry.ConnectionConnected) &&
			rt.LifecycleState != string(serverregistry.LifecycleDecommissioning) &&
			rt.LifecycleState != string(serverregistry.LifecycleDecommissioned) &&
			rt.LastHeartbeatAt != nil && !rt.LastHeartbeatAt.Before(freshAfter)
	}
	return false
}
