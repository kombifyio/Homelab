package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// supportReplacementCopyLimit is how long the applications stay stopped for
	// the final copy at most. After that the source goes on.
	supportReplacementCopyLimit = 6 * time.Hour
	supportReplacementCopyPoll  = 45 * time.Second
	// supportReplacementClockSkew is how far the clocks of a server and of
	// Homelab may be apart.
	supportReplacementClockSkew = time.Minute
	// photosServiceKey is the use case whose libraries are copied on their own.
	photosServiceKey = "photos"
)

var errSupportReplacementCopiesMissing = errors.New("the store of the home's copies is not configured, so a move could not bring the home back")

// SupportReplacementHome is the home a move brings to its new server.
type SupportReplacementHome struct {
	TenantID, OwnerID, StackID          string
	ReplacementID                       string
	SourceServerID, DestinationServerID string
	// HoldsPhotos: the home runs photo libraries, and they have to come along.
	HoldsPhotos bool
}

// SupportReplacementCopyStore is the store of a home's copies and the newest
// copy in it a home can come back from.
type SupportReplacementCopyStore struct {
	Bucket   string
	RecordAt time.Time
}

// SupportReplacementCopies is the durable side of the copies a move works with.
// It alone knows the store and its key; a move sees ciphertext only.
type SupportReplacementCopies interface {
	// AdmitMove refuses a home whose copies would not bring it back complete. A
	// refusal that a later try cannot change is a permanent error, one that ends
	// by itself a JobWaitError.
	AdmitMove(ctx context.Context, home SupportReplacementHome) (SupportReplacementCopyStore, error)
	// HoldCopies pauses the regular copies for a day, ResumeCopies makes the next
	// one due.
	HoldCopies(ctx context.Context, tenantID, stackID string) error
	ResumeCopies(ctx context.Context, tenantID, stackID string) error
	// OpenMove tells the Owner that kombify opens the copy.
	OpenMove(ctx context.Context, home SupportReplacementHome, copyAt time.Time) error
	// SealMove returns read-only access to the copy for exactly this server.
	// issued learns the access before it is used.
	SealMove(ctx context.Context, home SupportReplacementHome, recipient HomeRestoreRecipient, issued func(tokenID string) error) ([]byte, error)
	EndReadAccess(ctx context.Context, tokenID string) error
	// HandOverStore ends the access of the home's server to the store. The copies
	// and their key stay, and the next copy brings its server a new access.
	HandOverStore(ctx context.Context, tenantID, stackID string) error
	// RetireServer ends the access of a removed server to Homelab.
	RetireServer(ctx context.Context, tenantID string, gone SupportReplacementGoneServer) error
}

func (c supportReplacementExecContext) home(state SupportReplacementState) SupportReplacementHome {
	return SupportReplacementHome{
		TenantID: state.TenantID, OwnerID: state.OwnerSubjectID, StackID: state.StackID, ReplacementID: state.ReplacementID,
		SourceServerID: state.SourceServerID, DestinationServerID: state.DestinationServerID,
		HoldsPhotos: slices.Contains(c.StoppableServices, photosServiceKey),
	}
}

// AdmitRecoverableHome refuses a move before it costs anything: when a part of
// Homelab it needs is missing, the home's release cannot restore, or its copies
// would not bring the home back complete.
func (o *DefaultSupportReplacementStepOps) AdmitRecoverableHome(ctx context.Context, state SupportReplacementState) error {
	execCtx, _, err := o.loadExecContext(ctx, state, true)
	if err != nil {
		return err
	}
	_, err = o.admitHome(ctx, state, execCtx)
	return err
}

func (o *DefaultSupportReplacementStepOps) admitHome(ctx context.Context, state SupportReplacementState, execCtx supportReplacementExecContext) (SupportReplacementCopyStore, error) {
	refuse := func(err error) (SupportReplacementCopyStore, error) {
		return SupportReplacementCopyStore{}, NewPermanentError(err)
	}
	version := execCtx.Release.Receipt().Version
	switch {
	case o.Copies == nil || o.RemoteCopies == nil:
		return refuse(errSupportReplacementCopiesMissing)
	case o.Sender == nil:
		return refuse(errors.New("the command channel to the servers is not configured"))
	case o.Inventory == nil:
		return refuse(errors.New("the inventory of the kits is not configured"))
	case o.AdvancedIssuer == nil || len(o.AdvancedIssuer.TrustBundle()) == 0:
		return refuse(errors.New("the capability issuer is not configured"))
	case !stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinHomeRestoreRelease):
		return refuse(fmt.Errorf("the move needs StackKits %s or newer; this home runs %s", stackkitcommand.MinHomeRestoreRelease, version))
	case len(execCtx.StoppableServices) == 0:
		return refuse(fmt.Errorf("no application of stack %q is known, so nothing could be stopped for the final copy", state.StackID))
	}
	return o.Copies.AdmitMove(ctx, execCtx.home(state))
}

