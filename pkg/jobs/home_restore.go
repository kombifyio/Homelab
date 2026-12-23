package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// The steps of a home restore. Only a deploy whose Owner started the restore
	// runs them; they are never an operator input.
	stackKitStepHomeRestoreRecipient = "home_restore_recipient"
	stackKitStepHomeRestore          = "home_restore"

	// HomeRestoreReadLifetime is how long the read access of one attempt lives
	// at most. It outlives the longest restore command by the time around it.
	HomeRestoreReadLifetime = stackkitcommand.MaxCommandTimeout + 30*time.Minute

	homeRestoreResultField = "home_restore"
)

// HomeRestoreRun is a restore that the Owner of a home started and that the
// next deploy of this home carries out.
type HomeRestoreRun struct {
	ID       string
	TenantID string
	StackID  string
	JobID    string
	ServerID string
	// Attempt is the number of this attempt. The authority refuses every step
	// of an earlier one.
	Attempt int
	// DataRestored: the data and settings are on this server already, and only
	// the start of the home is left.
	DataRestored bool
	// OutcomeUnknown: an earlier attempt opened the copy on this same server and
	// never said how it ended.
	OutcomeUnknown bool
}

// HomeRestoreRecipient is the one-time key of the new server and its place in
// the kit. Only the holder of this key can open what is sealed to it.
type HomeRestoreRecipient struct {
	Public    []byte
	Challenge string
	SiteRef   string
	NodeRef   string
}

// HomeRestoreAuthority is the durable side of a restore. It alone knows the
// store and its key; the job layer sees ciphertext only.
type HomeRestoreAuthority interface {
	// Pending is the restore this deploy has to carry out, or nil. It refuses
	// when the restore cannot run on this server.
	Pending(ctx context.Context, tenantID, stackID, jobID, serverID string) (*HomeRestoreRun, error)
	// Open records that kombify opens the copy now and tells the Owner, both or
	// neither.
	Open(ctx context.Context, run HomeRestoreRun) error
	// Seal returns read-only access to the copy for exactly this server.
	Seal(ctx context.Context, run HomeRestoreRun, recipient HomeRestoreRecipient) ([]byte, error)
	// Close ends the read access and records how the attempt ended. evidence is
	// nil after a failure.
	Close(ctx context.Context, run HomeRestoreRun, evidence *stackkitcommand.HomeRestoreEvidence, failure string) error
	// Complete records that the home runs again.
	Complete(ctx context.Context, run HomeRestoreRun) error
}

// pendingHomeRestore looks for a restore this deploy has to carry out. It
// points the request at the StackSpec the restore installs: a home record
// always comes back under the CLI's default name.
func (r *deployRollout) pendingHomeRestore(ctx context.Context, request *StackKitLifecycleRequest, version string) (*HomeRestoreRun, error) {
	authority := r.cfg.StackKitLifecycle.HomeRestore
	if authority == nil {
		return nil, nil
	}
	run, err := authority.Pending(ctx, request.TenantID, request.StackID, r.job.ID, r.actionReq.HomelabEnrollment.ServerID)
	if err != nil {
		return nil, r.homeRestoreError(fmt.Errorf("read the restore of this home: %w", err))
	}
	if run == nil {
		return nil, nil
	}
	if isModernRollout(r.unifiedSpec) {
		return nil, r.homeRestoreError(errors.New("a home with its own server at home is not restored to a managed server"))
	}
	if !stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinHomeRestoreRelease) {
		return nil, r.homeRestoreError(fmt.Errorf("the restore needs StackKits %s or newer; this home is set to %s", stackkitcommand.MinHomeRestoreRelease, version))
	}
	request.SpecPath = defaultStackKitSpecPath
	// INIT compares and replaces the restored StackSpec with the home's saved
	// one; the hash is read from the server.
	request.ExpectedSpecHash, request.inspectCurrentIntent = "", true
	return run, nil
}

func (r *deployRollout) homeRestoreError(err error) error {
	return &typedStackKitOperationError{Operation: stackKitStepHomeRestore, CommandID: r.job.ID + "-" + stackKitStepHomeRestore, Err: notTheServer{err}}
}

