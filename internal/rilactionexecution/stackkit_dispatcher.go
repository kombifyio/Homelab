package rilactionexecution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

const (
	// verifyExecutorRef is the stack-scoped verifier's evidence identity.
	verifyExecutorRef = "stackkits-pinned-cli-verify-v1"
	// managedServiceExecutorRef is the catalog executor of the managed
	// service primitives (check-backup, run-backup, start-service,
	// stop-service, restart-service, update-service).
	managedServiceExecutorRef = "stackkits-managed-service-executor-v1"
	// guardHostExecutorRef is the catalog executor of the host primitives (the
	// Guard itself runs the one container or service-unit verb).
	guardHostExecutorRef = "stackkits-guard-host-executor-v1"
	// reattachGrace bounds the wait for an already dispatched command's
	// durable outcome beyond its own timeout.
	reattachGrace = 2 * time.Minute
	// restartWait is how long after its admission a restart may wait for its
	// home before it takes the 30-second Gateway claim, so it reaches the home
	// within two minutes or not at all.
	restartWait = 90 * time.Second
	// restartIdlePoll is the interval of that wait.
	restartIdlePoll = time.Second
)

// StackKitDispatcherConfig binds the executor-bound primitives to the typed
// StackKits command channel. The request cannot select a binary, command,
// provider, or transport: each primitive profile sends exactly the one typed
// command its catalog Guard operation names.
type StackKitDispatcherConfig struct {
	Sender       jobs.StackKitCommandSender
	Now          func() time.Time
	Authority    DispatchAuthority
	ProofGateway ProofGateway
	// Lifecycle prepares a managed lifecycle request against canonical stack,
	// agent and node authority, exactly as the managed service path enqueues
	// it (the orchestrator).
	Lifecycle LifecyclePreparer
	// StackKitsTargets records an update's outcome as the node's StackKits
	// target, as the managed upgrade job does.
	StackKitsTargets controlplane.WorkerStackKitsTargetRecorder
	// OwnerDecides sends the start, stop or restart its Owner approved on a
	// self-hosted Homelab without the Gateway. The server then admits it as it
	// admits every other command of its own Homelab: signed with the key it
	// pinned at pairing, owner-approved and used once.
	OwnerDecides bool
	// FunctionalChecker performs the bounded read-only post-restart functional
	// check for adopted applications (for example adopted Home Assistant). When
	// nil, adopted restarts fail closed with functional-check-not-run.
	FunctionalChecker FunctionalChecker
	// Incidents tracks deduplicated adopted-HA episodes, lost-reply readback
	// locks, and post-restart functional-check closure gating.
	Incidents incidents.Store
	// AdoptedRestartEligibility enforces Gateway K40 retry interlock checks
	// before dispatching an adopted-application restart command. Native
	// StackKits restarts bypass it completely.
	AdoptedRestartEligibility AdoptedRestartEligibilityChecker
	// RequireGatewayAdoptedEligibility fails closed in hosted mode when Gateway
	// K40 eligibility is required but AdoptedRestartEligibility is nil.
	RequireGatewayAdoptedEligibility bool
	// AdoptedEscalator dispatches idempotent adopted-HA incident escalations to
	// Gateway K40 POST /v1/internal/ril/escalations. Nil keeps self-hosted mode local.
	AdoptedEscalator AdoptedHAEscalator
}

// AdoptedRestartEligibilityChecker queries Gateway K40 managed-restart-eligibility
// with canonical adopted-application target identity.
type AdoptedRestartEligibilityChecker interface {
	AdoptedRestartEligible(ctx context.Context, owner, tenant string, target guardreach.AdoptedRestartEligibilityTarget) (bool, error)
}

// AdoptedHAEscalator dispatches idempotent adopted-HA incident escalations to
// Gateway K40 POST /v1/internal/ril/escalations.
type AdoptedHAEscalator interface {
	OpenRILIncidentEscalation(ctx context.Context, owner, tenant string, req guardreach.RILIncidentEscalationOpenRequest) (guardreach.RILIncidentEscalationOpenResult, error)
}

// AdoptedApplicationTarget identifies the exact adopted application whose
// post-restart functional check is requested. It carries no credentials.
type AdoptedApplicationTarget struct {
	TenantID    string
	OwnerID     string
	StackID     string
	ServerID    string
	ServiceID   string
	ServiceKey  string
	ContainerID string
	WorkerID    string
	BindingRef  string
	Endpoint    string
}

// FunctionalCheckVerdict is the closed, public-safe outcome of one read-only
// post-restart functional check.
type FunctionalCheckVerdict struct {
	Status         string
	Classification string
	ReasonCode     string
	SummaryCodes   []string
	CheckedAt      time.Time
	// Proof is what a passed check rests on. The case only closes while it holds.
	Proof incidents.Proof
}