// FenceSourceWriters stops the applications of the source, so that nothing is
// written after the final copy. The copies are asked about once more: they may
// have changed while the destination was created.
func (o *DefaultSupportReplacementStepOps) FenceSourceWriters(ctx context.Context, state SupportReplacementState) error {
	execCtx, cp, err := o.loadExecContext(ctx, state, true)
	if err != nil {
		return err
	}
	if cp.SourceFencedAt != nil {
		return nil
	}
	store, err := o.admitHome(ctx, state, execCtx)
	if isJobWaitError(err) {
		return o.awaitRegularCopy(ctx, state, cp, err)
	}
	if err != nil {
		return err
	}
	cp.StoreBucket, cp.EarlierRecordAt = store.Bucket, store.RecordAt
	// Recorded before the copies pause and the first application stops, so that
	// a rollback resumes them all.
	cp.FencedServices = filterStoppableServiceKeys(append(cp.FencedServices, execCtx.StoppableServices...))
	if err := o.persistCheckpoint(ctx, state, cp); err != nil {
		return fmt.Errorf("persist the services to stop: %w", err)
	}
	if err := o.Copies.HoldCopies(ctx, state.TenantID, state.StackID); err != nil {
		return fmt.Errorf("pause the regular copies: %w", err)
	}
	for _, service := range cp.FencedServices {
		command := execCtx.command(state.ReplacementID+"-fence-"+service, agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP, execCtx.SpecPath, stackKitWriteCommandTimeout)
		command.OwnerApproved, command.ServiceKey = true, service
		if _, err := o.validateAndSend(ctx, state.TenantID, execCtx.SourceAgentID, command); err != nil {
			return fmt.Errorf("fence source service %q: %w", service, err)
		}
	}
	now := time.Now().UTC()
	cp.SourceFencedAt = &now
	return o.persistCheckpoint(ctx, state, cp)
}

// awaitRegularCopy bounds the wait for a copy that runs already: the destination
// is paid for meanwhile.
func (o *DefaultSupportReplacementStepOps) awaitRegularCopy(ctx context.Context, state SupportReplacementState, cp SupportReplacementCheckpoint, wait error) error {
	if cp.CopyAwaitedSince == nil {
		now := time.Now().UTC()
		cp.CopyAwaitedSince = &now
		if err := o.persistCheckpoint(ctx, state, cp); err != nil {
			return err
		}
	}
	if time.Since(*cp.CopyAwaitedSince) > supportReplacementCopyLimit {
		return fmt.Errorf("a regular copy of the home did not end within %s", supportReplacementCopyLimit)
	}
	return wait
}

// CopyFencedHome runs the same backup and copy as every night, once more and
// with every application stopped.
func (o *DefaultSupportReplacementStepOps) CopyFencedHome(ctx context.Context, state SupportReplacementState) error {
	execCtx, cp, err := o.loadExecContext(ctx, state, true)
	if err != nil {
		return err
	}
	if cp.FinalCopy != nil {
		return nil
	}
	if cp.SourceFencedAt == nil || cp.StoreBucket == "" {
		return errors.New("the source has to be stopped before its final copy")
	}
	jobID := state.ReplacementID + "-move-copy"
	run, err := o.finalCopyRun(ctx, state, jobID)
	if err != nil {
		return err
	}
	job := &Job{ID: jobID}
	if cp.CopyWritingSince != nil {
		run.RunningSince = *cp.CopyWritingSince
		job.ID = freshCommandID(jobID + "-status")
	}
	copied, _, err := copyRemotely(ctx, o.sourceCopyConfig(state, execCtx), job, BackupPayload{TenantID: state.TenantID, OwnerID: state.OwnerSubjectID, StackID: state.StackID}, run)
	expired := time.Since(*cp.SourceFencedAt) > supportReplacementCopyLimit
	if err != nil {
		var refused *remoteCopyError
		if cp.CopyWritingSince != nil && !expired && !errors.As(err, &refused) && serverNotAnswering(err) {
			// The copy goes on while the server cannot be asked.
			return finalCopyWait(err)
		}
		return fmt.Errorf("copy the stopped home: %w", err)
	}
	if cp.CopyWritingSince != nil && !copyOfMove(copied, jobID) {
		return fmt.Errorf("the server reports the copy of another run (%q)", copied.OperationID)
	}
	if copied.StillWriting() {
		return o.awaitFinalCopy(ctx, state, cp, expired)
	}
	return o.recordFinalCopy(ctx, state, cp, jobID, copied, execCtx.home(state).HoldsPhotos)
}