// restoreHome brings the data, settings and keys of the lost home onto this
// empty server and prepares them for the rollout that follows. The rollout is
// the same as for every other home and starts it under its old addresses.
func (r *deployRollout) restoreHome(ctx context.Context, run HomeRestoreRun, base StackKitLifecycleRequest, release stackkitrelease.Release, admitTrust advancedTrustAdmission) error {
	authority, sender := r.cfg.StackKitLifecycle.HomeRestore, r.cfg.StackKitCommander
	if !run.DataRestored {
		r.job.setStep(stackKitStepHomeRestore)
		r.q.UpdateProgress(r.job.ID, 60, "Bringing the home back from its copy")
		evidence, commandErr := openHomeOnServer(ctx, authority, sender, run, base, release)
		failure := ""
		if commandErr != nil {
			failure = boundedFailureMessage(secrets.Redact(commandErr.Error()))
		}
		// How it ended is recorded, and the access to the copy ended, also when
		// this job is being stopped.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		closeErr := authority.Close(closeCtx, run, evidence, failure)
		cancel()
		if commandErr != nil {
			return errors.Join(commandErr, closeErr)
		}
		if closeErr != nil {
			return r.homeRestoreError(fmt.Errorf("record the restored home: %w", closeErr))
		}
		r.job.mutateResult(func(result map[string]interface{}) {
			restored := map[string]interface{}{"restore_id": run.ID}
			// Unknown when an earlier attempt finished without its answer.
			if !evidence.Copy.At.IsZero() {
				restored["copy_at"] = evidence.Copy.At
			}
			result[homeRestoreResultField] = restored
		})
	}
	// The copy brought the inventory of the lost server. This server's own one
	// has to be there before anything is planned from the restored settings.
	prepareCtx, cancel := context.WithTimeout(ctx, managedStackKitPreApplyTimeout)
	defer cancel()
	for _, operation := range []string{StackKitLifecycleAdvancedTrustImport, StackKitLifecycleGenerate} {
		if operation == StackKitLifecycleAdvancedTrustImport && len(base.AdvancedTrustBundle) == 0 {
			continue
		}
		request := base
		request.Operation, request.ExpectedSpecHash, request.CandidateSpecJSON = operation, "", nil
		request.AddressPrefix, request.BoundSpecPath = "", ""
		request, err := NormalizeStackKitLifecycleRequest(request)
		if err != nil {
			return err
		}
		var dispatched *agentpb.StackKitCommand
		result, commandID, err := dispatchTypedStackKitOperation(prepareCtx, sender, r.job.ID+"-restored", request, release, func(command *agentpb.StackKitCommand) { dispatched = command })
		if err != nil {
			return err
		}
		if operation == StackKitLifecycleAdvancedTrustImport {
			if err := admitTypedAdvancedTrustImport(ctx, admitTrust, dispatched, result); err != nil {
				return &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
			}
		}
	}
	return nil
}

// openHomeOnServer runs the two commands of a restore: the server makes a
// one-time key, and the store access sealed to it lets StackKits read the copy.
func openHomeOnServer(ctx context.Context, authority HomeRestoreAuthority, sender StackKitCommandSender, run HomeRestoreRun, base StackKitLifecycleRequest, release stackkitrelease.Release) (*stackkitcommand.HomeRestoreEvidence, error) {
	fail := func(operation, commandID string, err error) (*stackkitcommand.HomeRestoreEvidence, error) {
		return nil, &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
	}
	place, err := localExecutionBindingForNode(base.StackKit, base.NodeRef)
	if err != nil {
		return fail(stackKitStepHomeRestoreRecipient, "", err)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return fail(stackKitStepHomeRestoreRecipient, "", errors.New("the restore cannot draw a challenge"))
	}
	challenge := hex.EncodeToString(random)
	request := deliveryRequest(base, stackKitStepHomeRestoreRecipient)
	request.SpecPath, request.AddressPrefix, request.BoundSpecPath = defaultStackKitSpecPath, "", ""
	request.RecipientChallenge = challenge
	// Each attempt has commands of its own, also when a job runs again.
	scope := run.JobID + "-" + challenge[:8]
	var recipientCommand *agentpb.StackKitCommand
	result, commandID, err := dispatchManagedDelivery(ctx, sender, scope, request, release, &recipientCommand)
	if err != nil {
		return nil, err
	}
	public, err := stackkitcommand.ParseHomeRestoreRecipient(recipientCommand, result)
	if err != nil {
		return fail(stackKitStepHomeRestoreRecipient, commandID, err)
	}
	// From here on the copy counts as opened. The Owner hears of it before any
	// access exists.
	if err := authority.Open(ctx, run); err != nil {
		return fail(stackKitStepHomeRestore, commandID, notTheServer{fmt.Errorf("record that the copy is opened: %w", err)})
	}
	sealed, err := authority.Seal(ctx, run, HomeRestoreRecipient{Public: public, Challenge: challenge, SiteRef: place.SiteRef, NodeRef: place.NodeRef})
	if err != nil {
		return fail(stackKitStepHomeRestore, commandID, notTheServer{err})
	}
	request.Operation = stackKitStepHomeRestore
	request.SealedDelivery, request.DeliveryTenantRef = sealed, stackkitcommand.DeliveryTenantRef(base.TenantID)
	var restoreCommand *agentpb.StackKitCommand
	result, commandID, err = dispatchManagedDelivery(ctx, sender, scope, request, release, &restoreCommand)
	if err != nil {
		if run.OutcomeUnknown && strings.Contains(err.Error(), stackkitcommand.HomeRestoreAlreadyHere) {
			// The earlier attempt on this server finished without its answer
			// getting through.
			return &stackkitcommand.HomeRestoreEvidence{State: "restored"}, nil
		}
		return nil, err
	}
	evidence, err := stackkitcommand.ParseHomeRestoreEvidence(restoreCommand, result)
	if err != nil {
		return fail(stackKitStepHomeRestore, commandID, err)
	}
	return &evidence, nil
}
