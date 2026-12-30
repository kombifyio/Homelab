//nolint:goconst // moved unchanged from deploy_handler.go; repeated field names predate the split
package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// managedOriginCertificate returns the origin certificate hook of a managed
// kombify.me rollout, nil for every other rollout. A managed kombify.me
// rollout without the certificate service fails closed: Advanced Homelab
// rollouts never fall back to an ACME order for these routes. A node whose
// release predates ADR-0047 renders its own ACME router and has nothing to
// install, so the hook is skipped there instead of dispatching an operation
// that release cannot serve.
func (r *deployRollout) managedOriginCertificate(release stackkitrelease.Release) (*managedOriginCertificate, error) {
	if len(r.routeHosts) == 0 {
		return nil, nil
	}
	if !releaseRendersOriginCertificateRouter(release) {
		r.job.mutateResult(func(jobResult map[string]interface{}) {
			jobResult[OriginCertificateResultField] = map[string]interface{}{
				resultStatusField: "not_applicable", "reason_code": "release_renders_node_acme",
				"release": release.Receipt().Version,
			}
		})
		r.q.addLog(r.job, "info", fmt.Sprintf("StackKits %s serves kombify.me TLS through its own ACME router; no origin certificate is installed", release.Receipt().Version))
		return nil, nil
	}
	if r.cfg == nil || r.cfg.OriginCertificates == nil {
		return nil, &OriginCertificateError{Stage: originStageConfiguration, Err: originca.ErrUnavailable}
	}
	if r.actionReq.RuntimeTarget == nil {
		return nil, &OriginCertificateError{Stage: originStageHostnames, Err: fmt.Errorf("managed rollout has no runtime target for its origin record")}
	}
	hosts, err := managedOriginCertificateHosts(r.routeHosts, firstNonEmpty(r.actionReq.RuntimeTarget.PublicIP, r.actionReq.RuntimeTarget.Host))
	if err != nil {
		return nil, &OriginCertificateError{Stage: originStageHostnames, Err: err}
	}
	return &managedOriginCertificate{service: r.cfg.OriginCertificates, issuer: r.cfg.AdvancedIssuer, hosts: hosts}, nil
}

func splitMetadataList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// StackOwnerEmailPayloadKey carries the stack Owner's signed-in email into a
// rollout job. StackKits init needs a real Owner email for a fresh node.
const StackOwnerEmailPayloadKey = "stack_owner_email"

// CaptureStackOwnerEmail records the requesting principal's email only when
// that principal is the stack Owner. An email from anyone else (support, a
// system job, another member) is never adopted as the Owner identity.
func CaptureStackOwnerEmail(ctx context.Context, payload map[string]interface{}, ownerID string) {
	if ctx == nil || payload == nil || strings.TrimSpace(ownerID) == "" {
		return
	}
	principal := identity.FromContext(ctx)
	if principal == nil || strings.TrimSpace(principal.UserID) != strings.TrimSpace(ownerID) {
		return
	}
	if email := strings.TrimSpace(principal.Email); stackkitcommand.ValidOwnerEmail(email) {
		payload[StackOwnerEmailPayloadKey] = email
	}
}

// ChooseStackOwnerEmail puts the Owner the person entered in the wizard before
// the account that starts the rollout. A Homelab without a kombify account runs
// as the computer itself, whose placeholder address is nobody's.
//
// An owner who entered none is known by the address they confirmed the home's
// own kombify.me address with, before the placeholder of the computer.
func ChooseStackOwnerEmail(payload map[string]interface{}, config map[string]interface{}) {
	if payload == nil {
		return
	}
	owner, _ := config["owner"].(map[string]interface{})
	if owner == nil {
		// A stored homelab keeps what the person entered under user_config.
		entered, _ := config["user_config"].(map[string]interface{})
		owner, _ = entered["owner"].(map[string]interface{})
	}
	if owner != nil && strings.TrimSpace(stringFromMap(owner, "source")) == "local" && strings.TrimSpace(stringFromMap(owner, "bootstrapMode")) != "none" {
		if email := strings.TrimSpace(stringFromMap(owner, "email")); stackkitcommand.ValidOwnerEmail(email) {
			payload[StackOwnerEmailPayloadKey] = email
			return
		}
	}
	current := strings.TrimSpace(stringFromMap(payload, StackOwnerEmailPayloadKey))
	if confirmed := strings.TrimSpace(stringFromMap(config, HomeAddressEmailConfigKey)); stackkitcommand.ValidOwnerEmail(confirmed) &&
		(current == "" || strings.HasSuffix(strings.ToLower(current), ".invalid")) {
		payload[StackOwnerEmailPayloadKey] = confirmed
	}
}