// FunctionalChecker executes a bounded read-only functional check against an
// adopted application after restart. It never mutates the application or
// elevates permissions.
type FunctionalChecker interface {
	CheckAdoptedApplication(ctx context.Context, target AdoptedApplicationTarget) FunctionalCheckVerdict
}

// LifecyclePreparer binds a lifecycle request to canonical authority without
// reserving a job, and returns the managed lifecycle job's own aggregate
// capture and projection (start/stop service intent, adopted application
// control receipts).
type LifecyclePreparer interface {
	PrepareStackKitLifecycleCommand(context.Context, jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, error)
	RILLifecycleEffects() jobs.RILLifecycleEffects
}

// StackKitDispatcher is the one dispatcher of the executor-bound primitives,
// keyed by primitive profile.
type StackKitDispatcher struct {
	sender                           jobs.StackKitCommandSender
	now                              func() time.Time
	authority                        DispatchAuthority
	proofGateway                     ProofGateway
	lifecycle                        LifecyclePreparer
	targets                          controlplane.WorkerStackKitsTargetRecorder
	ownerDecides                     bool
	functionalChecker                FunctionalChecker
	incidents                        incidents.Store
	adoptedEligibility               AdoptedRestartEligibilityChecker
	requireGatewayAdoptedEligibility bool
	adoptedEscalator                 AdoptedHAEscalator
}

func NewStackKitDispatcher(config StackKitDispatcherConfig) (*StackKitDispatcher, error) {
	if config.Sender == nil || config.Authority == nil || config.ProofGateway == nil || config.Lifecycle == nil || config.StackKitsTargets == nil {
		return nil, fmt.Errorf("rilactionexecution: typed sender, dispatch authority, Gateway proof authority, lifecycle preparation and StackKits target store are required")
	}
	if config.Now == nil {
		config.Now = func() time.Time { return time.Now().UTC() }
	}
	return &StackKitDispatcher{
		sender:                           config.Sender,
		now:                              config.Now,
		authority:                        config.Authority,
		proofGateway:                     config.ProofGateway,
		lifecycle:                        config.Lifecycle,
		targets:                          config.StackKitsTargets,
		ownerDecides:                     config.OwnerDecides,
		functionalChecker:                config.FunctionalChecker,
		incidents:                        config.Incidents,
		adoptedEligibility:               config.AdoptedRestartEligibility,
		requireGatewayAdoptedEligibility: config.RequireGatewayAdoptedEligibility,
		adoptedEscalator:                 config.AdoptedEscalator,
	}, nil
}

// DispatchAuthority re-checks and binds the approved owner/server/lifecycle
// tuple under lock immediately before the dispatch and releases the lock
// before the send; it never derives a worker from the target.
type DispatchAuthority interface {
	OwnerFor(context.Context, rilaction.Request, string) (string, error)
	IssuedLease(context.Context, rilaction.Request, string) (guardreach.RILAuthorityResult, error)
	WithWorker(context.Context, rilaction.Request, string, *agentpb.RILExecutionProof, func(context.Context, string) error) error
	// RestartTurn reports whether every action before this restart is over.
	RestartTurn(context.Context, rilaction.Request) (bool, error)
	// ReadmitRestart admits the target again on the current inventory.
	ReadmitRestart(ctx context.Context, request rilaction.Request, owner string) error
	// CardPreparedAt is when the executing card was created, by the clock that
	// also dates the end of a case. The request only carries when it was admitted.
	CardPreparedAt(ctx context.Context, request rilaction.Request) (time.Time, error)
}
type ProofGateway interface {
	RILAuthority(context.Context, string, string, string, string, string, string, string) (guardreach.RILAuthorityResult, error)
}

type dispatchConsentChecker interface {
	CheckConsent(context.Context, rilaction.Request, string) error
}

type tenantCommandSender interface {
	SendStackKitCommandForTenant(context.Context, string, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error)
}

// GovernedCommandsSupported reports whether sender carries the commands of
// governed actions. The gRPC server of a self-hosted installation with its own
// agent certificates does not.
func GovernedCommandsSupported(sender jobs.StackKitCommandSender) bool {
	_, ok := sender.(tenantCommandSender)
	return ok
}

type tenantCommandAwaiter interface {
	AwaitStackKitCommandForTenant(context.Context, string, string) (*agentpb.StackKitResult, error)
}

type hostActivityReader interface {
	HostActivitySinceForTenant(ctx context.Context, tenantID, agentID string, observation agentcontrol.HostObservation) (agentcontrol.HostActivity, error)
}