// awaitFinalCopy remembers that the server writes and comes back later.
func (o *DefaultSupportReplacementStepOps) awaitFinalCopy(ctx context.Context, state SupportReplacementState, cp SupportReplacementCheckpoint, expired bool) error {
	if expired {
		return fmt.Errorf("the final copy was not finished %s after the applications stopped", supportReplacementCopyLimit)
	}
	if cp.CopyWritingSince == nil {
		now := time.Now().UTC()
		cp.CopyWritingSince = &now
		if err := o.persistCheckpoint(ctx, state, cp); err != nil {
			return err
		}
	}
	return finalCopyWait(nil)
}

// copyOfMove: the server speaks of the run this move sent. A run that was taken
// back before the server got it is sent under a further name.
func copyOfMove(copied *stackkitcommand.RemoteCopy, jobID string) bool {
	return copied.OperationID == jobID || strings.HasPrefix(copied.OperationID, jobID+"-r")
}

// finalCopyRun reads the terms of the final copy from the plan.
func (o *DefaultSupportReplacementStepOps) finalCopyRun(ctx context.Context, state SupportReplacementState, jobID string) (RemoteCopyRun, error) {
	run, err := o.RemoteCopies.BeginRemoteCopy(ctx, state.TenantID, state.StackID, "", jobID)
	switch {
	case err != nil:
		return run, fmt.Errorf("read the plan's remote copy: %w", err)
	case !run.Included:
		return run, errors.New("the plan no longer comes with the copy of the home")
	case run.Policy.OwnerKey || run.Policy.ServerKey:
		return run, errors.New("only the Owner can open the copies of this home")
	}
	run.RunningSince = time.Time{}
	return run, nil
}

func (o *DefaultSupportReplacementStepOps) recordFinalCopy(ctx context.Context, state SupportReplacementState, cp SupportReplacementCheckpoint, jobID string, copied *stackkitcommand.RemoteCopy, holdsPhotos bool) error {
	if err := completeFinalCopy(*copied, cp, holdsPhotos); err != nil {
		return err
	}
	if err := o.RemoteCopies.RecordRemoteCopy(ctx, state.TenantID, state.StackID, "", RemoteCopyResult{JobID: jobID, At: time.Now().UTC(), Copy: copied}); err != nil {
		return fmt.Errorf("record the final copy: %w", err)
	}
	cp.FinalCopy = &SupportReplacementFinalCopy{At: copied.Time.UTC(), HomeRecordAt: copied.HomeRecordAt.UTC()}
	return o.persistCheckpoint(ctx, state, cp)
}

// sourceCopyConfig names the source as the server to copy. The home has two
// servers now, and the usual resolver refuses to choose between them.
func (o *DefaultSupportReplacementStepOps) sourceCopyConfig(state SupportReplacementState, execCtx supportReplacementExecContext) *ProvisionConfig {
	return &ProvisionConfig{
		StackKitCommander: o.Sender, ManagedStackKitInventory: o.Inventory,
		BackupNodeResolver: func(context.Context, string, string, string, string) (StackKitLifecycleRequest, error) {
			return StackKitLifecycleRequest{
				TenantID: state.TenantID, OwnerID: state.OwnerSubjectID, StackID: state.StackID, StackName: execCtx.StackName,
				StackKitInstanceID: execCtx.StackKitInstanceID, StackKit: execCtx.StackKit, AgentID: execCtx.SourceAgentID, NodeRef: execCtx.LocalBinding.NodeRef,
				WorkingDirectory: defaultStackKitNodeWorkspace, SpecPath: execCtx.SpecPath,
			}, nil
		},
	}
}

func finalCopyWait(cause error) error {
	return &JobWaitError{Reason: WaitReasonManagedRuntimeProvider, Message: "the stopped home is being copied", ResumeAfter: supportReplacementCopyPoll, Cause: cause}
}

