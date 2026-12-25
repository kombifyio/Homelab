//nolint:goconst // moved unchanged from deploy_handler.go; repeated field names predate the split
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

//nolint:gocyclo // moved unchanged from deploy_handler.go
func (r *deployRollout) runTypedStackKitApply(ctx context.Context) (map[string]interface{}, error) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.actionReq.HomelabEnrollment == nil {
		return nil, fmt.Errorf("typed StackKits deploy dispatcher is not configured")
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("pinned published StackKits release is not configured")
	}
	canonical, err := canonicalStackSpecFor(r.actionReq.StackSpecPath, r.unifiedSpec.StackKit, r.actionReq.StackName)
	if err != nil {
		return nil, err
	}
	workingDirectory := defaultStackKitNodeWorkspace
	stackName, domain, candidateSpec, err := stackKitInitFacts(canonical.Path)
	if err != nil {
		return nil, err
	}
	specPath := nodeStackSpecFilename(canonical.Path)
	boundSpecPath := ""
	if r.addressPrefix != "" {
		boundSpecPath = specPath
		specPath = "stack-spec.yaml"
	}
	var candidateDocument map[string]any
	if err := json.Unmarshal(candidateSpec, &candidateDocument); err != nil {
		return nil, err
	}
	baseRequest := StackKitLifecycleRequest{
		StackID:            r.job.TargetID,
		StackKitInstanceID: specv2.StackKitInstanceID(candidateDocument),
		TenantID:           r.actionReq.TenantID,
		OwnerID:            r.actionReq.OwnerID,
		OwnerEmail:         stackOwnerEmail(r.job, r.actionReq.OwnerID),
		AgentID:            r.actionReq.HomelabEnrollment.RuntimeAgentID,
		NodeRef:            PrimaryStackKitNodeRef(r.unifiedSpec.StackKit),
		OwnerApproved:      true,
		WorkingDirectory:   workingDirectory,
		SpecPath:           specPath,
		AddressPrefix:      r.addressPrefix,
		BoundSpecPath:      boundSpecPath,
		StackKit:           r.unifiedSpec.StackKit,
		StackName:          stackName,
		Domain:             domain,
		CandidateSpecJSON:  candidateSpec,
		// A fresh managed workspace has no current intent to compare-and-swap.
		// StackKits creates it atomically without this field and treats an exact
		// retry as already applied; a differing existing intent still fails
		// closed because replacement requires its current normalized hash.
		ExpectedSpecHash: "",
	}
	baseRequest.WikiInstallAdmission = stringFromInterface(r.job.Payload[ManagedWikiInstallAdmissionKey])
	nodeSpec := func(request StackKitLifecycleRequest) string {
		if request.BoundSpecPath != "" {
			return request.BoundSpecPath
		}
		return request.SpecPath
	}
	if err := r.bindModernChangeHomeIntent(ctx, &baseRequest); err != nil {
		return nil, err
	}
	if err := bindRolloutRetryCurrentIntent(r.job, &baseRequest, //nolint:govet // moved unchanged from deploy_handler.go
		r.actionReq.HomelabEnrollment.LeaseID, r.actionReq.HomelabEnrollment.ServerID); err != nil {
		return nil, err
	}
	if err := bindEarlierSettlements(ctx, r.cfg.StackKitLifecycle.PrivilegedRouteSettlements, r.job.ID, &baseRequest, *release); err != nil {
		return nil, err
	}
	bindRoutingAdditionalDomainsIntent(r.job, &baseRequest)
	homeRestore, err := r.pendingHomeRestore(ctx, &baseRequest, AddressedStackKitVersion(ctx, baseRequest.TenantID, baseRequest.AgentID, *release))
	if err != nil {
		return nil, err
	}
	// The bind may rebase a retry onto the node file its failed intent lives in.
	r.recordNodeSpecName(nodeSpec(baseRequest))
	var trustAdmission advancedTrustAdmission
	if issuer := r.cfg.AdvancedIssuer; issuer != nil {
		// Every managed deployment runs Advanced Mode from its first rollout:
		// the host must trust this installation's issuer before generation.
		baseRequest.AdvancedTrustBundle = issuer.TrustBundle()
		trustAdmission = func(ctx context.Context, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
			binding, admitErr := admitAdvancedTrustImport(ctx, issuer, baseRequest, stackName, command, result)
			if admitErr != nil {
				return admitErr
			}
			r.job.mutateResult(func(jobResult map[string]interface{}) { jobResult["advanced_trust"] = binding })
			return nil
		}
	}
	if isModernRollout(r.unifiedSpec) {
		// P0 ran before listener admission (runPortGovernedLifecycle); it is run here only
		// when nothing ran it, and it must have judged this release.
		if err := r.admitModernRollout(ctx); err != nil {
			return nil, err
		}
		if r.modernSeam.StackKitsVersion != release.Receipt().Version {
			return nil, fmt.Errorf("the Modern preflight judged StackKits %s, not the pinned %s", r.modernSeam.StackKitsVersion, release.Receipt().Version)
		}
		change, changeErr := ModernChangeFromPayload(r.job.Snapshot().Payload)
		if changeErr != nil {
			return nil, changeErr
		}
		r.modernSeam.Change = change
		baseRequest.modern = r.modernSeam
	}
	if managedInventoryKit(r.unifiedSpec.StackKit) {
		resolvedPlan, readErr := readManagedResolvedPlan(r.actionReq.UnifiedPath)
		if readErr != nil {
			return nil, readErr
		}
		inventory, delivery, buildErr := r.buildManagedStackKitInventory(ctx, resolvedPlan)
		if buildErr != nil {
			return nil, buildErr
		}
		baseRequest.InventoryJSON = inventory
		baseRequest.managedBackupDelivery = delivery
	}
	if baseRequest.modern == nil {
		signIn, signInErr := r.joinedAppSignIn(ctx, baseRequest)
		if signInErr != nil {
			return nil, signInErr
		}
		baseRequest.joinedAppSignIn = signIn
	}
	originCertificate, originErr := r.managedOriginCertificate(*release)
	if originErr != nil {
		return nil, &typedStackKitOperationError{Operation: originCertificateStep, CommandID: r.job.ID + "-oca", Err: originErr}
	}
	baseRequest.originCertificate = originCertificate
	baseRequest.ownServer = !r.managedRuntime
	started := time.Now()
	if homeRestore != nil {
		restoredSpec, err := r.restoreHome(ctx, *homeRestore, baseRequest, *release, trustAdmission)
		if err != nil {
			return nil, err
		}
		// From here on the home has one StackSpec, the one the copy brought. INIT
		// replaces it by its hash, so the sign-in key in it stays; the candidate
		// names the bound address already.
		baseRequest.SpecPath, baseRequest.BoundSpecPath, baseRequest.AddressPrefix = restoredSpec, "", ""
		r.recordNodeSpecName(restoredSpec)
	}
	budget := managedStackKitSequenceBudget(baseRequest.modern != nil, baseRequest.originCertificate != nil)
	result, err := runTypedStackKitApplySequenceWithBudget(ctx, r.cfg.StackKitLifecycle, r.cfg.StackKitCommander, r.job.ID, baseRequest, *release, budget, trustAdmission)
	if err != nil {
		r.job.mutateResult(func(jobResult map[string]interface{}) { copyRegistryOutcomes(jobResult, result) })
		recordModernLinkFailure(r.job, err)
		reason := "typed_stackkit_rollout_failed"
		var operationErr *typedStackKitOperationError
		if errors.As(err, &operationErr) {
			reason = operationErr.reasonCode()
			r.job.mutateResult(func(jobResult map[string]interface{}) {
				jobResult[typedStackKitRolloutFailureField] = typedStackKitRolloutFailure(operationErr, reason, release.Receipt().Version, time.Since(started))
			})
		}
		r.collectRuntimeDiagnostics(ctx, nil, r.actionReq, "stackkit_rollout", reason, time.Since(started), err)
		return result, err
	}
	if homeRestore != nil {
		if err := r.cfg.StackKitLifecycle.HomeRestore.Complete(ctx, *homeRestore); err != nil {
			return result, r.homeRestoreError(fmt.Errorf("record that the home runs again: %w", err))
		}
	}
	result = specv2.WithInitialCapacityFailures(result, r.job.Snapshot().Payload)
	// Later operator operations (verify, drift, backup, ...) must address the
	// StackSpec and kit this rollout applied, not the CLI default path.
	r.job.mutateResult(func(jobResult map[string]interface{}) {
		jobResult[StackKitRolloutBindingResultField] = stackKitRolloutBindingFor(baseRequest).Map()
		if id := stringFromInterface(result[appliedCommandResultField]); id != "" {
			jobResult[appliedCommandResultField] = id
		}
		// The applied-state record names the release whose Apply it took.
		jobResult[AppliedReleaseResultField] = result[AppliedReleaseResultField]
	})
	if baseRequest.privilegedRouteSettlement {
		// The server runs the owner's choice; from here on it is the stored
		// StackSpec. A rollout that cannot write that has not finished.
		if err := r.cfg.StackKitLifecycle.PrivilegedRouteSettlements.CommitPrivilegedRouteSettlement(ctx,
			baseRequest.TenantID, baseRequest.StackID, r.job.ID, stackKitRolloutBindingFor(baseRequest)); err != nil {
			return result, fmt.Errorf("save the settings the server applied: %w", err)
		}
	}
	return result, nil
}

