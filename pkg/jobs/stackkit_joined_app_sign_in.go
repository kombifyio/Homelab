package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Applications with their own sign-in on a joined server (plan:
// docs/plans/homelab-joined-app-sign-in.md). A joined server runs no Pocket
// ID, so before its Apply the Authority registers the applications of its
// generated plan: the joined server signs the list, the Owner approves exactly
// that list with a passkey step-up in the Authority's Hub (Homelab cannot and
// never answers it), and the joined server binds the sealed answer. Homelab
// reads only the list's public claims and carries the documents; nothing is
// applied before the clients are bound.
const (
	// JoinedAppSignInResultField is the secret-free outcome in the job result
	// and, carried forward, in the stack's runtime summary.
	JoinedAppSignInResultField = "joined_app_sign_in"
	// StepJoinedAppSignIn is the deploy step while the steps run.
	StepJoinedAppSignIn = "joined_app_sign_in"

	JoinedAppSignInNeedsStackKitsUpdate = "application_sign_in_needs_stackkits_update"
	JoinedAppSignInNeedsGuardUpdate     = "application_sign_in_needs_guard_update"
	JoinedAppSignInNotApproved          = "application_sign_in_not_approved"
	JoinedAppSignInAuthorityUnreachable = "application_sign_in_authority_unreachable"
	JoinedAppSignInFailed               = "application_sign_in_failed"

	joinedAppSignInBound    = "bound"
	joinedAppSignInAwaiting = "awaiting_approval"
)

// JoinedAppSignInTarget is the homelab's Authority for a joined server's
// deploy, with what Homelab recorded at the server's last bind.
type JoinedAppSignInTarget struct {
	AuthorityStackID   string
	AuthorityOrigin    string
	AuthorityLocalOnly bool
	AuthorityDeparted  bool
	// AuthorityNode resolves the Authority's server. It is called only when
	// the Authority must register something: a deploy that asks it for nothing
	// does not depend on it.
	AuthorityNode func(context.Context) (HomelabIdentityJoinNode, error)
	// Recorded is the joined_app_sign_in summary of the last bind, nil when
	// none is known.
	Recorded map[string]interface{}
}

// JoinedAppSignInResolver returns the Authority of the stack's homelab, or nil
// when the stack is the Authority itself, the homelab has none or the stack
// belongs to no homelab.
type JoinedAppSignInResolver func(ctx context.Context, tenantID, ownerID, stackID string) (*JoinedAppSignInTarget, error)

// joinedAppSignIn runs the steps inside one deploy.
type joinedAppSignIn struct {
	target JoinedAppSignInTarget
	// authorityRelease resolves the Authority's StackKits release.
	authorityRelease func(context.Context) (*stackkitrelease.Release, error)
	progress         func(message string)
	record           func(map[string]interface{})
	// guardOutdated: this server's Guard cannot run the request step, so the
	// deploy went on without it; see applied.
	guardOutdated bool
}

// stackKitApplicationSignInNeedsAuthority is the reason StackKits gives when
// Apply meets an application the Authority has not registered. An Apply whose
// core ran reports it only as the failure text of that application's unit
// (internal/localowner applicationSignInRefused).
const (
	stackKitApplicationSignInNeedsAuthority = "application_sign_in_needs_authority"
	stackKitApplicationSignInMissingText    = "Authority has not registered its current addresses for this joined server"
)

// applied reads the Apply result, before a degraded Apply counts as completed.
// When StackKits refused an application the Authority has not registered, what
// Homelab recorded as bound is wrong: the record is dropped and the next deploy
// asks the Authority again. The application's unit then carries the reason, and
// the Guard update when only this server's Guard could not ask.
func (s *joinedAppSignIn) applied(result map[string]interface{}, err error) error {
	if s == nil || err == nil {
		return err
	}
	reason := stackKitApplicationSignInNeedsAuthority
	if s.guardOutdated {
		reason = JoinedAppSignInNeedsGuardUpdate
	}
	var operation *typedStackKitOperationError
	missing := errors.As(err, &operation) && operation.Failure.ReasonCode == stackKitApplicationSignInNeedsAuthority ||
		strings.Contains(err.Error(), stackKitApplicationSignInMissingText)
	commandResult, _ := result["command_result"].(map[string]interface{})
	data, _ := commandResult["data"].(map[string]interface{})
	outcomes, _ := data["outcomes"].(map[string]interface{})
	units, _ := outcomes["units"].([]interface{})
	for _, raw := range units {
		unit, _ := raw.(map[string]interface{})
		failure, _ := unit["failure"].(map[string]interface{})
		if strings.Contains(stringFromInterface(failure["message"]), stackKitApplicationSignInMissingText) {
			missing = true
			failure["class"], failure["retryable"] = reason, !s.guardOutdated
		}
	}
	if !missing {
		return err
	}
	if s.record != nil {
		s.record(map[string]interface{}{
			"status": reason, "authority_stack_id": s.target.AuthorityStackID, "updated_at": time.Now().UTC().Format(time.RFC3339),
		})
	}
	if !s.guardOutdated {
		return err
	}
	return s.refuse(reason, fmt.Errorf("this server's Guard cannot request the sign-in of its applications; update the Guard: %w", err))
}

type joinedAppSignInError struct {
	reason string
	err    error
}

func (e *joinedAppSignInError) Error() string { return e.err.Error() }
func (e *joinedAppSignInError) Unwrap() error { return e.err }

func (s *joinedAppSignIn) refuse(reason string, err error) error {
	return &typedStackKitOperationError{
		Operation: StepJoinedAppSignIn, CommandID: StepJoinedAppSignIn, Err: &joinedAppSignInError{reason: reason, err: err},
		Failure: typedStackKitFailure{ReasonCode: reason, Retryable: reason != JoinedAppSignInNeedsStackKitsUpdate && reason != JoinedAppSignInNeedsGuardUpdate},
	}
}

// step dispatches one hand-off step to a server of the homelab.
func joinedAppStep(ctx context.Context, sender StackKitCommandSender, commandID string, node HomelabIdentityJoinNode, tenant, owner, step string, document []byte, release stackkitrelease.Release) ([]byte, error) {
	request := StackKitLifecycleRequest{
		StackID: node.StackID, StackKitInstanceID: node.StackKitInstanceID, TenantID: tenant, OwnerID: owner,
		AgentID: node.AgentID, NodeID: node.NodeID, NodeRef: node.NodeRef, StackKit: node.StackKit, StackName: node.StackName,
		WorkingDirectory: node.WorkingDirectory, SpecPath: node.SpecPath, Operation: StackKitLifecycleFederationHandoff,
		OwnerApproved: true, HandoffStep: step, HandoffDocument: document,
	}
	result, err := dispatchModernHandoff(ctx, sender, commandID, request, release)
	if err != nil {
		return nil, err
	}
	return result.Document, nil
}

func joinedNodeOf(base StackKitLifecycleRequest) HomelabIdentityJoinNode {
	spec := base.SpecPath
	if base.BoundSpecPath != "" {
		spec = base.BoundSpecPath
	}
	return HomelabIdentityJoinNode{
		StackID: base.StackID, StackKitInstanceID: base.StackKitInstanceID, AgentID: base.AgentID, NodeID: base.NodeID, NodeRef: base.NodeRef,
		StackKit: base.StackKit, StackName: base.StackName, WorkingDirectory: base.WorkingDirectory, SpecPath: spec,
	}
}

// missingCapability reports a refused dispatch to a Guard that does not
// advertise a capability the step needs.
func missingCapability(err error) bool {
	var missing *agentcontrol.MissingCapabilityError
	if errors.As(err, &missing) {
		return true
	}
	_, _, ok := stackkitcommand.ParseMissingCapability(err.Error())
	return ok || strings.Contains(err.Error(), "missing_capability: ")
}

func (s *joinedAppSignIn) localJoinRequired(base StackKitLifecycleRequest) bool {
	return NormalizeStackKitRef(base.StackKit) == specv2.KitSlugBasement && specv2.IsLocalOnlyDomain(base.Domain) &&
		(s.target.AuthorityLocalOnly || specv2.IsLocalOnlyChildZone(base.Domain))
}

// For a local-only child this read must succeed before INIT, trust import,
// generation or plan. Other deployments retain their optional post-plan
// discovery for the application registration step.
func (s *joinedAppSignIn) verifySite(ctx context.Context, sender StackKitCommandSender, jobID string, base StackKitLifecycleRequest, release stackkitrelease.Release) (bool, error) {
	joined := joinedNodeOf(base)
	tenant, owner := base.TenantID, base.OwnerID
	requireJoined := s.localJoinRequired(base)
	if s.target.AuthorityDeparted {
		if requireJoined {
			return false, s.refuse(JoinedAppSignInAuthorityUnreachable, errors.New("the homelab's identity Authority has departed; refusing a second independent apply until the Authority is current"))
		}
		return false, nil
	}
	if !stackkitcommand.ReleaseAtLeast(AddressedStackKitVersion(ctx, tenant, joined.AgentID, release), stackkitcommand.MinJoinedAppSignInRelease) {
		if requireJoined {
			return false, s.refuse(JoinedAppSignInNeedsStackKitsUpdate, fmt.Errorf("a local-only second server requires StackKits %s or newer to verify its Authority join before apply", stackkitcommand.MinJoinedAppSignInRelease))
		}
		return false, nil
	}
	raw, err := joinedAppStep(ctx, sender, jobID+"-app-site", joined, tenant, owner, stackkitcommand.HandoffIdentityZoneSite, nil, release)
	if err != nil {
		s.guardOutdated = missingCapability(err)
		if requireJoined && s.guardOutdated {
			return false, s.refuse(JoinedAppSignInNeedsGuardUpdate, fmt.Errorf("update this server's Guard to verify its Authority join before apply: %w", err))
		}
		if requireJoined {
			return false, s.refuse(JoinedAppSignInFailed, fmt.Errorf("could not verify this server's Authority join before apply: %w", err))
		}
		return false, ctx.Err()
	}
	var site identityJoinSite
	if json.Unmarshal(raw, &site) != nil || site.Role != "joined" {
		if requireJoined {
			return false, s.refuse(JoinedAppSignInFailed, fmt.Errorf("this server has not joined the homelab's Authority (%s) yet; refusing a second independent apply", s.target.AuthorityStackID))
		}
		return false, nil
	}
	if requireJoined {
		domain := specv2.NormalizeLocalOnlyName(base.Domain)
		authority := specv2.NormalizeLocalOnlyName(s.target.AuthorityOrigin)
		if !site.LocalChildZones || !s.target.AuthorityLocalOnly || authority != specv2.LocalOnlyCanonicalDomain ||
			specv2.NormalizeLocalOnlyName(site.AuthorityDomain) != authority || !specv2.IsLocalOnlyChildZone(base.Domain) ||
			specv2.NormalizeLocalOnlyName(site.Domain) != domain || site.ServerRef == "" {
			return false, s.refuse(JoinedAppSignInFailed, errors.New("this server does not report the configured child zone and local Authority"))
		}
		zone, _, err := specv2.ValidateLocalOnlyChildHostnames(site.AuthorityDomain, site.Hostnames)
		if err != nil || zone != domain || !slices.ContainsFunc(site.Hostnames, func(host string) bool { return specv2.NormalizeLocalOnlyName(host) == zone }) {
			return false, s.refuse(JoinedAppSignInFailed, errors.New("this server is not approved for the configured child zone"))
		}
	}
	return true, nil
}

// run registers the generated application's sign-in before Apply.
func (s *joinedAppSignIn) run(ctx context.Context, sender StackKitCommandSender, jobID string, base StackKitLifecycleRequest, release stackkitrelease.Release) error {
	joined := joinedNodeOf(base)
	tenant, owner := base.TenantID, base.OwnerID
	requireJoined := s.localJoinRequired(base)
	if !requireJoined {
		if joinedSite, err := s.verifySite(ctx, sender, jobID, base, release); err != nil || !joinedSite {
			return err
		}
	}
	request, parsed, err := s.request(ctx, sender, jobID+"-app-request", joined, tenant, owner, false, release)
	if err != nil {
		var refused *joinedAppSignInError
		if !requireJoined && errors.As(err, &refused) && refused.reason == JoinedAppSignInNeedsGuardUpdate {
			s.guardOutdated = true
			return nil
		}
		return err
	}
	if !s.needed(parsed) {
		return nil
	}
	authority, err := s.target.AuthorityNode(ctx)
	if err != nil {
		s.recordUnchanged(JoinedAppSignInAuthorityUnreachable, parsed)
		return s.refuse(JoinedAppSignInAuthorityUnreachable, fmt.Errorf("the server of the homelab's Authority is not available; nothing changed on this server: %w", err))
	}
	authorityRelease, err := s.resolveAuthorityRelease(ctx, tenant, authority.AgentID, parsed)
	if err != nil {
		return err
	}
	answer, err := s.register(ctx, sender, jobID+"-app-register", authority, tenant, owner, request, parsed, authorityRelease)
	var rotate *joinedAppSignInError
	if errors.As(err, &rotate) && rotate.reason == "rotate" {
		// The Authority no longer holds a client this server uses: every
		// application asks for a new secret, with one more approval. What was
		// recorded as bound is wrong from here on.
		s.target.Recorded = nil
		if request, parsed, err = s.request(ctx, sender, jobID+"-app-request-rotate", joined, tenant, owner, true, release); err != nil {
			return err
		}
		answer, err = s.register(ctx, sender, jobID+"-app-register-rotate", authority, tenant, owner, request, parsed, authorityRelease)
		if errors.As(err, &rotate) && rotate.reason == "rotate" {
			s.recordOutcome(JoinedAppSignInFailed, parsed)
			return s.refuse(JoinedAppSignInFailed, fmt.Errorf("the homelab's Authority refused the request with new secrets: %w", err))
		}
	}
	if err != nil {
		return err
	}
	s.progress("Binding the applications' sign-in on this server")
	bound, err := joinedAppStep(ctx, sender, jobID+"-app-bind", joined, tenant, owner, stackkitcommand.HandoffIdentityAppBind, answer, release)
	clear(answer)
	if err != nil {
		s.recordOutcome(JoinedAppSignInFailed, parsed)
		return s.refuse(JoinedAppSignInFailed, fmt.Errorf("this server did not bind the sign-in the Authority registered; run the deploy again: %w", err))
	}
	// bind prints {"bound":true,"issuer","applications":[{workloadRef,
	// clientId,declaration}],"boundAt"}; only the confirmation is read.
	var confirmation struct {
		Bound bool `json:"bound"`
	}
	if json.Unmarshal(bound, &confirmation) != nil || !confirmation.Bound {
		s.recordOutcome(JoinedAppSignInFailed, parsed)
		return s.refuse(JoinedAppSignInFailed, errors.New("this server did not confirm the bound sign-in"))
	}
	s.recordOutcome(joinedAppSignInBound, parsed)
	return nil
}

func (s *joinedAppSignIn) request(ctx context.Context, sender StackKitCommandSender, commandID string, joined HomelabIdentityJoinNode, tenant, owner string, rotate bool, release stackkitrelease.Release) ([]byte, stackkitcommand.IdentityAppRequest, error) {
	document, err := joinedAppStep(ctx, sender, commandID, joined, tenant, owner, stackkitcommand.HandoffIdentityAppRequest, stackkitcommand.IdentityAppRequestDocument(rotate), release)
	if err != nil {
		if missingCapability(err) {
			return nil, stackkitcommand.IdentityAppRequest{}, s.refuse(JoinedAppSignInNeedsGuardUpdate, fmt.Errorf("this server's Guard cannot request the sign-in of its applications; update the Guard: %w", err))
		}
		return nil, stackkitcommand.IdentityAppRequest{}, s.refuse(JoinedAppSignInFailed, fmt.Errorf("this server did not write the sign-in request of its applications: %w", err))
	}
	parsed, err := stackkitcommand.ParseIdentityAppRequest(document)
	if err != nil {
		return nil, parsed, s.refuse(JoinedAppSignInFailed, err)
	}
	return document, parsed, nil
}

// needed reports whether the Authority must register this request: an
// application has no bound client or secret here, or what an application
// declares (or the server, its key or the Authority) differs from what was
// bound. An application that only left the plan is not a reason; the
// Authority ends its client at the next registration.
func (s *joinedAppSignIn) needed(request stackkitcommand.IdentityAppRequest) bool {
	if request.NeedsNewSecret() {
		return true
	}
	if len(request.Applications) == 0 {
		return false
	}
	recorded := s.target.Recorded
	if stringFromInterface(recorded["status"]) != joinedAppSignInBound || stringFromInterface(recorded["server_digest"]) != request.ServerDigest() {
		return true
	}
	digests, _ := recorded["application_digests"].(map[string]interface{})
	for ref, digest := range request.ApplicationDigests() {
		if stringFromInterface(digests[ref]) != digest {
			return true
		}
	}
	return false
}

func (s *joinedAppSignIn) resolveAuthorityRelease(ctx context.Context, tenant, agentID string, parsed stackkitcommand.IdentityAppRequest) (stackkitrelease.Release, error) {
	release, err := s.authorityRelease(ctx)
	if err != nil || release == nil {
		return stackkitrelease.Release{}, s.refuse(JoinedAppSignInAuthorityUnreachable, fmt.Errorf("no admitted StackKits release for the homelab's Authority: %w", err))
	}
	if version := AddressedStackKitVersion(ctx, tenant, agentID, *release); !stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinJoinedAppSignInRelease) {
		s.recordUnchanged(JoinedAppSignInNeedsStackKitsUpdate, parsed)
		return stackkitrelease.Release{}, s.refuse(JoinedAppSignInNeedsStackKitsUpdate, fmt.Errorf("the homelab's Authority needs StackKits %s or newer to register applications of a joined server; it runs %s", stackkitcommand.MinJoinedAppSignInRelease, version))
	}
	return *release, nil
}