// restartCheck is the plan check a restart passed before its claim.
type restartCheck struct {
	worker   string
	release  *agentpb.StackKitReleasePin
	command  string
	evidence stackkitcommand.VerifyPlanEvidence
}

// waitsForHome reports a restart that waits for its home before it takes its
// claim. An automatic restart does not: it is bound to one measurement of the
// failure, which would be outdated after the wait.
func waitsForHome(request rilaction.Request) bool {
	profile, ok := primitives.For(request.Primitive)
	return ok && !actions.IsManagedRestart(request.ActionCardID) &&
		profile.GuardOperationFor(request.Inputs) == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART
}

// ownerDecided reports a request its Owner approved on this Homelab instead of
// the Gateway (actions.ConfigureOwnerDecision): no lease, claim or proof exists.
func ownerDecided(request rilaction.Request) bool {
	return request.Approval.Class == rilaction.ApprovalClassOwnerStepUp && actions.OwnerDecidesPrimitive(request.Primitive.ID) &&
		!actions.IsManagedRestart(request.ActionCardID)
}

// dispatch is what one send produced.
type dispatch struct {
	command  *agentpb.StackKitCommand
	request  jobs.StackKitLifecycleRequest
	release  stackkitrelease.Release
	worker   string
	result   *agentpb.StackKitResult
	enqueued bool
	// A governed restart must leave the same applied plan in place.
	beforeRestart stackkitcommand.VerifyPlanEvidence
	// effects and intent carry the managed job's aggregate capture of a
	// start or stop to its projection after the node's evidence.
	effects jobs.RILLifecycleEffects
	intent  jobs.StackKitServiceIntent
}