// joinedAppSignIn binds the deploy to the homelab's Authority on another
// server, nil when the stack is the Authority or its homelab has none.
func (r *deployRollout) joinedAppSignIn(ctx context.Context, base StackKitLifecycleRequest) (*joinedAppSignIn, error) {
	resolve := r.cfg.StackKitLifecycle.JoinedAppSignIn
	if resolve == nil {
		return nil, nil
	}
	target, err := resolve(ctx, base.TenantID, base.OwnerID, base.StackID)
	if err != nil {
		return nil, &typedStackKitOperationError{Operation: StepJoinedAppSignIn, CommandID: r.job.ID + "-app-site", Err: fmt.Errorf("resolve the homelab's Authority: %w", err)}
	}
	if target == nil || target.AuthorityStackID == "" || target.AuthorityStackID == base.StackID {
		return nil, nil
	}
	tenant, authority := base.TenantID, target.AuthorityStackID
	return &joinedAppSignIn{
		target: *target,
		authorityRelease: func(ctx context.Context) (*stackkitrelease.Release, error) {
			return TargetStackKitReleaseForStack(ctx, tenant, authority)
		},
		progress: func(message string) {
			r.job.setStep(StepJoinedAppSignIn)
			r.q.UpdateProgress(r.job.ID, 60, message)
		},
		record: func(outcome map[string]interface{}) {
			r.job.mutateResult(func(result map[string]interface{}) { result[JoinedAppSignInResultField] = outcome })
		},
	}, nil
}

// typedStackKitRolloutFailureField records, on the job result, which typed
// operation ended a rollout.
const typedStackKitRolloutFailureField = "typed_stackkit_rollout"

func (e *typedStackKitOperationError) reasonCode() string {
	switch {
	case e.Stalled():
		return "typed_stackkit_" + e.Operation + "_stalled"
	case e.TimedOut():
		return "typed_stackkit_" + e.Operation + "_timeout"
	default:
		return "typed_stackkit_" + e.Operation + "_failed"
	}
}

