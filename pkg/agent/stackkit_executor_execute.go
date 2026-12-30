package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// stackKitExecution belongs to one command. Its locks span preparation,
// child execution and cleanup, except while resolving an old release pin.
type stackKitExecution struct {
	executor        *StackKitExecutor
	command         *agentpb.StackKitCommand
	sink            func(*agentpb.LogEntry)
	result          *agentpb.StackKitResult
	started         time.Time
	timeout         time.Duration
	recovery        bool
	recoveryFailure string

	readLocked bool
	unlock     func()
	release    stackkitrelease.Release
	args       []string
	workDir    string
	eventPath  string
	tempFiles  []string
}

func (executor *StackKitExecutor) execute(ctx context.Context, command *agentpb.StackKitCommand, sink func(*agentpb.LogEntry)) (answer *agentpb.StackKitResult) {
	run := &stackKitExecution{
		executor: executor, command: command, sink: sink,
		recovery:        command != nil && stackkitcommand.IsOwnerRecoveryOperation(command.Operation),
		recoveryFailure: stackkitcommand.OwnerRecoveryNotStarted,
	}
	if run.recovery {
		// Whatever a recovery command prints stays in this process: no live
		// log, and only a fixed reason for a failure.
		run.sink = nil
		defer func() {
			if _, unknown := guardbinding.IsUnknownOutcome(answer); !unknown {
				answer = stackkitcommand.OwnerRecoveryAnswer(run.command, answer, run.recoveryFailure)
			}
		}()
	}
	executor.mu.RLock()
	run.readLocked = true
	defer func() {
		if run.readLocked {
			executor.mu.RUnlock()
		}
	}()
	run.started = time.Now().UTC()
	run.result = &agentpb.StackKitResult{
		CommandResultSchemaVersion: stackKitCommandResultVersion,
		EventsSchemaVersion:        stackKitRolloutEventVersion,
		StartedAtUnix:              run.started.Unix(),
	}
	if run.command != nil {
		run.result.CommandId = run.command.CommandId
		run.result.Release = cloneStackKitReleasePin(run.command.Release)
	}
	if command != nil && stackkitcommand.IsGuardHostOperation(command.Operation) {
		// The Guard runs these itself with fixed argv, not the pinned CLI, so
		// they need neither the release cache nor the runtime lock.
		return run.hostOperation(ctx)
	}
	if command != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT {
		// The Guard makes this key itself: an empty server has no StackKits
		// identity that could.
		return run.restoreRecipient()
	}
	return run.executeCLI(ctx)
}

func (run *stackKitExecution) failure(err error) *agentpb.StackKitResult {
	return finishStackKitResult(run.result, run.command, nil, nil, err, run.started)
}

func (run *stackKitExecution) hostOperation(ctx context.Context) *agentpb.StackKitResult {
	if err := stackkitcommand.ValidateCommand(run.command); err != nil {
		return run.executor.FailureResult(run.command, err)
	}
	// A host action is one governed RIL primitive: the Gateway proof binds
	// exactly this verb, object, node and identity, and is verified here
	// immediately before the Guard acts. A list runs without a proof.
	if stackkitcommand.IsGuardHostMutation(run.command.Operation) {
		if err := verifyHostMutation(ctx, run.command); err != nil {
			return run.executor.FailureResult(run.command, err)
		}
	}
	return executeHostOperation(ctx, run.command, run.started)
}

func (run *stackKitExecution) restoreRecipient() *agentpb.StackKitResult {
	if err := stackkitcommand.ValidateCommand(run.command); err != nil {
		return run.failure(err)
	}
	answer, err := makeHomeRestoreRecipient(run.command, time.Now())
	return finishStackKitResult(run.result, run.command, answer, nil, err, run.started)
}