// serverNotAnswering: a question got no answer. It says nothing about the copy.
func serverNotAnswering(err error) bool {
	return errors.Is(err, ErrServerNotConnected) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) || errors.Is(err, agentcontrol.ErrCommandWithheldByMutatingFence)
}

// completeFinalCopy refuses a copy that would not bring the whole home back.
func completeFinalCopy(copied stackkitcommand.RemoteCopy, cp SupportReplacementCheckpoint, holdsPhotos bool) error {
	switch {
	case copied.State != stackkitcommand.RemoteCopySucceeded || copied.Time.IsZero():
		return fmt.Errorf("the final copy ended as %q", copied.State)
	case copied.Bucket != cp.StoreBucket:
		return errors.New("the final copy went to another store than the home's")
	case cp.SourceFencedAt == nil || copied.Time.Before(cp.SourceFencedAt.Add(-supportReplacementClockSkew)):
		return errors.New("the final copy is older than the stop of the applications")
	case !copied.HomeRecordAt.After(cp.EarlierRecordAt):
		return errors.New("the final copy lacks the settings and keys of the home")
	case holdsPhotos && len(copied.Photos) == 0:
		return errors.New("the final copy names no photo library, and this home has one")
	}
	for _, photos := range copied.Photos {
		if photos.State != stackkitcommand.RemoteCopySucceeded || photos.Time.Before(copied.HomeRecordAt) {
			return fmt.Errorf("the photos of %s are not in the final copy", photos.App)
		}
	}
	return nil
}

// moveOpener opens the final copy for the destination.
type moveOpener struct {
	copies  SupportReplacementCopies
	home    SupportReplacementHome
	copyAt  time.Time
	issued  func(tokenID string) error
	endLast func(ctx context.Context) error
}

func (m moveOpener) Open(ctx context.Context, _ HomeRestoreRun) error {
	return m.copies.OpenMove(ctx, m.home, m.copyAt)
}

func (m moveOpener) Seal(ctx context.Context, _ HomeRestoreRun, recipient HomeRestoreRecipient) ([]byte, error) {
	// At most one access exists at a time.
	if err := m.endLast(ctx); err != nil {
		return nil, err
	}
	return m.copies.SealMove(ctx, m.home, recipient, m.issued)
}

// RestoreHomeOnDestination brings the final copy onto the destination the way a
// lost home comes back, and plans it there.
func (o *DefaultSupportReplacementStepOps) RestoreHomeOnDestination(ctx context.Context, state SupportReplacementState, destAgentID string) error {
	execCtx, cp, err := o.loadExecContext(ctx, state, false)
	if err != nil {
		return err
	}
	if cp.DestinationPlanHash != "" {
		return nil
	}
	if cp.FinalCopy == nil {
		return errors.New("there is no final copy to restore")
	}
	request, err := o.destinationRequest(state, execCtx, cp, destAgentID)
	if err != nil {
		return err
	}
	if !cp.HomeRestored {
		if err = o.bringBack(ctx, state, execCtx, &cp, request); err != nil {
			return err
		}
	}
	admitTrust := func(ctx context.Context, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
		_, refused := admitAdvancedTrustImport(ctx, o.AdvancedIssuer, request, execCtx.StackName, command, result)
		return refused
	}
	specPath, err := prepareRestoredHome(ctx, o.Sender, state.ReplacementID, request, execCtx.Release, admitTrust)
	if err != nil {
		return fmt.Errorf("prepare the restored home: %w", err)
	}
	if cp.DestinationPlanHash, err = o.planDestination(ctx, state, request, specPath, execCtx.Release); err != nil {
		return fmt.Errorf("plan the restored home: %w", err)
	}
	if cp.DestinationPlanHash != cp.SourcePlanHash {
		// The copy says that the applications are stopped, bound to the plan of
		// the source. Under another plan StackKits neither applies nor starts them.
		return errors.New("the destination plans the home differently than the source, so its stopped applications could not start there")
	}
	cp.DestinationSpecPath = specPath
	return o.persistCheckpoint(ctx, state, cp)
}

func (o *DefaultSupportReplacementStepOps) planDestination(ctx context.Context, state SupportReplacementState, request StackKitLifecycleRequest, specPath string, release stackkitrelease.Release) (string, error) {
	request.Operation, request.SpecPath, request.InventoryJSON = StackKitLifecyclePlan, specPath, nil
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return "", err
	}
	result, _, err := dispatchTypedStackKitOperation(ctx, o.Sender, state.ReplacementID+"-dest", request, release, nil)
	if err != nil {
		return "", err
	}
	return typedStackKitPlanHash(result)
}