func typedStackKitRolloutFailure(operationErr *typedStackKitOperationError, reason, release string, elapsed time.Duration) map[string]interface{} {
	failure := map[string]interface{}{
		"status":      "failed",
		"reason_code": reason,
		"operation":   operationErr.Operation,
		"command_id":  operationErr.CommandID,
		"release":     release,
		"elapsed_ms":  elapsed.Milliseconds(),
	}
	if operationErr.restartable() {
		failure["retryable"] = true
	}
	if operationErr.CompareAndSwapConflict() {
		failure["cas_conflict"] = true
	}
	if stall := operationErr.AgentStall; stall != nil {
		failure["last_owner"] = stall.Owner
		failure["last_position"] = stall.Position
		failure["last_total"] = stall.Total
		failure["idle_seconds"] = int64(stall.Idle / time.Second)
	}
	if typed := operationErr.Failure; typed.ReasonCode != "" {
		failure["stackkit_reason_code"] = typed.ReasonCode
		failure["retryable"] = typed.Retryable || operationErr.restartable()
		if !typed.RetryAfter.IsZero() {
			failure["retry_after"] = typed.RetryAfter.UTC().Format(time.RFC3339)
		}
	}
	return failure
}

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
		return nil, &OriginCertificateError{Stage: "configuration", Err: originca.ErrUnavailable}
	}
	if r.actionReq.RuntimeTarget == nil {
		return nil, &OriginCertificateError{Stage: "hostnames", Err: fmt.Errorf("managed rollout has no runtime target for its origin record")}
	}
	hosts, err := managedOriginCertificateHosts(r.routeHosts, firstNonEmpty(r.actionReq.RuntimeTarget.PublicIP, r.actionReq.RuntimeTarget.Host))
	if err != nil {
		return nil, &OriginCertificateError{Stage: "hostnames", Err: err}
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

// runTypedStackKitApplySequence preserves the StackKits lifecycle contract on
// the managed node. Init persists the canonical intent, generate resolves it
// and transactionally renders the authoritative ResolvedPlan and artifacts,
// plan inspects that exact generation, and only then may apply mutate the host.
// Control-plane artifacts live in a different filesystem and cannot substitute
// for this node-local generation boundary.
func runTypedStackKitApplySequence(ctx context.Context, sender StackKitCommandSender, jobID string, baseRequest StackKitLifecycleRequest, release stackkitrelease.Release) (map[string]interface{}, error) {
	return runTypedStackKitApplySequenceWithBudget(ctx, StackKitLifecycleConfig{}, sender, jobID, baseRequest, release, 0, nil)
}

// advancedTrustAdmission admits and records the host's trust-import evidence.
// A nil admission still requires evidence that pins the dispatched bundle.
type advancedTrustAdmission func(context.Context, *agentpb.StackKitCommand, *agentpb.StackKitResult) error

//nolint:gocyclo // moved unchanged from deploy_handler.go
func runTypedStackKitApplySequenceWithBudget(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, baseRequest StackKitLifecycleRequest, release stackkitrelease.Release, sequenceBudget time.Duration, admitTrust advancedTrustAdmission) (map[string]interface{}, error) {
	maxBudget := managedStackKitSequenceBudget(baseRequest.modern != nil, baseRequest.originCertificate != nil)
	if sequenceBudget <= 0 || sequenceBudget > maxBudget {
		sequenceBudget = maxBudget
	}
	if len(baseRequest.AdvancedTrustBundle) == 0 {
		// A managed rollout without an Advanced issuer would be a Standard-only
		// rollout. Refuse before init touches the host.
		return nil, &typedStackKitOperationError{
			Operation: StackKitLifecycleAdvancedTrustImport, CommandID: jobID + "-" + StackKitLifecycleAdvancedTrustImport,
			Err: fmt.Errorf("managed rollout requires the installation's Advanced trust bundle: %w", advancedissuer.ErrUnavailable),
		}
	}
	// Every managed deployment runs Advanced Mode: the node generates the
	// Terramate target from its first rollout so every later mutation is a
	// change set. StackKits change-set create needs a generated baseline and
	// apply needs a configured backup checkpoint, so the very first rollout
	// stays generate/plan/apply with the Terramate target. A release without
	// its Advanced operations catalog fails here before init touches the host.
	candidate, candidateErr := advancedGenerationCandidate(baseRequest.CandidateSpecJSON, release)
	if candidateErr != nil {
		return nil, &typedStackKitOperationError{Operation: StackKitLifecycleInit, CommandID: jobID + "-" + StackKitLifecycleInit, Err: candidateErr}
	}
	baseRequest.CandidateSpecJSON = candidate
	if err := ValidateManagedWikiExecution(ctx, lifecycle, baseRequest); err != nil {
		return nil, err
	}
	var attempt *modernAttempt
	if seam := baseRequest.modern; seam != nil {
		attempt = newModernAttempt(jobID, seam, release, candidate, baseRequest.InventoryJSON)
		seam.attempt = attempt
		// A later change retires its applications first, while every node
		// still holds the plan that applied them.
		if err := retireModernWorkloads(ctx, sender, jobID, baseRequest, release, attempt); err != nil {
			return nil, err
		}
	}
	const generationTarget = advancedGenerationTarget
	// Everything before apply, convergence waits and retries included, draws
	// from ONE shared deadline: what the sequence budget leaves after the apply
	// allowances. Apply and the Cloud node's apply run under the job context
	// with their own full budget, so no amount of pre-apply time can reduce
	// them; only a closer job deadline does.
	preApplyCtx, cancel := context.WithTimeout(ctx, sequenceBudget-managedStackKitApplyAllowances(baseRequest.modern != nil))
	defer cancel()
	// A Modern retry that carries Home's phase skips init, trust import,
	// generation and the origin certificate when Home still plans exactly the
	// plan the failed rollout recorded; otherwise every phase runs.
	nodePlanHash, homeCarried := "", false
	var carriedRelease *agentpb.StackKitReleasePin
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseHome) {
		attempt.show(modernPhaseHome)
		if planHash, planRelease, inspectErr := inspectModernHomePlan(preApplyCtx, sender, jobID, baseRequest, release); inspectErr == nil && planHash == carried.PlanHash {
			nodePlanHash, homeCarried, carriedRelease = planHash, true, planRelease
		} else {
			attempt.refuseResume(modernResumeHomePlan)
		}
	}
	var err error
	if !homeCarried {
		attempt.begin(modernPhaseHome)
		if nodePlanHash, err = runTypedStackKitPreApplySequence(preApplyCtx, lifecycle, sender, jobID, baseRequest, release, admitTrust); err != nil {
			return nil, err
		}
	}
	// ADR-0047: the managed kombify.me origin certificate is installed before
	// apply, which verifies TLS on the node. The node holds the key; only a CSR
	// and the public certificate cross the control plane. There is no ACME
	// fallback. A certificate that cannot be issued or installed does not stop
	// the stack: apply continues, public TLS is reported as a retryable
	// degraded component and the automatic repair installs it on this node.
	var originCertificate map[string]interface{}
	var degradedComponents []interface{}
	if baseRequest.originCertificate != nil && !homeCarried {
		originCertificate, err = baseRequest.originCertificate.run(preApplyCtx, sender, jobID, baseRequest, release)
		if err != nil {
			if preApplyCtx.Err() != nil {
				return nil, &typedStackKitOperationError{Operation: originCertificateStep, CommandID: jobID + "-oca", Err: err}
			}
			degradedComponents = append(degradedComponents, publicTLSDegradedComponent(err, baseRequest.originCertificate.hosts, publicTLSRepairScheduled))
			originCertificate, err = nil, nil //nolint:ineffassign // moved unchanged from deploy_handler.go
		}
	}
	var cloudNode *modernCloudNode
	if baseRequest.modern != nil {
		// The Cloud member is certified by Home before Home applies, so Home
		// never runs the Cloud node's local owners in-process.
		if cloudNode, nodePlanHash, err = bringUpModernCloudNode(preApplyCtx, sender, jobID, baseRequest, release, nodePlanHash, attempt); err != nil {
			return nil, err
		}
	}

	registryCtx := preApplyCtx
	if signIn := baseRequest.joinedAppSignIn; signIn != nil && baseRequest.modern == nil {
		// Nothing is applied on a joined server before the Authority
		// registered the sign-in of its applications. The Owner's approval can
		// take minutes, so what follows does not draw on the pre-apply deadline.
		if err := signIn.run(ctx, sender, jobID, baseRequest, release); err != nil {
			return nil, err
		}
		registryCtx = ctx
	}
	applyHome := func() (map[string]interface{}, error) {
		request := baseRequest
		request.Operation = StackKitLifecycleApply
		request.ExpectedSpecHash = ""
		if request.managedBackupDelivery != nil || request.modern != nil {
			// The node's own Inventory governs Apply: with the backup binding it
			// issued, and on a Modern Home node with the inter-site link binding
			// it adopted.
			request.InventoryJSON = nil
		}
		if request.BoundSpecPath != "" {
			request.SpecPath = request.BoundSpecPath
		}
		request, err = NormalizeStackKitLifecycleRequest(request)
		if err != nil {
			return nil, err
		}
		registryOutcome := map[string]interface{}{}
		if err := renewCustomerRegistryPull(registryCtx, lifecycle, jobID, request, release, registryOutcome); err != nil {
			return registryOutcome, err
		}
		// A home that already holds its registration applies without a new one,
		// so a failed renewal is reported and Apply decides.
		meRegistration, meErr := deliverMeRegistration(registryCtx, lifecycle, jobID, request, release)
		var dispatched *agentpb.StackKitCommand
		result, _, err := dispatchTypedStackKitOperation(ctx, sender, jobID, request, release, func(command *agentpb.StackKitCommand) {
			command.ExpectedPlanHash = nodePlanHash
			dispatched = command
		})
		if result == nil {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("typed StackKits apply result is missing")
		}
		normalized, normErr := normalizeStackKitLifecycleResult(request, result)
		if normErr != nil {
			if err != nil {
				return nil, err
			}
			return nil, normErr
		}
		normalized[StackKitModeField] = StackKitModeAdvanced
		normalized["generation_target"] = generationTarget
		if meErr != nil {
			if meRegistration == nil {
				meRegistration = map[string]interface{}{}
			}
			meRegistration["error"] = meErr.Error()
			if err != nil {
				err = fmt.Errorf("%w; the home's kombify.me registration was not delivered: %w", err, meErr)
			}
		}
		if meRegistration != nil {
			normalized[MeRegistrationResultField] = meRegistration
		}
		if originCertificate != nil {
			normalized[OriginCertificateResultField] = originCertificate
		}
		err = baseRequest.joinedAppSignIn.applied(normalized, err)
		if err != nil && strings.TrimSpace(stringFromInterface(normalized["status"])) == string(runtimeaction.StatusCompletedDegraded) {
			// StackKits exits non-zero while a unit is incomplete, but its ledger
			// says the core applied: the stack is usable and its degraded units are
			// named and retryable, so the rollout completes degraded.
			var hosts []string
			if baseRequest.originCertificate != nil {
				hosts = baseRequest.originCertificate.hosts
			}
			degradedComponents = appendApplyDegradedComponents(degradedComponents, normalized, hosts)
			err = nil
		}
		if len(degradedComponents) > 0 {
			normalized[DegradedComponentsResultField] = degradedComponents
			if status := strings.TrimSpace(stringFromInterface(normalized["status"])); status == "" || status == string(runtimeaction.StatusApplied) {
				normalized["status"] = string(runtimeaction.StatusCompletedDegraded)
			}
		}
		if err != nil {
			if baseRequest.modern != nil {
				err = modernNodeFailure(err, modernLinkPhaseApply, StackKitLifecycleApply, baseRequest.modern.Home, modernFailureRecognized)
			}
			return normalized, err
		}
		// Sending the command addressed it to the release this server runs.
		normalized[AppliedReleaseResultField] = appliedReleaseResult(dispatched.GetRelease())
		return normalized, nil
	}
	var normalized map[string]interface{}
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseHomeApply) &&
		carried.HomeApplyStatus != string(runtimeaction.StatusCompletedDegraded) {
		// The failed rollout applied Home under this same plan hash, which
		// Home still plans: the retry resumes after it. An Apply that left a
		// part incomplete runs again, because Verify needs its finished result.
		attempt.carry(modernPhaseHomeApply)
		normalized = map[string]interface{}{
			"status": attempt.snapshot().HomeApplyStatus, "operation": StackKitLifecycleApply, "plan_hash": nodePlanHash,
			"resumed_from_job_id": carried.JobID, StackKitModeField: StackKitModeAdvanced, "generation_target": generationTarget,
			// Home still holds that Apply's plan on the release it runs.
			AppliedReleaseResultField: appliedReleaseResult(carriedRelease),
		}
	} else {
		attempt.begin(modernPhaseHomeApply)
		if normalized, err = applyHome(); err != nil {
			// The bound tunnel addresses collide with a route Home gained since
			// they were chosen: the retry runs the link phase again, where Home
			// takes the next free /30 (S2b).
			var linkErr *modernLinkError
			if errors.As(err, &linkErr) && linkErr.Reason == stackkitcommand.LinkReasonAddressCollision {
				attempt.truncate(modernPhaseLink)
			}
			return normalized, err
		}
		status := stringFromInterface(normalized["status"])
		attempt.complete(modernPhaseHomeApply, func(record *ModernRolloutCheckpoint) { record.HomeApplyStatus = status })
	}
	if cloudNode != nil {
		attempt.begin(modernPhaseCloudApply)
		cloudRegistryRequest := cloudNode.request
		cloudRegistryRequest.CandidateSpecJSON = baseRequest.CandidateSpecJSON
		cloudRegistryRequest.WikiInstallAdmission = baseRequest.WikiInstallAdmission
		registryOutcome := map[string]interface{}{}
		if err := renewCustomerRegistryPull(ctx, lifecycle, jobID+"-cloud", cloudRegistryRequest, release, registryOutcome); err != nil {
			copyRegistryOutcomes(normalized, registryOutcome)
			return normalized, err
		}
		// The record names the Cloud's Apply only now, immediately before it
		// is sent: a rollout that stopped at the registry renewal installed
		// nothing there, and deletion must not wait for its result.
		attempt.note(func(record *ModernRolloutCheckpoint) { record.CloudApplyJob = record.JobID })
		if err := persistModernRecord(baseRequest.modern, modernLinkPhaseApply); err != nil {
			return normalized, err
		}
		cloudResult, cloudErr := cloudNode.apply(ctx, sender, jobID, release)
		if cloudResult != nil {
			normalized[modernCloudNodeApplyField] = cloudResult
		}
		if cloudErr != nil {
			return normalized, cloudErr
		}
		attempt.complete(modernPhaseCloudApply, nil)
	}
	return normalized, nil
}