func (run *stackKitExecution) executeCLI(ctx context.Context) *agentpb.StackKitResult {
	command, executor := run.command, run.executor
	run.timeout = defaultStackKitCommandTimeout
	if command != nil && command.TimeoutSeconds > 0 {
		run.timeout = time.Duration(command.TimeoutSeconds) * time.Second
	}
	// The Gateway claim admits only the start of the process: it is verified
	// here and again immediately before the OS process boundary. The process
	// itself is bounded by the command's own timeout, never by the short claim
	// lifetime, so a restart or an upgrade is not killed when its claim expires.
	if command != nil && command.RilExecutionProof != nil {
		if _, err := nodeproof.Verify(ctx, command, rilPurposeKeyFile(), time.Now().UTC()); err != nil {
			return run.failure(err)
		}
	}
	if command != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE {
		// A stopping Guard ends the update as a cancellation does and waits for
		// it: the CLI then brings back the application it stopped.
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGTERM)
		defer stop()
	}
	runCtx, cancel := context.WithTimeout(ctx, run.timeout)
	defer cancel()
	var lockErr error
	run.unlock, lockErr = executor.lockRuntime(runCtx, false)
	if lockErr != nil {
		return run.failure(lockErr)
	}
	defer func() {
		if run.unlock != nil {
			run.unlock()
		}
	}()

	return run.prepareAndRun(ctx, runCtx)
}

func (run *stackKitExecution) prepareAndRun(ctx, runCtx context.Context) *agentpb.StackKitResult {
	removeTempFiles := run.tempFileCleaner()
	err := run.prepare(runCtx)
	if errors.Is(err, stackkitrelease.ErrPreRenamePublicPin) {
		removeTempFiles(run.tempFiles)
		if run.eventPath != "" {
			_ = os.Remove(run.eventPath)
		}
		repairErr, lockErr := run.resolvePin(runCtx)
		if lockErr != nil {
			return run.failure(lockErr)
		}
		if repairErr != nil {
			err = fmt.Errorf("resolve pinned StackKits release: %w", repairErr)
			run.eventPath, run.tempFiles = "", nil
		} else {
			err = run.prepare(runCtx)
		}
	}
	if run.eventPath != "" {
		defer func() { _ = os.Remove(run.eventPath) }()
	}
	// The capability and candidate files exist only for this invocation.
	defer removeTempFiles(run.tempFiles)
	if err == nil && run.command != nil && !stackkitcommand.IsHostOperation(run.command.Operation) {
		// The command may install, move or remove the home, and it runs as root
		// in a folder that can belong to the person who installed it.
		defer forgetStackKitHome()
		defer returnHomeToOwner(run.workDir)
	}
	if run.workDir != "" && run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT {
		bundlePath := filepath.Join(run.workDir, filepath.FromSlash(stackKitAdvancedTrustBundlePath))
		defer func() { _ = os.Remove(bundlePath) }()
	}
	if run.workDir != "" && run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL {
		requestPath := filepath.Join(run.workDir, filepath.FromSlash(stackKitAgentLinkRequestPath))
		defer func() { _ = os.Remove(requestPath) }()
	}
	if err != nil {
		return run.failure(err)
	}
	return run.executePrepared(ctx, runCtx)
}

func (run *stackKitExecution) tempFileCleaner() func([]string) {
	command := run.command
	// A hand-off step's files are removed through its confined workspace, so
	// cleanup never follows a directory swapped for a symlink meanwhile.
	removeTempFiles := removeStackKitTempFiles
	if command != nil && stackkitcommand.IsHandoffOperation(command.Operation) {
		workingDirectory := command.WorkingDirectory
		removeTempFiles = func(files []string) { removeStackKitHandoffFiles(workingDirectory, files) }
	}
	return removeTempFiles
}

func (run *stackKitExecution) prepare(ctx context.Context) error {
	var err error
	run.release, run.args, run.workDir, run.eventPath, run.tempFiles, err = run.executor.prepare(ctx, run.command)
	return err
}

// Release both shared locks before requesting an exclusive repair. Reacquire
// them in the original order even if the repair itself failed.
func (run *stackKitExecution) resolvePin(ctx context.Context) (repairErr, lockErr error) {
	run.unlock()
	run.unlock = nil
	run.readLocked = false
	run.executor.mu.RUnlock()
	_, repairErr = run.executor.resolveInstalledRelease(ctx)
	run.executor.mu.RLock()
	run.readLocked = true
	run.unlock, lockErr = run.executor.lockRuntime(ctx, false)
	return repairErr, lockErr
}