// bringBack opens the copy once on the empty destination and refuses one that
// came back with anything missing.
func (o *DefaultSupportReplacementStepOps) bringBack(ctx context.Context, state SupportReplacementState, execCtx supportReplacementExecContext, cp *SupportReplacementCheckpoint, request StackKitLifecycleRequest) error {
	home := execCtx.home(state)
	setToken := func(ctx context.Context, tokenID string) error {
		cp.RestoreReadTokenID = tokenID
		return o.persistCheckpoint(ctx, state, *cp)
	}
	endAccess := func(ctx context.Context) error {
		if cp.RestoreReadTokenID == "" {
			return nil
		}
		if err := o.Copies.EndReadAccess(ctx, cp.RestoreReadTokenID); err != nil {
			return fmt.Errorf("end the access to the copy: %w", err)
		}
		return setToken(ctx, "")
	}
	opener := moveOpener{copies: o.Copies, home: home, copyAt: cp.FinalCopy.At, endLast: endAccess,
		issued: func(tokenID string) error { return setToken(ctx, tokenID) }}
	run := HomeRestoreRun{ID: state.ReplacementID, TenantID: state.TenantID, StackID: state.StackID, JobID: state.ReplacementID, ServerID: state.DestinationServerID, Attempt: 1}
	evidence, err := openHomeOnServer(ctx, opener, o.Sender, run, request, execCtx.Release)
	if err != nil && ctx.Err() != nil {
		// The server goes on reading, and the next run takes its answer.
		return err
	}
	if err == nil {
		err = completeRestore(*evidence, *cp.FinalCopy, home.HoldsPhotos)
	}
	if err != nil {
		return errors.Join(err, endAccess(context.WithoutCancel(ctx)))
	}
	cp.HomeRestored = true
	if err := o.persistCheckpoint(ctx, state, *cp); err != nil {
		return err
	}
	// SettleHome tries again, and the provider ends the access by itself.
	_ = endAccess(ctx)
	return nil
}

func completeRestore(evidence stackkitcommand.HomeRestoreEvidence, final SupportReplacementFinalCopy, holdsPhotos bool) error {
	if evidence.Copy.At.Before(final.At.Truncate(time.Second)) {
		return errors.New("the destination took an older copy than the final one")
	}
	if len(evidence.Missing) > 0 {
		apps := make([]string, 0, len(evidence.Missing))
		for _, missing := range evidence.Missing {
			apps = append(apps, missing.App)
		}
		return fmt.Errorf("the photos of %s did not come back", strings.Join(apps, ", "))
	}
	if holdsPhotos && len(evidence.Photos) == 0 {
		return errors.New("no photo library came back, and this home has one")
	}
	for _, photos := range evidence.Photos {
		if photos.At.Before(final.HomeRecordAt.Truncate(time.Second)) {
			return fmt.Errorf("the destination took older photos of %s than the final ones", photos.App)
		}
	}
	return nil
}

// SettleHome ends what the move opened. It runs again until all of it is done.
func (o *DefaultSupportReplacementStepOps) SettleHome(ctx context.Context, state SupportReplacementState, gone SupportReplacementGoneServer) error {
	cp, err := o.loadCheckpoint(ctx, state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load support replacement checkpoint: %w", err)
	}
	if gone.ServerID == "" && cp.StoreBucket == "" && cp.RestoreReadTokenID == "" {
		return nil
	}
	if o.Copies == nil {
		return errSupportReplacementCopiesMissing
	}
	if cp.RestoreReadTokenID != "" {
		if err := o.Copies.EndReadAccess(ctx, cp.RestoreReadTokenID); err != nil {
			return fmt.Errorf("end the access to the copy: %w", err)
		}
		cp.RestoreReadTokenID = ""
		if err := o.persistCheckpoint(ctx, state, cp); err != nil {
			return err
		}
	}
	if gone.ServerID != "" {
		// Homelab copies a home only while exactly one server answers for it.
		if err := o.Copies.RetireServer(ctx, state.TenantID, gone); err != nil {
			return fmt.Errorf("end the Homelab access of the removed server: %w", err)
		}
	}
	if cp.StoreBucket == "" {
		return nil
	}
	if err := o.Copies.ResumeCopies(ctx, state.TenantID, state.StackID); err != nil {
		return fmt.Errorf("resume the regular copies: %w", err)
	}
	return nil
}