// stackKitStepBackupTargetDelivery is the managed rollout's sealed delivery of
// the off-site backup target between its two generates.
const stackKitStepBackupTargetDelivery = "backup_target_delivery"

// runTypedStackKitPreApplySequence runs init, the Advanced trust import,
// the optional address bind, generate and plan, and returns the node-local
// plan hash that Apply must match.
//
//nolint:gocyclo // moved unchanged from deploy_handler.go
func runTypedStackKitPreApplySequence(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, baseRequest StackKitLifecycleRequest, release stackkitrelease.Release, admitTrust advancedTrustAdmission) (string, error) {
	if baseRequest.inspectCurrentIntent {
		request := baseRequest
		request.Operation = StackKitLifecyclePlan
		// Inspect the existing intent with its persisted inventory, before the
		// replacement's inventory or INIT can change the node's authority.
		request.InventoryJSON = nil
		request, err := NormalizeStackKitLifecycleRequest(request)
		if err != nil {
			return "", err
		}
		result, commandID, err := dispatchTypedStackKitOperation(ctx, sender, jobID+"-current-intent", request, release, nil)
		switch {
		case err != nil && baseRequest.privilegedRouteSettlement && currentIntentAwaitsPrivilegedRouteSettlement(err, baseRequest.CandidateSpecJSON):
			// The stored intent predates the owner opt-in rule and plans no
			// more. It has no normalized hash to compare; INIT runs without
			// one and StackKits replaces it only with the exact settlement of
			// the refused policies, which the owner approved at the route.
			baseRequest.ExpectedSpecHash = ""
		case len(baseRequest.earlierSettlements) > 0 && nodeAnsweredStackKitCommand(err):
			// An earlier rollout of the owner's choice may have replaced the
			// refused intent before it ended, so the node can plan, or not plan
			// for lack of the generation that follows. INIT decides: StackKits
			// accepts only the refused intent, this choice, or an earlier one.
			baseRequest.ExpectedSpecHash = ""
		case baseRequest.modern != nil && baseRequest.modern.Change != nil && nodeAnsweredStackKitCommand(err) && err != nil:
			// A change stopped between its INIT and its generation left an
			// intent that does not plan. INIT decides without a hash: it accepts
			// exactly the document the node holds and refuses any other.
			baseRequest.ExpectedSpecHash = ""
		case err != nil:
			return "", err
		case baseRequest.privilegedRouteSettlement:
			// The node's intent plans: it is no longer the legacy intent the
			// owner settled, so the settlement replaces nothing.
			return "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID,
				Err: errors.New("the node's StackSpec is no longer the saved intent this privileged route settlement was approved for")}
		default:
			_, specHash, err := typedStackKitPlanBinding(result, true)
			if err != nil {
				return "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID, Err: err}
			}
			if baseRequest.routingAdditionalDomains {
				baseline, baselineErr := stackkitcommand.CommittedBaselineSpec(result)
				if baselineErr != nil {
					return "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID,
						Err: fmt.Errorf("read current node StackSpec before adding domains: %w", baselineErr)}
				}
				if len(baseline) == 0 && lifecycle.SavedSpec != nil {
					baseline, baselineErr = lifecycle.SavedSpec(ctx, baseRequest, specHash)
					if baselineErr != nil {
						return "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID,
							Err: fmt.Errorf("read saved StackSpec for current node hash before adding domains: %w", baselineErr)}
					}
				}
				if len(baseline) == 0 {
					return "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID,
						Err: errors.New("cannot verify the node's current StackSpec before adding domains: neither the Guard plan receipt nor Homelab's saved setups contain the current spec hash")}
				}
				if err := requireOnlyRouteAddressesChanged(baseline, baseRequest.CandidateSpecJSON); err != nil {
					return "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID, Err: err}
				}
				baseRequest.CandidateSpecJSON, err = withSignInKeyOf(baseline, baseRequest.CandidateSpecJSON)
				if err != nil {
					return "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID,
						Err: fmt.Errorf("keep the home's sign-in key: %w", err)}
				}
			}
			baseRequest.ExpectedSpecHash = specHash
		}
	} else if baseRequest.ExpectedSpecHash == "" {
		// A rollout without a current node intent: let a node whose stack never
		// applied anything run the INIT on the release that authored the candidate.
		if err := admitFirstRolloutStackKitsRelease(ctx, jobID, baseRequest, release); err != nil {
			return "", &typedStackKitOperationError{Operation: StackKitLifecycleInit, CommandID: jobID + "-" + StackKitLifecycleInit, Err: err}
		}
	}
	nodePlanHash := ""
	operations := []string{StackKitLifecycleInit, StackKitLifecycleAdvancedTrustImport}
	if baseRequest.AddressPrefix != "" {
		operations = append(operations, StackKitLifecycleAddressBind)
	}
	operations = append(operations, StackKitLifecycleGenerate)
	if baseRequest.managedBackupDelivery != nil {
		// The documented sequence: generate with the channel-only Inventory,
		// import the node's custody from the sealed delivery, then generate
		// again. Nothing replaces the node's Inventory afterwards, so the binding
		// the node issued stays the one Apply and Plan see.
		operations = append(operations, stackKitStepBackupTargetDelivery, StackKitLifecycleGenerate)
	}
	operations = append(operations, StackKitLifecyclePlan)
	// Command IDs are unique per node: the steps after the custody import get
	// their own scope, so the second generate never reuses the first one's ID.
	commandScope := jobID
	for _, operation := range operations {
		if operation == stackKitStepBackupTargetDelivery {
			if _, err := deliverManagedBackupTarget(ctx, sender, jobID, baseRequest, release, baseRequest.managedBackupDelivery, StackKitLifecycleBackupTargetImport); err != nil {
				return "", err
			}
			baseRequest.InventoryJSON = nil
			commandScope = jobID + "-custodied"
			continue
		}
		request := baseRequest
		request.Operation = operation
		if operation != StackKitLifecycleInit {
			request.ExpectedSpecHash = ""
		} else if request.ExpectedSpecHash != "" || request.privilegedRouteSettlement || len(request.earlierSettlements) > 0 {
			// The node holds a setup already. A first INIT gets no key: the
			// server makes its own.
			var err error
			if request.CandidateSpecJSON, err = withHomeSignInKey(ctx, lifecycle, request, request.ExpectedSpecHash); err != nil {
				return "", err
			}
		}
		if operation != StackKitLifecycleInit && operation != StackKitLifecycleAdvancedTrustImport &&
			operation != StackKitLifecycleAddressBind && request.BoundSpecPath != "" {
			request.SpecPath = request.BoundSpecPath
		}
		request, err := NormalizeStackKitLifecycleRequest(request)
		if err != nil {
			return "", err
		}
		var dispatched *agentpb.StackKitCommand
		result, commandID, err := dispatchTypedStackKitOperation(ctx, sender, commandScope, request, release, func(command *agentpb.StackKitCommand) {
			dispatched = command
		})
		var refused *typedStackKitOperationError
		if operation == StackKitLifecycleInit && len(request.earlierSettlements) > 0 && errors.As(err, &refused) && refused.CompareAndSwapConflict() {
			result, commandID, err = initOverEarlierSettlement(ctx, lifecycle, sender, jobID, request, release, err)
		} else if operation == StackKitLifecycleInit && errors.As(err, &refused) && refused.CompareAndSwapConflict() {
			result, commandID, err = initOverSavedSetup(ctx, lifecycle, sender, jobID, request, release, result, commandID, err)
		}
		if err != nil {
			return "", err
		}
		switch operation {
		case StackKitLifecycleInit:
			if lifecycle.CommitSpecCanonical != nil {
				canonical, err := stackkitcommand.CommittedBaselineSpec(result)
				if err != nil {
					return "", err
				}
				// Bound to the setup the owner chose, not to the copy that
				// carries the home's sign-in key.
				committed := request
				committed.CandidateSpecJSON = baseRequest.CandidateSpecJSON
				if err := lifecycle.CommitSpecCanonical(ctx, committed, canonical); err != nil {
					return "", err
				}
			}
		case StackKitLifecycleAdvancedTrustImport:
			if admitErr := admitTypedAdvancedTrustImport(ctx, admitTrust, dispatched, result); admitErr != nil {
				return "", &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: admitErr}
			}
		case StackKitLifecyclePlan:
			// The node-local generation is authoritative for the node-local apply.
			// Controller generation includes controller-only inventory inputs and
			// therefore cannot be used as an equality gate for this workspace.
			nodePlanHash, err = typedStackKitPlanHash(result)
			if err != nil {
				return "", err
			}
		}
	}
	return nodePlanHash, nil
}