func (run *stackKitExecution) executePrepared(ctx, runCtx context.Context) *agentpb.StackKitResult {
	if stackkitcommand.IsHomeAddressOperation(run.command.Operation) {
		return run.homeAddress(runCtx)
	}
	if run.command.HomeReach == stackkitcommand.HomeReachCheck {
		return run.checkHomeReach()
	}
	resume, err := interruptedStackKitUpgrade(run.workDir, run.command)
	if err != nil {
		return run.failure(err)
	}
	if resume.settle != nil {
		if answer := run.settleUpgrade(runCtx, resume.settle); answer != nil {
			return answer
		}
	}
	if resume.forward != nil {
		if run.args, err = withStackKitOperationArgs(run.args, resume.forward); err != nil {
			return run.failure(err)
		}
	}
	return run.executeProcess(ctx, runCtx)
}

func (run *stackKitExecution) homeAddress(runCtx context.Context) *agentpb.StackKitResult {
	// The answer is made here from what the home holds; what the CLI prints
	// stays on this server.
	receipt := run.release.Receipt()
	run.result.Release = stackKitReleasePinFromReceipt(receipt)
	var document []byte
	answer, err := runHomeAddress(runCtx, run.release.BinaryPath(), run.workDir, run.args, run.command)
	if err == nil {
		document, err = stackkitcommand.HomeAddressEnvelope(answer)
	}
	return finishStackKitResult(run.result, run.command, document, &receipt, err, run.started)
}

func (run *stackKitExecution) checkHomeReach() *agentpb.StackKitResult {
	// Nothing runs for it: the answer is the home's setup as it is.
	receipt := run.release.Receipt()
	run.result.Release = stackKitReleasePinFromReceipt(receipt)
	document, err := homeReachAnswer(run.workDir, run.command, nil, "", nil)
	finished := finishStackKitResult(run.result, run.command, document, &receipt, err, run.started)
	if finished.Success {
		if err := attachHomeReachSetup(run.workDir, run.command, finished); err != nil {
			return finishStackKitResult(run.result, run.command, nil, &receipt, err, run.started)
		}
	}
	return finished
}

func (run *stackKitExecution) settleUpgrade(runCtx context.Context, operation []string) *agentpb.StackKitResult {
	settleArgs, err := withStackKitOperationArgs(run.args, operation)
	if err != nil {
		return run.failure(err)
	}
	settled := newBoundedStackKitBuffer(maxStackKitCommandOutputBytes)
	answer := newBoundedStackKitBuffer(maxStackKitCommandOutputBytes)
	settle := newStackKitProcess(runCtx, run.release.BinaryPath(), settleArgs...)
	settle.Dir, settle.Env = run.workDir, stackKitChildEnvironment(os.Environ())
	settle.Stdout, settle.Stderr = answer, settled
	if err := settle.Run(); err != nil {
		run.result.Stderr = secrets.Redact(settled.String())
		if runCtx.Err() != nil {
			err = fmt.Errorf(stackKitTimedOut+"%s: %w", run.timeout, runCtx.Err())
		}
		return finishStackKitResult(run.result, run.command, []byte(secrets.Redact(answer.String())), nil, fmt.Errorf("return the interrupted StackKits upgrade to its previous release: %w", err), run.started)
	}
	if stackKitDataReturned([]byte(answer.String())) {
		// The release failed on this home and the data went back. The owner
		// reads that first; this command does not install it once more.
		return finishStackKitResult(run.result, run.command, []byte(secrets.Redact(answer.String())), nil, errStackKitDataReturned, run.started)
	}
	return nil
}