// stackOwnerEmail returns the Owner email captured at dispatch, or the email
// of a provision actor who is the Owner.
func stackOwnerEmail(job *Job, ownerID string) string {
	if job == nil || strings.TrimSpace(ownerID) == "" {
		return ""
	}
	job.mu.RLock()
	captured := strings.TrimSpace(stringFromMap(job.Payload, StackOwnerEmailPayloadKey))
	actor := jobActorFromPayload(job.Payload)
	job.mu.RUnlock()
	if stackkitcommand.ValidOwnerEmail(captured) {
		return captured
	}
	if strings.TrimSpace(actor.UserID) != strings.TrimSpace(ownerID) {
		return ""
	}
	if email := strings.TrimSpace(actor.Email); stackkitcommand.ValidOwnerEmail(email) {
		return email
	}
	return ""
}

// modernRolloutSeam runs the Modern preflight (P0) before any command is
// sent, in this order: the release gate of the link step table; each node's
// agent, server and stored Guard capabilities; the binding issuer; the Cloud
// server's public IPv4. The first failure ends the job and leaves both hosts
// untouched. The per-command capability check stays the authority; this only
// moves the refusal before Home is touched.
func (r *deployRollout) modernRolloutSeam(ctx context.Context, receipt stackkitrelease.Receipt) (*modernRolloutSeam, error) {
	refuse := func(err error, reason string, retryable bool, nodeRef string, servers ...string) error {
		return &modernLinkError{Phase: modernLinkPhasePreflight, Reason: reason, Retryable: retryable, NodeRef: nodeRef, Servers: servers, Err: err}
	}
	if err := stackkitcommand.ModernLinkPreflight(receipt.Version, nil); err != nil {
		return nil, refuse(err, stackkitcommand.LinkReasonStackKitsUnavailable, false, "")
	}
	if r.cfg.StackKitNodeAgents == nil {
		return nil, refuse(errors.New("the Modern nodes cannot be resolved: no node agent authority is configured"),
			stackkitcommand.LinkReasonNodeUnavailable, false, "")
	}
	resolve := func(nodeRef string) (StackKitNodeAgent, error) {
		agent, err := r.cfg.StackKitNodeAgents(ctx, r.actionReq.TenantID, r.actionReq.OwnerID, r.job.TargetID, nodeRef)
		if err != nil {
			return StackKitNodeAgent{}, refuse(fmt.Errorf("resolve the Modern %s node agent: %w", nodeRef, err),
				stackkitcommand.LinkReasonNodeUnavailable, true, nodeRef)
		}
		if strings.TrimSpace(agent.AgentID) == "" {
			return StackKitNodeAgent{}, refuse(fmt.Errorf("the Modern node %q has no approved agent for this stack; enroll that host first", nodeRef),
				stackkitcommand.LinkReasonNodeUnavailable, false, nodeRef)
		}
		if strings.TrimSpace(agent.ServerID) == "" {
			return StackKitNodeAgent{}, refuse(fmt.Errorf("the Modern node %q has no server binding; enroll that host again", nodeRef),
				stackkitcommand.LinkReasonNodeUnavailable, false, nodeRef)
		}
		return agent, nil
	}
	homeAgent, err := resolve(modernHomeNodeRef)
	if err != nil {
		return nil, err
	}
	enrollment := r.actionReq.HomelabEnrollment
	if homeAgent.AgentID != enrollment.RuntimeAgentID || homeAgent.ServerID != strings.TrimSpace(enrollment.ServerID) {
		return nil, refuse(fmt.Errorf("the Modern node %q is not the agent and server this rollout is enrolled on", modernHomeNodeRef),
			stackkitcommand.LinkReasonNodeMismatch, false, modernHomeNodeRef, homeAgent.ServerID)
	}
	cloudAgent, err := resolve(modernCloudNodeRef)
	if err != nil {
		return nil, err
	}
	if cloudAgent.AgentID == homeAgent.AgentID || cloudAgent.ServerID == homeAgent.ServerID {
		return nil, refuse(fmt.Errorf("the Modern node %q resolves to Home's own agent or server", modernCloudNodeRef),
			stackkitcommand.LinkReasonNodeMismatch, false, modernCloudNodeRef, cloudAgent.ServerID)
	}
	nodes := []stackkitcommand.ModernLinkNode{
		{NodeRef: modernHomeNodeRef, ServerID: homeAgent.ServerID, Capabilities: homeAgent.StackKitCapabilities},
		{NodeRef: modernCloudNodeRef, ServerID: cloudAgent.ServerID, Capabilities: cloudAgent.StackKitCapabilities},
	}
	if err = stackkitcommand.ModernLinkPreflight(receipt.Version, nodes); err != nil {
		var refusal *stackkitcommand.ModernLinkRefusal
		if errors.As(err, &refusal) {
			return nil, refuse(err, refusal.Reason, false, "", refusal.Servers...)
		}
		return nil, refuse(err, stackkitcommand.LinkReasonStackKitsUnavailable, false, "")
	}
	// A change that retires an application on the Cloud needs the removal
	// capability on both Guards: Home signs the grant, the Cloud removes with
	// it. Every outdated server is named before the first command.
	if change, changeErr := ModernChangeFromPayload(r.job.Snapshot().Payload); changeErr != nil {
		return nil, refuse(changeErr, stackkitcommand.LinkReasonFabricMismatch, false, "")
	} else if change != nil && change.RetiresOnCloud() {
		var outdated []string
		for _, agent := range []StackKitNodeAgent{homeAgent, cloudAgent} {
			if !slices.Contains(agent.StackKitCapabilities, stackkitcommand.MemberWorkloadRemovalCapability) {
				outdated = append(outdated, agent.ServerID)
			}
		}
		if len(outdated) > 0 {
			return nil, refuse(fmt.Errorf("%s: the Guard on server %s must be updated to remove an application from the Cloud server", stackkitcommand.LinkReasonGuardUpdateRequired, strings.Join(outdated, ", ")),
				stackkitcommand.LinkReasonGuardUpdateRequired, false, "", outdated...)
		}
	}
	if r.cfg.FederationBindingIssuer == nil {
		return nil, refuse(errors.New(stackkitcommand.LinkReasonIssuerUnavailable+": no inter-site link binding issuer is configured"), stackkitcommand.LinkReasonIssuerUnavailable, false, "")
	}
	address, ok := netip.Addr{}, false
	if r.cfg.StackKitServerPublicIPv4 != nil {
		if address, ok, err = r.cfg.StackKitServerPublicIPv4(ctx, r.actionReq.TenantID, r.actionReq.OwnerID, cloudAgent.ServerID); err != nil {
			return nil, refuse(fmt.Errorf("read the Modern Cloud server's public address: %w", err),
				stackkitcommand.LinkReasonCloudNoPublicAddress, true, modernCloudNodeRef, cloudAgent.ServerID)
		}
	}
	if !ok || !stackkitcommand.ValidLinkPeerAddress(address.String()) {
		return nil, refuse(errors.New(stackkitcommand.LinkReasonCloudNoPublicAddress+": the Cloud server has no directly routable public IPv4 address"),
			stackkitcommand.LinkReasonCloudNoPublicAddress, false, modernCloudNodeRef, cloudAgent.ServerID)
	}
	cloudFacts := cloudAgent.Facts
	if cloudFacts != nil {
		// The plan and the link name the same address of the Cloud server.
		copyFacts := *cloudFacts
		copyFacts.SiteAddress = address.String()
		cloudFacts = &copyFacts
	}
	return &modernRolloutSeam{
		Home:         modernNode{NodeRef: modernHomeNodeRef, AgentID: homeAgent.AgentID, ServerID: homeAgent.ServerID},
		Cloud:        modernNode{NodeRef: modernCloudNodeRef, AgentID: cloudAgent.AgentID, ServerID: cloudAgent.ServerID, Facts: cloudFacts},
		CloudAddress: address.String(), Issuer: r.cfg.FederationBindingIssuer,
		StackKitsVersion: receipt.Version, CandidateDigest: "sha256:" + receipt.ArchiveSHA256,
	}, nil
}