func admitTypedAdvancedTrustImport(ctx context.Context, admitTrust advancedTrustAdmission, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if _, err := stackkitcommand.ParseAdvancedTrustImportEvidence(command, result); err != nil {
		return err
	}
	if admitTrust == nil {
		return nil
	}
	return admitTrust(ctx, command, result)
}

const (
	typedStackKitRuntimePendingMaxAttempts   = 8
	typedStackKitRuntimePendingRetryInterval = 15 * time.Second
)

// typedStackKitRuntimePendingRetryDelay is the wait between convergence retries;
// tests shorten it.
var typedStackKitRuntimePendingRetryDelay = typedStackKitRuntimePendingRetryInterval

func dispatchTypedStackKitOperation(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	request StackKitLifecycleRequest,
	release stackkitrelease.Release,
	prepare func(*agentpb.StackKitCommand),
) (*agentpb.StackKitResult, string, error) {
	var lastID string
	var lastResult *agentpb.StackKitResult
	busyUntil := time.Now().Add(stackKitServerBusyWait)
	busyAttempts := 0
	for attempt := 1; attempt-busyAttempts <= typedStackKitRuntimePendingMaxAttempts; attempt++ {
		commandID := jobID + "-" + request.Operation
		if attempt > 1 {
			commandID = fmt.Sprintf("%s-%s-%d", jobID, request.Operation, attempt)
		}
		lastID = commandID
		command, err := stackKitLifecycleCommand(commandID, request, release)
		if err != nil {
			return nil, commandID, err
		}
		if prepare != nil {
			prepare(command)
		}
		bindBudget := bindManagedStackKitCommandBudget
		if request.ownServer {
			bindBudget = bindOwnServerStackKitCommandBudget
		}
		if err := bindBudget(ctx, command, request.Operation); err != nil { //nolint:govet // moved unchanged from deploy_handler.go
			return nil, commandID, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
		}
		result, err := sendStackKitCommandBoundedWithGraceForTenant(ctx, sender, request.TenantID, request.AgentID, command, managedStackKitResultGrace)
		if err != nil {
			return nil, commandID, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
		}
		if result == nil {
			return nil, commandID, fmt.Errorf("typed StackKits %s result is missing", request.Operation)
		}
		if result.Success {
			return result, commandID, nil
		}
		lastResult = result
		if stackKitServerBusy(result) {
			// The server's own work, usually its scheduled backup, holds the
			// lock the command takes before it changes anything: wait for it.
			if time.Now().Add(stackKitServerBusyPoll).Before(busyUntil) && waitForStackKitServer(ctx) == nil {
				busyAttempts++
				continue
			}
			return result, commandID, &typedStackKitOperationError{
				Operation: request.Operation, CommandID: commandID, ExitCode: result.ExitCode,
				Err: fmt.Errorf("%w: StackKits %s did not start, try again later", errStackKitServerBusy, request.Operation),
			}
		}
		if !stackKitRuntimeConvergencePending(result) || attempt-busyAttempts == typedStackKitRuntimePendingMaxAttempts {
			err := fmt.Errorf("StackKits %s failed with exit code %d: %s", request.Operation, result.ExitCode, strings.TrimSpace(result.Stderr))
			return result, commandID, &typedStackKitOperationError{
				Operation: request.Operation, CommandID: commandID, Err: err,
				AgentTimedOut: stackKitResultTimedOut(result), AgentStall: stackKitResultStall(result),
				Failure: typedStackKitFailureFromResult(result), ExitCode: result.ExitCode,
			}
		}
		if waitErr := waitForTypedStackKitRuntimeRetry(ctx); waitErr != nil {
			err := fmt.Errorf("StackKits %s failed with exit code %d: %s", request.Operation, result.ExitCode, strings.TrimSpace(result.Stderr))
			return result, commandID, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
		}
	}
	return lastResult, lastID, fmt.Errorf("typed StackKits %s exhausted runtime-convergence retries", request.Operation)
}

// stackKitRuntimeConvergencePending recognizes a Guard that did not run the
// command because its server is still catching up: its runtime is not ready, or
// it runs another StackKits release than the command names because it has not
// reported its own yet. Both pass within a minute or two, and the command sent
// again is addressed to what the server reports by then.
func stackKitRuntimeConvergencePending(result *agentpb.StackKitResult) bool {
	if result == nil || result.Success {
		return false
	}
	stderr := strings.ToLower(result.Stderr)
	return strings.Contains(stderr, "runtime convergence is pending") ||
		strings.Contains(stderr, "command release does not match the locally verified release")
}