func (run *stackKitExecution) collectResult(stdout, stderr *boundedStackKitBuffer, runErr error) *agentpb.StackKitResult {
	events, eventsErr := readStackKitEvents(run.eventPath)
	if eventsErr != nil {
		if runErr == nil {
			runErr = eventsErr
		} else {
			runErr = fmt.Errorf("%v; %w", runErr, eventsErr)
		}
	}

	receipt := run.release.Receipt()
	run.result.Release = stackKitReleasePinFromReceipt(receipt)
	run.result.ExitCode = clampIntToInt32(exitCode(runErr))
	run.result.Stderr = secrets.Redact(stderr.String())
	run.result.EventsJsonl = events
	publicOutput := []byte(secrets.Redact(stdout.String()))
	if stackkitcommand.CarriesTransientIdentityResult(run.command) || run.recovery {
		publicOutput, runErr = publicIdentityOutput(run.command, []byte(stdout.String()), runErr)
	}
	homeReach := stackkitcommand.IsHomeReachOperation(run.command.Operation)
	if homeReach {
		// A change that did not get through still answers with the home's setup.
		// Only a home whose setup cannot be read makes the step itself fail.
		if publicOutput, runErr = homeReachAnswer(run.workDir, run.command, []byte(stdout.String()), stderr.String(), runErr); runErr == nil {
			run.result.ExitCode = 0
		}
	}
	publicOutput, handoffDocument, runErr := run.collectDocuments(stdout, publicOutput, runErr)
	finished := finishStackKitResult(run.result, run.command, publicOutput, &receipt, runErr, run.started)
	if !finished.Success {
		return finished
	}
	if err := run.attachCandidates(finished, homeReach, stdout); err != nil {
		return finishStackKitResult(run.result, run.command, nil, &receipt, err, run.started)
	}
	if len(handoffDocument) != 0 {
		finished.HandoffDocument = handoffDocument
	}
	if err := run.attachWorkspace(finished); err != nil {
		return finishStackKitResult(run.result, run.command, publicOutput, &receipt, err, run.started)
	}
	if err := run.attachPlan(finished); err != nil {
		return finishStackKitResult(run.result, run.command, nil, &receipt, err, run.started)
	}
	if stackkitcommand.CarriesTransientIdentityResult(run.command) {
		finished.SensitiveResultJson = []byte(stdout.String())
	}
	return finished
}

func (run *stackKitExecution) collectDocuments(stdout *boundedStackKitBuffer, publicOutput []byte, runErr error) ([]byte, []byte, error) {
	var handoffDocument []byte
	if stackkitcommand.IsHandoffOperation(run.command.Operation) && runErr == nil {
		// The documents are public by contract and must reach the other node
		// unredacted, so they are read from the CLI's own output, not from the
		// redacted copy.
		document, envelope, handoffErr := collectStackKitHandoff(run.workDir, run.command, []byte(stdout.String()))
		if handoffErr != nil {
			runErr = handoffErr
		} else {
			handoffDocument, publicOutput = document, envelope
		}
	}
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
		// Public signed documents travel unredacted inside the one transfer
		// envelope (as federation hand-off documents do).
		envelope, collectErr := collectApplicationTransferDocument(run.workDir, run.command, []byte(stdout.String()), run.tempFiles, runErr)
		switch {
		case collectErr != nil && runErr == nil:
			runErr = collectErr
		case collectErr == nil:
			publicOutput = envelope
		}
	}
	return publicOutput, handoffDocument, runErr
}

func (run *stackKitExecution) attachCandidates(finished *agentpb.StackKitResult, homeReach bool, stdout *boundedStackKitBuffer) error {
	if homeReach {
		if err := attachHomeReachSetup(run.workDir, run.command, finished); err != nil {
			return err
		}
	}
	switch run.command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_REMOVE:
		return attachUseCaseRemoveCandidate(run.command, finished, []byte(stdout.String()), run.tempFiles)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_CONFIGURE:
		return attachUseCaseConfigureCandidate(run.command, finished, []byte(stdout.String()), run.tempFiles)
	}
	return nil
}

func (run *stackKitExecution) attachWorkspace(finished *agentpb.StackKitResult) error {
	if run.command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE {
		digest, err := stackKitChangeSetRecordDigest(run.workDir, finished.CommandResultJson)
		if err != nil {
			return err
		}
		finished.AdvancedChangeSetSha256 = digest
	}
	switch run.command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_INIT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:
		finished.WorkspaceRevision = stackKitWorkspaceRevision(run.workDir, run.command)
		// Provenance enrichment is optional. An unavailable observation leaves
		// the native target opaque; it cannot fail an otherwise successful deploy.
		_ = attachCommittedStackSpecSnapshot(run.workDir, run.command, finished)
	}
	return nil
}

func (run *stackKitExecution) attachPlan(finished *agentpb.StackKitResult) error {
	command := run.command
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN || command.StackkitInstanceId == "" {
		return nil
	}
	if command.SourceGenerationInspection {
		if err := attachSourceGenerationInspection(finished); err != nil {
			return err
		}
	}
	if err := attachManagedBackupPlan(run.workDir, command.StackkitInstanceId, finished); err != nil {
		return err
	}
	if command.SourceGenerationInspection {
		if _, _, err := stackkitcommand.ManagedSourceGenerationBackupPlan(finished, command.StackkitInstanceId); err != nil {
			return err
		}
	}
	return nil
}