// register waits for the Owner's approval at the Authority. The answer holds
// sealed secrets: it is only carried to bind, never recorded.
func (s *joinedAppSignIn) register(ctx context.Context, sender StackKitCommandSender, commandID string, authority HomelabIdentityJoinNode, tenant, owner string, request []byte, parsed stackkitcommand.IdentityAppRequest, release stackkitrelease.Release) ([]byte, error) {
	s.recordOutcome(joinedAppSignInAwaiting, parsed)
	s.progress(fmt.Sprintf("Approve the sign-in of %s in the Authority's Hub. Code %s", strings.Join(parsed.Workloads(), ", "), parsed.Code))
	waitCtx, cancel := context.WithTimeout(ctx, identityJoinStepUpTimeout)
	defer cancel()
	answer, err := joinedAppStep(waitCtx, sender, commandID, authority, tenant, owner, stackkitcommand.HandoffIdentityAppRegister, request, release)
	if err == nil {
		return answer, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	text := err.Error()
	var operation *typedStackKitOperationError
	isOperation := errors.As(err, &operation)
	// A command that ran reports its own exit code. Only then does its text
	// say what the Authority or the Owner decided.
	ran := isOperation && operation.ExitCode != 0
	switch {
	case missingCapability(err):
		s.recordUnchanged(JoinedAppSignInNeedsGuardUpdate, parsed)
		return nil, s.refuse(JoinedAppSignInNeedsGuardUpdate, fmt.Errorf("the Guard of the homelab's Authority cannot register applications of a joined server; update it: %w", err))
	case ran && strings.Contains(text, "write the request again with --rotate"):
		return nil, &joinedAppSignInError{reason: "rotate", err: err}
	case ran && strings.Contains(text, "the Owner step-up for") && strings.Contains(text, "was not accepted"):
		s.recordUnchanged(JoinedAppSignInNotApproved, parsed)
		return nil, s.refuse(JoinedAppSignInNotApproved, fmt.Errorf("the Owner did not approve the sign-in (code %s) in the Authority's Hub; nothing changed on this server, run the deploy again to ask again", parsed.Code))
	case isOperation && !ran && (strings.Contains(text, "agent not connected: ") || strings.Contains(text, "agent is disconnected: ")):
		s.recordUnchanged(JoinedAppSignInAuthorityUnreachable, parsed)
		return nil, s.refuse(JoinedAppSignInAuthorityUnreachable, fmt.Errorf("the homelab's Authority is not connected; nothing changed on this server: %w", err))
	case isOperation && !ran && operation.TimedOut():
		// No answer came back: the Authority's Guard was not reachable, or it
		// was lost while the command ran.
		s.recordOutcome(JoinedAppSignInAuthorityUnreachable, parsed)
		return nil, s.refuse(JoinedAppSignInAuthorityUnreachable, fmt.Errorf("the homelab's Authority did not answer the sign-in request; nothing changed on this server: %w", err))
	}
	s.recordOutcome(JoinedAppSignInFailed, parsed)
	return nil, s.refuse(JoinedAppSignInFailed, fmt.Errorf("the homelab's Authority did not register the sign-in: %w", err))
}

// recordOutcome writes the secret-free outcome: status, code, applications
// and, once bound, the digests the next deploy compares. Any other status
// drops earlier digests: the Authority may have changed this server's clients
// before the step ended, so the next deploy asks again.
func (s *joinedAppSignIn) recordOutcome(status string, request stackkitcommand.IdentityAppRequest) {
	outcome := s.outcome(status, request)
	if status == joinedAppSignInBound {
		digests := map[string]interface{}{}
		for ref, digest := range request.ApplicationDigests() {
			digests[ref] = digest
		}
		outcome["server_digest"], outcome["application_digests"] = request.ServerDigest(), digests
	}
	if s.record != nil {
		s.record(outcome)
	}
}

// recordUnchanged writes the outcome of a step that ended before the
// Authority changed anything: what was bound before stays bound.
func (s *joinedAppSignIn) recordUnchanged(status string, request stackkitcommand.IdentityAppRequest) {
	outcome := s.outcome(status, request)
	if previous := s.target.Recorded; stringFromInterface(previous["status"]) == joinedAppSignInBound {
		outcome["server_digest"], outcome["application_digests"] = previous["server_digest"], previous["application_digests"]
		outcome["bound_status"] = joinedAppSignInBound
	}
	if s.record != nil {
		s.record(outcome)
	}
}

func (s *joinedAppSignIn) outcome(status string, request stackkitcommand.IdentityAppRequest) map[string]interface{} {
	return map[string]interface{}{
		"status": status, "code": request.Code, "applications": request.Workloads(),
		"authority_stack_id": s.target.AuthorityStackID, "updated_at": time.Now().UTC().Format(time.RFC3339),
	}
}

// recordedJoinedAppSignIn keeps a bound record bound across a later refused run, so the
// comparison still reads it.
func recordedJoinedAppSignIn(value interface{}) map[string]interface{} {
	recorded, _ := value.(map[string]interface{})
	if recorded == nil {
		return nil
	}
	if stringFromInterface(recorded["status"]) != joinedAppSignInBound && stringFromInterface(recorded["bound_status"]) == joinedAppSignInBound {
		copied := map[string]interface{}{}
		for key, value := range recorded {
			copied[key] = value
		}
		copied["status"] = joinedAppSignInBound
		return copied
	}
	return recorded
}

// RecordedJoinedAppSignIn reads the carried-forward summary for the resolver.
func RecordedJoinedAppSignIn(value interface{}) map[string]interface{} {
	return recordedJoinedAppSignIn(value)
}