func waitForTypedStackKitRuntimeRetry(ctx context.Context) error {
	delay := typedStackKitRuntimePendingRetryDelay
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func bindManagedStackKitCommandBudget(ctx context.Context, command *agentpb.StackKitCommand, operation string) error {
	if command == nil {
		return errors.New("typed StackKits command is required")
	}
	budget := managedStackKitOperationTimeout(operation)
	if copyBudget := relayCopyBudget(command); copyBudget > 0 {
		budget = copyBudget
	}
	if waitsForOwnerStepUp(command.HandoffStep) {
		// The shared pre-apply cap ends before the Owner's five minutes do.
		budget = identityJoinStepUpTimeout
	}
	return bindStackKitCommandBudget(ctx, command, budget)
}

// bindOwnServerStackKitCommandBudget differs from the managed budget only for
// Apply, the one command that downloads the images of the home.
func bindOwnServerStackKitCommandBudget(ctx context.Context, command *agentpb.StackKitCommand, operation string) error {
	if command == nil || operation != StackKitLifecycleApply {
		return bindManagedStackKitCommandBudget(ctx, command, operation)
	}
	return bindStackKitCommandBudget(ctx, command, ownServerStackKitApplyBudget)
}

func bindStackKitCommandBudget(ctx context.Context, command *agentpb.StackKitCommand, budget time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline) - managedStackKitResultGrace
		if remaining <= 0 {
			return context.DeadlineExceeded
		}
		if remaining < budget {
			budget = remaining
		}
	}
	seconds := clampInt64ToInt32(int64(budget / time.Second))
	if seconds < 1 {
		seconds = 1
	}
	command.TimeoutSeconds = seconds
	return nil
}

type typedStackKitOperationError struct {
	Operation     string
	CommandID     string
	Err           error
	AgentTimedOut bool
	// ExitCode is the exit code of a failed command the node returned; zero
	// when no command result exists.
	ExitCode int32
	// AgentStall is set when the node ended the command because its apply
	// stopped reporting progress. That is not a timeout: the budget was not
	// used up, the run went silent.
	AgentStall *stackkitcommand.ApplyStall
	// Failure is the closed StackKits recovery fact, when the command
	// reported one.
	Failure typedStackKitFailure
}

// IsStackKitIntentConflictText reports that text carries StackKits' refusal to
// replace a node intent because the expected hash does not match it. The CLI
// (v0.58 to v0.61) prints the cause text of stackspecintent, not its code,
// wrapped by init as "...Review the current intent, then retry with
// --expected-spec-hash"; the codes are matched for a CLI that prints them.
func IsStackKitIntentConflictText(text string) bool {
	text = strings.ToLower(text)
	for _, marker := range []string{
		"expected_spec_hash does not match current cue-normalized intent",
		"expected_spec_hash is required to replace existing stackspec v2 intent",
		"compare-and-swap-conflict", "compare-and-swap-required",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// CompareAndSwapConflict reports that StackKits refused the INIT because the
// node's intent differs from the hash the caller bound (its own message asks a
// person to review the current intent).
func (e *typedStackKitOperationError) CompareAndSwapConflict() bool {
	if e == nil {
		return false
	}
	return (e.Err != nil && IsStackKitIntentConflictText(e.Err.Error())) || strings.Contains(e.Failure.ReasonCode, "compare_and_swap")
}

// Stalled reports that the node ended the command because it went silent.
func (e *typedStackKitOperationError) Stalled() bool { return e.AgentStall != nil }

// stackKitResultStall reads the stall a node reported in a failed command.
func stackKitResultStall(result *agentpb.StackKitResult) *stackkitcommand.ApplyStall {
	if result == nil || result.Success {
		return nil
	}
	if stall, ok := stackkitcommand.ParseApplyStall(result.Stderr); ok {
		return &stall
	}
	return nil
}

func (e *typedStackKitOperationError) TimedOut() bool {
	return e.AgentTimedOut || errors.Is(e.Err, context.DeadlineExceeded)
}

// commandInterrupted reports that the server restarted or lost power while it
// ran the command. Its Guard then settles the command without a result.
func commandInterrupted(err error) bool {
	return err != nil && (strings.Contains(err.Error(), unwindResolvedNotApplied) || strings.Contains(err.Error(), unwindResolvedConverged))
}

// restartable reports that the next setup sends the command again and can
// finish: it ended on the clock, was interrupted, or left parts to reconcile,
// which is what a new Apply does.
func (e *typedStackKitOperationError) restartable() bool {
	return e.TimedOut() || e.Stalled() || commandInterrupted(e.Err) ||
		strings.Contains(e.Error(), "product Apply requires reconciliation")
}

func stackKitResultTimedOut(result *agentpb.StackKitResult) bool {
	if result == nil || result.Success {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(result.Stderr))
	return strings.Contains(message, "stackkits command timed out") && strings.Contains(message, "context deadline exceeded")
}

func typedStackKitPlanHash(result *agentpb.StackKitResult) (string, error) {
	planHash, _, err := typedStackKitPlanBinding(result, false)
	return planHash, err
}

//nolint:gocyclo // moved unchanged from deploy_handler.go
func typedStackKitPlanBinding(result *agentpb.StackKitResult, requireSpecHash bool) (string, string, error) {
	var commandResult struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			Output string `json:"output"`
		} `json:"data"`
	}
	if result == nil || len(result.CommandResultJson) == 0 || json.Unmarshal(result.CommandResultJson, &commandResult) != nil {
		return "", "", errors.New("typed StackKits plan result is not a valid command receipt")
	}
	if commandResult.SchemaVersion != "stackkit.command-result/v1" || commandResult.Command != "stackkit plan" || commandResult.Status != "success" || strings.TrimSpace(commandResult.Data.Output) == "" {
		return "", "", errors.New("typed StackKits plan command receipt identity or status is invalid")
	}
	var inspection struct {
		APIVersion      string `json:"apiVersion"`
		Kind            string `json:"kind"`
		VerifiedPhase   string `json:"verifiedPhase"`
		ExecutorInvoked bool   `json:"executorInvoked"`
		Binding         struct {
			PlanHash string `json:"planHash"`
			SpecHash string `json:"specHash"`
		} `json:"binding"`
		Readiness struct {
			Generation struct {
				Status   string   `json:"status"`
				Blockers []string `json:"blockers"`
			} `json:"generation"`
		} `json:"readiness"`
	}
	if err := json.Unmarshal([]byte(commandResult.Data.Output), &inspection); err != nil {
		return "", "", fmt.Errorf("decode typed StackKits plan inspection: %w", err)
	}
	inspection.Binding.PlanHash = strings.TrimSpace(inspection.Binding.PlanHash)
	inspection.Binding.SpecHash = strings.TrimSpace(inspection.Binding.SpecHash)
	if inspection.APIVersion != "stackkit.plan-inspection/v1" || inspection.Kind != "PlanInspection" ||
		inspection.VerifiedPhase != "generation" || inspection.ExecutorInvoked ||
		inspection.Readiness.Generation.Status != "ready" || len(inspection.Readiness.Generation.Blockers) != 0 ||
		!resolvedPlanHashPattern.MatchString(inspection.Binding.PlanHash) ||
		(requireSpecHash && !resolvedPlanHashPattern.MatchString(inspection.Binding.SpecHash)) {
		return "", "", errors.New("typed StackKits node-local plan is not a ready canonical ResolvedPlan generation")
	}
	return inspection.Binding.PlanHash, inspection.Binding.SpecHash, nil
}

func (r *deployRollout) runTypedStackKitVerify(ctx context.Context) (map[string]interface{}, error) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.actionReq.HomelabEnrollment == nil {
		return nil, fmt.Errorf("typed StackKits verify dispatcher is not configured")
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("pinned published StackKits release is not configured")
	}
	nodeSpec, err := r.nodeSpecFile()
	if err != nil {
		return nil, err
	}
	return r.runTypedStackKitNodeVerify(ctx, *release, r.actionReq.HomelabEnrollment.RuntimeAgentID, PrimaryStackKitNodeRef(r.unifiedSpec.StackKit), nodeSpec, r.job.ID+"-verify")
}