// isModernRollout reports a Modern Homelab rollout.
func isModernRollout(spec *core.UnifiedSpec) bool {
	return spec != nil && strings.EqualFold(strings.TrimSpace(spec.StackKit), "modern-homelab")
}

// admitModernRollout runs the Modern preflight (P0) once per job against the
// pinned release and keeps its seam. runPortGovernedLifecycle calls it before
// it admits listeners, so a refusal leaves the host, its inventory and the
// listener claims untouched and reserves no generation.
func (r *deployRollout) admitModernRollout(ctx context.Context) error {
	if r.modernSeam != nil || !isModernRollout(r.unifiedSpec) {
		return nil
	}
	seam, err := r.modernPreflight(ctx)
	if err != nil {
		recordModernLinkFailure(r.job, err)
		return err
	}
	job := r.job
	seam.Publish = func(record map[string]interface{}) {
		job.mutateResult(func(jobResult map[string]interface{}) { jobResult[ModernRolloutField] = record })
	}
	seam.Resume = modernRolloutResume(job)
	queue := r.q
	seam.Persist = func() error {
		// The record reaches the job store before a pin or a link can exist
		// on a node, so a deletion finds every link even after a crash.
		var syncer ExecutionSnapshotSyncFunc
		if queue != nil {
			syncer = queue.executionSnapshotSyncer()
		}
		if syncer == nil {
			return errors.New("the durable job record is not configured")
		}
		return syncer(ctx, job.Snapshot())
	}
	r.modernSeam = seam
	return nil
}