// Execute sends the primitive's one typed command only after the exact
// release qualifies that primitive and the admitted lifecycle authority still
// authorizes the current worker.
func (d *StackKitDispatcher) Execute(ctx context.Context, request rilaction.Request, admissionDigest string) (evidence rilaction.Evidence, err error) {
	defer func() {
		// The card carries closed codes only; the reason stays in the log.
		if err != nil {
			slog.Warn("ril_action_failed", "action_card_id", request.ActionCardID, "primitive", request.Primitive.ID,
				"stack_id", request.StackID, "error", loggedCause(err))
		}
	}()
	profile, ok := primitives.For(request.Primitive)
	if !ok || !profile.Admits(request.Target, request.Inputs) {
		return rilaction.Evidence{}, fmt.Errorf("rilactionexecution: unsupported governed primitive profile")
	}
	// The execution instant is the start of the dispatch, inside the admitted
	// authority window; a long-running effect still reports when it began.
	executedAt := d.now().UTC()
	scoped, ok := d.sender.(tenantCommandSender)
	if !ok {
		return d.failedEvidence(request, profile, executedAt, fmt.Errorf("RIL execution requires tenant-scoped transient Guard transport"))
	}
	byOwner := ownerDecided(request)
	if byOwner && !d.ownerDecides {
		return d.failedEvidence(request, profile, executedAt, fmt.Errorf("this installation takes only the Gateway's decision"))
	}
	if !byOwner {
		if err := agentcontrol.ValidateRILQueueCustody(); err != nil { //nolint:govet // moved unchanged
			return d.failedEvidence(request, profile, executedAt, err)
		}
	}
	owner, err := d.authority.OwnerFor(ctx, request, admissionDigest)
	if err != nil {
		return d.failedEvidence(request, profile, executedAt, err)
	}
	// The claim lasts 30 seconds and is spent once, so a restart takes it only
	// when it is its turn, the home is idle and its plan was just checked.
	sendCtx := ctx
	if byOwner {
		// No Gateway claim ends these commands, so the approval itself does:
		// the request never outlives it.
		validUntil, parseErr := time.Parse(time.RFC3339Nano, request.ValidUntil)
		if parseErr != nil {
			return d.failedEvidence(request, profile, executedAt, parseErr)
		}
		bounded, cancel := context.WithDeadline(ctx, validUntil)
		defer cancel()
		sendCtx = agentcontrol.WithAuthorityDeadline(bounded)
	}
	waits, claimCtx := waitsForHome(request), sendCtx
	var checked restartCheck
	if waits {
		admittedAt, err := time.Parse(time.RFC3339Nano, request.IssuedAt)
		if err != nil {
			return d.failedEvidence(request, profile, executedAt, err)
		}
		var cancel context.CancelFunc
		claimCtx, cancel = context.WithDeadline(sendCtx, admittedAt.Add(restartWait))
		defer cancel()
		if checked, err = d.checkRestart(claimCtx, request, profile, owner); err != nil {
			return d.failedEvidence(request, profile, executedAt, fmt.Errorf("restart not started: %w", err))
		}
	}
	if checker, ok := d.authority.(dispatchConsentChecker); ok {
		if consentErr := checker.CheckConsent(claimCtx, request, owner); consentErr != nil {
			if reason := preDispatchRefusal(consentErr); reason != "" {
				return d.refusedEvidence(request, profile, executedAt, reason, consentErr)
			}
			return d.failedEvidence(request, profile, executedAt, consentErr)
		}
	}
	var proof *agentpb.RILExecutionProof
	if !byOwner {
		if proof, err = d.gatewayProof(claimCtx, request, owner, admissionDigest); err != nil {
			return d.failedEvidence(request, profile, executedAt, err)
		}
	}
	var sent dispatch
	err = d.authority.WithWorker(sendCtx, request, admissionDigest, proof, func(ctx context.Context, worker string) error {
		prepared, err := d.addressed(ctx, request, profile, owner, worker, proof)
		if err != nil {
			return err
		}
		command := prepared.command
		if err := stackkitcommand.ValidateCommand(command); err != nil {
			return err
		}
		switch {
		case waits:
			if checked.worker != worker || !proto.Equal(checked.release, command.Release) {
				return fmt.Errorf("the addressed node changed since its plan was checked")
			}
			prepared.beforeRestart = checked.evidence
			ctx = agentcontrol.WithUnchangedSince(ctx, agentcontrol.HostObservation{CommandID: checked.command})
		case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
			// The applied plan can have changed since the approval. Read the
			// node's own apply evidence before any mutation.
			before, ok := d.verifyService(ctx, prepared, request.ResolvedPlanHash, "-verify-before", true)
			if !ok || ctx.Err() != nil {
				return fmt.Errorf("restart requires the approved plan on the addressed node")
			}
			prepared.beforeRestart = before
		}
		if eligErr := d.checkAdoptedRestartEligibility(ctx, request, profile, prepared, owner); eligErr != nil {
			return eligErr
		}
		if checker, ok := d.authority.(dispatchConsentChecker); ok {
			if consentErr := checker.CheckConsent(ctx, request, owner); consentErr != nil {
				return consentErr
			}
		}
		if startErr := d.recordAdoptedRestartStarted(ctx, request, profile, prepared, executedAt); startErr != nil {
			return startErr
		}
		sent = prepared
		sent.enqueued = true
		sent.result, err = scoped.SendStackKitCommandForTenant(ctx, request.TenantID, worker, command)
		if err != nil && errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
			sent.enqueued = false
		}
		return err
	})
	if err != nil && errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
		sent.enqueued = false
		d.releaseAdoptedRestartNotDispatched(ctx, request, profile, sent)
	}
	if reason := preDispatchRefusal(err); reason != "" && !sent.enqueued {
		return d.refusedEvidence(request, profile, executedAt, reason, err)
	}
	if err != nil && waits && (!sent.enqueued || errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch)) {
		return d.failedEvidence(request, profile, executedAt, err)
	}
	if err != nil && sent.enqueued && sent.result == nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		// The admitted authority window bounds the dispatch, not a running
		// effect: a command a Guard already received keeps running, and its
		// durable outcome is read back here (a command no Guard received was
		// withdrawn and reads back as failed).
		sent.result, err = d.reattach(ctx, request.TenantID, sent.command)
		if err != nil && errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
			sent.enqueued = false
			d.releaseAdoptedRestartNotDispatched(ctx, request, profile, sent)
		}
		if reason := preDispatchRefusal(err); reason != "" && !sent.enqueued {
			return d.refusedEvidence(request, profile, executedAt, reason, err)
		}
	}
	if err == nil {
		err = stackkitcommand.ValidateResult(sent.result, sent.command)
	}
	result := d.outcome(ctx, request, profile, sent, err)
	evidence, evidenceErr := d.evidence(request, profile, executedAt, result)
	if evidenceErr != nil {
		return rilaction.Evidence{}, evidenceErr
	}
	if err == nil && !result.succeeded {
		err = fmt.Errorf("StackKits %s did not succeed", profile.ID)
	}
	return evidence, err
}

// loggedCause is the text of a failure for the log. A driver's connection
// error names the login and the host, so only its class is given.
func loggedCause(err error) string {
	if class := httpx.DependencyFailureClass(err); class == "connection" {
		return class
	}
	return secrets.Redact(err.Error())
}

var upgradeFailedPhaseCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)

var _ Dispatcher = (*StackKitDispatcher)(nil)