// runModernVerify verifies both nodes of a Modern Homelab live, each bound to
// the plan the rollout applied (design 5.1 step 6). Success needs the full
// link evidence of both sides; it returns the Cloud member's sign-in state.
func (r *deployRollout) runModernVerify(ctx context.Context, record ModernRolloutCheckpoint) (map[string]interface{}, string, error) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.modernSeam == nil || r.actionReq.HomelabEnrollment == nil {
		return nil, "", fmt.Errorf("typed StackKits Modern verify dispatcher is not configured")
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, "", err
	}
	if release == nil {
		return nil, "", fmt.Errorf("pinned published StackKits release is not configured")
	}
	if record.Binding == nil || strings.TrimSpace(record.Binding.FabricRef) == "" {
		return nil, "", fmt.Errorf("the Modern rollout record carries no link binding to verify against")
	}
	planHash, fabricRef := record.PlanHash, record.Binding.FabricRef
	nodeSpec, err := r.nodeSpecFile()
	if err != nil {
		return nil, "", err
	}
	home, _, err := r.runModernNodeVerify(ctx, *release, r.actionReq.HomelabEnrollment.RuntimeAgentID, PrimaryStackKitNodeRef(r.unifiedSpec.StackKit), nodeSpec, r.job.ID+"-verify", planHash, fabricRef, "home", r.modernSeam.Home)
	if err != nil {
		return home, "", err
	}
	cloud, identity, err := r.runModernNodeVerify(ctx, *release, r.modernSeam.Cloud.AgentID, modernCloudNodeRef, defaultStackKitSpecPath, r.job.ID+"-cloud-verify", planHash, fabricRef, "cloud", r.modernSeam.Cloud)
	home["modern_cloud_node_verify"] = cloud
	if err != nil {
		return home, "", err
	}
	return home, identity, nil
}

func (r *deployRollout) runModernNodeVerify(ctx context.Context, release stackkitrelease.Release, agentID, nodeRef, specPath, commandID, planHash, fabricRef, siteKind string, node modernNode) (map[string]interface{}, string, error) {
	fail := func(err error) error {
		return modernNodeFailure(err, modernLinkPhaseVerify, StackKitLifecycleVerify, node, modernFailureRecognized)
	}
	request, command, err := r.typedStackKitNodeVerifyCommand(release, agentID, nodeRef, specPath, commandID)
	if err != nil {
		return nil, "", err
	}
	command.ExpectedPlanHash = planHash
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, "", fmt.Errorf("build bound %s verify: %w", siteKind, err)
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, r.cfg.StackKitCommander, request.TenantID, request.AgentID, command)
	if err != nil {
		return nil, "", fail(fmt.Errorf("typed StackKits verify dispatch failed: %w", err))
	}
	normalized, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return nil, "", fail(err)
	}
	evidence, err := stackkitcommand.ParseModernVerify(command, result, siteKind, fabricRef)
	if err != nil {
		normalized["status"] = string(runtimeaction.StatusFailed)
		return normalized, "", fail(err)
	}
	// What the strict check proved, not a default.
	normalized["status"] = string(runtimeaction.StatusVerified)
	normalized["expected_plan_hash"] = planHash
	return normalized, evidence.MemberIdentity, nil
}

func (r *deployRollout) typedStackKitNodeVerifyCommand(release stackkitrelease.Release, agentID, nodeRef, specPath, commandID string) (StackKitLifecycleRequest, *agentpb.StackKitCommand, error) {
	request, err := NormalizeStackKitLifecycleRequest(StackKitLifecycleRequest{
		StackID:          r.job.TargetID,
		TenantID:         r.actionReq.TenantID,
		OwnerID:          r.actionReq.OwnerID,
		AgentID:          agentID,
		NodeRef:          nodeRef,
		Operation:        StackKitLifecycleVerify,
		WorkingDirectory: defaultStackKitNodeWorkspace,
		SpecPath:         specPath,
		StackKit:         r.unifiedSpec.StackKit,
	})
	if err != nil {
		return StackKitLifecycleRequest{}, nil, err
	}
	command, err := stackKitLifecycleCommand(commandID, request, release)
	if err != nil {
		return StackKitLifecycleRequest{}, nil, err
	}
	return request, command, nil
}