// modernRolloutResume is the record of the failed rollout an exact retry
// replaces. The orchestrator copied it from that validated source job of this
// tenant, stack and lease; it is admitted only when it names that source job.
// newModernAttempt then checks that it is the same rollout, and every carried
// phase is checked again on the node.
func modernRolloutResume(job *Job) *ModernRolloutCheckpoint {
	if job == nil {
		return nil
	}
	snapshot := job.Snapshot()
	record := modernCheckpointFromValue(snapshot.Payload[ModernRolloutResumeField])
	source := strings.TrimSpace(stringFromMap(snapshot.Payload, "rollout_retry_source_job_id"))
	if record == nil || source == "" || record.JobID != source ||
		stringFromMap(snapshot.Payload, "rollout_retry_kind") != "exact-existing-runtime" ||
		stringFromMap(snapshot.Payload, "rollout_retry_replacement_job_id") != snapshot.ID {
		return nil
	}
	return record
}

// modernPreflight resolves the pinned release and runs P0 against it. Every
// failure is a modernLinkError.
func (r *deployRollout) modernPreflight(ctx context.Context) (*modernRolloutSeam, error) {
	refuse := func(reason string, retryable bool, err error) error {
		return &modernLinkError{Phase: modernLinkPhasePreflight, Reason: reason, Retryable: retryable, Err: err}
	}
	if r.cfg == nil || r.actionReq.HomelabEnrollment == nil {
		return nil, refuse(stackkitcommand.LinkReasonNodeUnavailable, false, errors.New("the Modern rollout has no enrolled Home node"))
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, refuse(stackkitcommand.LinkReasonStackKitsUnavailable, true, fmt.Errorf("resolve the pinned StackKits release: %w", err))
	}
	if release == nil {
		return nil, refuse(stackkitcommand.LinkReasonStackKitsUnavailable, false, errors.New("pinned published StackKits release is not configured"))
	}
	return r.modernRolloutSeam(ctx, release.Receipt())
}

// recordModernLinkFailure adds modern_link to the deploy job result when a
// Modern rollout failed in its preflight, its link phase or an Apply the link
// classifier recognizes.
func recordModernLinkFailure(job *Job, err error) {
	var linkErr *modernLinkError
	if !errors.As(err, &linkErr) {
		return
	}
	job.mutateResult(func(jobResult map[string]interface{}) { jobResult["modern_link"] = linkErr.resultMap() })
}