func (r *deployRollout) runTypedStackKitNodeVerify(ctx context.Context, release stackkitrelease.Release, agentID, nodeRef, specPath, commandID string) (map[string]interface{}, error) {
	request, command, err := r.typedStackKitNodeVerifyCommand(release, agentID, nodeRef, specPath, commandID)
	if err != nil {
		return nil, err
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, r.cfg.StackKitCommander, request.TenantID, request.AgentID, command)
	if err != nil {
		return nil, fmt.Errorf("typed StackKits verify dispatch failed: %w", err)
	}
	normalized, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return nil, err
	}
	if !result.Success {
		return normalized, fmt.Errorf("StackKits verify failed with exit code %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return normalized, nil
}

func stackKitInitFacts(specPath string) (string, string, []byte, error) {
	file, err := os.Open(filepath.Clean(specPath))
	if err != nil {
		return "", "", nil, fmt.Errorf("open canonical StackSpec for init: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > stackkitcommand.MaxInitCandidateBytes {
		return "", "", nil, fmt.Errorf("init candidate must be a bounded regular StackSpec")
	}
	canonical, err := io.ReadAll(io.LimitReader(file, stackkitcommand.MaxInitCandidateBytes+1))
	if err != nil || len(canonical) > stackkitcommand.MaxInitCandidateBytes {
		return "", "", nil, fmt.Errorf("read canonical StackSpec within init candidate limit")
	}
	document, err := decodeStackSpecDocument(canonical)
	if err != nil {
		return "", "", nil, err
	}
	if !json.Valid(canonical) {
		canonical, err = json.Marshal(document)
		if err != nil {
			return "", "", nil, fmt.Errorf("encode approved StackSpec for typed init: %w", err)
		}
	}
	metadata := mapFromInterface(document["metadata"])
	name := strings.TrimSpace(stringFromInterface(metadata["name"]))
	network := mapFromInterface(document["network"])
	domainConfig := mapFromInterface(network["domain"])
	domain := strings.TrimSpace(stringFromInterface(domainConfig["base"]))
	if name == "" {
		return "", "", nil, fmt.Errorf("canonical StackSpec metadata.name is required for init")
	}
	return name, domain, canonical, nil
}

// nodeAnsweredStackKitCommand reports a command the node ran to an end, with
// or without success. A node that was not reached proves nothing about its
// StackSpec.
func nodeAnsweredStackKitCommand(err error) bool {
	var failed *typedStackKitOperationError
	return err == nil || (errors.As(err, &failed) && failed.ExitCode != 0)
}

// initOverEarlierSettlement repeats a settlement's INIT on a node that already
// holds another choice: an earlier rollout ended after its INIT. StackKits
// replaces a document only by its current hash, and it accepts a repeated INIT
// of exactly the document it holds. So each choice sent before is offered until
// the node recognizes its own, whose revision then lets the new one replace it. A
// node that holds none of them keeps what it has.
func initOverEarlierSettlement(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release, refused error) (*agentpb.StackKitResult, string, error) {
	for index := len(request.earlierSettlements) - 1; index >= 0; index-- {
		held := request
		held.CandidateSpecJSON = request.earlierSettlements[index]
		var err error
		if held.CandidateSpecJSON, err = withHomeSignInKey(ctx, lifecycle, held, ""); err != nil {
			return nil, jobID + "-" + StackKitLifecycleInit, err
		}
		result, _, err := dispatchTypedStackKitOperation(ctx, sender, fmt.Sprintf("%s-earlier-choice-%d", jobID, index+1), held, release, nil)
		if err != nil {
			var failed *typedStackKitOperationError
			if errors.As(err, &failed) && failed.CompareAndSwapConflict() {
				continue
			}
			return nil, jobID + "-" + StackKitLifecycleInit, err
		}
		request.ExpectedSpecHash = strings.TrimSpace(result.GetWorkspaceRevision())
		if !ValidRolloutRetryCurrentSpecHash(request.ExpectedSpecHash) {
			break
		}
		saved, err := stackkitcommand.CommittedBaselineSpec(result)
		if err == nil {
			request.CandidateSpecJSON, err = withSignInKeyOf(saved, request.CandidateSpecJSON)
		}
		if err != nil {
			return nil, jobID + "-" + StackKitLifecycleInit, fmt.Errorf("keep the home's sign-in key: %w", err)
		}
		return dispatchTypedStackKitOperation(ctx, sender, jobID+"-over-earlier-choice", request, release, nil)
	}
	return nil, jobID + "-" + StackKitLifecycleInit, refused
}

// stackKitCurrentSpecHashPattern reads the normalized hash of the document the
// node holds, which StackKits names when it refuses to replace it.
var stackKitCurrentSpecHashPattern = regexp.MustCompile(`current spec hash: (sha256:[a-f0-9]{64})`)

// initOverSavedSetup repeats an INIT over the setup an earlier rollout of this
// homelab left on the node. A rollout that stopped after its INIT, or whose
// last check failed, leaves the homelab not running; the next one may carry a
// changed setup, and StackKits replaces a document only by its current hash.
// The node names that hash. It counts only when this homelab saved exactly
// that document, or the node's own copy proves to be a saved setup bound to
// the home's address: a setup somebody else wrote stays, and the refusal with it.
func initOverSavedSetup(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release, result *agentpb.StackKitResult, commandID string, refused error) (*agentpb.StackKitResult, string, error) {
	if lifecycle.SavedSpec == nil || request.ExpectedSpecHash != "" || request.modern != nil ||
		request.privilegedRouteSettlement || request.AddressPrefix != "" || request.BoundSpecPath != "" {
		return result, commandID, refused
	}
	current := stackKitCurrentSpecHashPattern.FindStringSubmatch(refused.Error())
	if current == nil {
		return result, commandID, refused
	}
	saved, err := lifecycle.SavedSpec(ctx, request, current[1])
	if err != nil {
		return result, commandID, fmt.Errorf("%w; the saved setups of this homelab cannot be read: %w", refused, err)
	}
	if saved == nil {
		if saved, err = savedSetupAtNodeAddress(ctx, lifecycle, sender, jobID, request, release, current[1]); err != nil {
			return result, commandID, fmt.Errorf("%w; the setup on the server cannot be compared with the saved ones: %w", refused, err)
		}
	}
	if saved == nil {
		return result, commandID, refused
	}
	if request.CandidateSpecJSON, err = withSignInKeyOf(saved, request.CandidateSpecJSON); err != nil {
		return result, commandID, fmt.Errorf("%w; the home's sign-in key cannot be kept: %w", refused, err)
	}
	request.ExpectedSpecHash = current[1]
	return dispatchTypedStackKitOperation(ctx, sender, jobID+"-over-saved-setup", request, release, nil)
}

// savedSetupAtNodeAddress reads the document the node holds and returns it when
// it is a setup this homelab saved, bound to the address the candidate names
// too. A read-only PLAN reports the document; it has to be the one whose hash
// refused the INIT. Nil means the document is not known here.
func savedSetupAtNodeAddress(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release, specHash string) ([]byte, error) {
	if lifecycle.SavedSetupAtAddress == nil {
		return nil, nil
	}
	inspect := request
	inspect.Operation = StackKitLifecyclePlan
	// The node's own Inventory: the rollout's belongs to the replacement.
	inspect.InventoryJSON = nil
	inspect, err := NormalizeStackKitLifecycleRequest(inspect)
	if err != nil {
		return nil, err
	}
	result, _, err := dispatchTypedStackKitOperation(ctx, sender, jobID+"-saved-setup", inspect, release, nil)
	if err != nil {
		return nil, err
	}
	_, planned, err := typedStackKitPlanBinding(result, true)
	if err != nil {
		return nil, err
	}
	held, err := stackkitcommand.CommittedBaselineSpec(result)
	if err != nil || len(held) == 0 || planned != specHash {
		return nil, err
	}
	var node, candidate map[string]any
	if err := json.Unmarshal(held, &node); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(request.CandidateSpecJSON, &candidate); err != nil {
		return nil, err
	}
	if !specv2.SameDomain(candidate, node) {
		return nil, nil
	}
	known, err := lifecycle.SavedSetupAtAddress(ctx, request, held)
	if err != nil || !known {
		return nil, err
	}
	return held, nil
}

// bindRoutingAdditionalDomainsIntent enables current-intent PLAN inspection
// for exact-routing rollouts that add custom domains beside an already set-up
// single-document home (platform-do1401). Split-prefix homes keep no CAS
// replacement.
func bindRoutingAdditionalDomainsIntent(job *Job, request *StackKitLifecycleRequest) {
	if job == nil || request == nil || request.ExpectedSpecHash != "" || request.modern != nil ||
		request.privilegedRouteSettlement || request.AddressPrefix != "" || request.BoundSpecPath != "" {
		return
	}
	_, exact, err := routingBindingFromJob(job)
	if err != nil || !exact {
		return
	}
	if len(routingAdditionalDomainsFromJob(job)) == 0 {
		return
	}
	request.inspectCurrentIntent = true
	request.routingAdditionalDomains = true
}

func routingAdditionalDomainsFromJob(job *Job) []string {
	if job == nil {
		return nil
	}
	raw, ok := job.Result["routing_additional_domains"]
	if !ok || raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case []string:
		return typed
	case []interface{}:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s := strings.TrimSpace(stringFromInterface(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		return splitMetadataList(typed)
	default:
		return nil
	}
}

// requireOnlyRouteAddressesChanged refuses an additional-domain replacement if
// the node's current StackSpec differs from the candidate outside
// routes.*.addresses (and identity.signInOwnerKey, which is preserved from the
// node) and StackKits CUE normalization defaults (such as
// observability.agentBudget or access.*.ownerRemoteOptIn: false). This prevents
// overwriting foreign edits on the node while still admitting unedited unbound
// custom-domain homes whose stored document was CUE-normalized on the node.
func requireOnlyRouteAddressesChanged(baseline, candidate []byte) error {
	var baseDoc, candDoc map[string]any
	if err := json.Unmarshal(baseline, &baseDoc); err != nil {
		return fmt.Errorf("decode current node StackSpec: %w", err)
	}
	if err := json.Unmarshal(candidate, &candDoc); err != nil {
		return fmt.Errorf("decode candidate StackSpec: %w", err)
	}
	if !specv2.SameSetupBesidesRouteAddresses(candDoc, baseDoc) {
		return errors.New("the node's StackSpec differs outside routes.*.addresses; refusing to overwrite unrelated changes while adding a domain")
	}
	return nil
}

// currentIntentAwaitsPrivilegedRouteSettlement reports a current-intent plan
// that stopped only because the stored intent keeps a privileged access
// policy reachable without the owner opt-in, while the rollout carries a
// candidate that settles every policy the node named.
func currentIntentAwaitsPrivilegedRouteSettlement(err error, candidateJSON []byte) bool {
	var failed *typedStackKitOperationError
	if !errors.As(err, &failed) || failed.Failure.ReasonCode != stackKitReasonPrivilegedRouteOwnerDecision || len(failed.Failure.AccessPolicyRefs) == 0 || len(candidateJSON) == 0 {
		return false
	}
	var candidate map[string]any
	if json.Unmarshal(candidateJSON, &candidate) != nil {
		return false
	}
	access, _ := candidate["access"].(map[string]any)
	for _, ref := range failed.Failure.AccessPolicyRefs {
		policy, _ := access[ref].(map[string]any)
		if policy == nil || (policy["exposure"] != "local-only" && policy["ownerRemoteOptIn"] != true) {
			return false
		}
	}
	return true
}
