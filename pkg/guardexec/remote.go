package guardexec

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardlayout"
	"github.com/kombifyio/homelab/pkg/guardrelease"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	capabilityCacheTTL = time.Minute
	// updateSupportReuse is half the time the control plane accepts one proof
	// (runtimehealth.FreshHeartbeatWindow): every second heartbeat measures.
	updateSupportReuse = runtimehealth.FreshHeartbeatWindow / 2
	// syntheticAuthorityMargin extends a self-issued admission past the command
	// timeout, for commands the Guard builds itself (reconciliation).
	syntheticAuthorityMargin = time.Minute
	defaultCommandTimeout    = 30 * time.Minute
	// maxEvidenceResponse bounds the release evidence document a control plane
	// may send: a manifest and two Sigstore bundles.
	maxEvidenceResponse = 4 << 20
)

// Remote is the unprivileged daemon's view of the privileged executor. It
// implements the executor seams the Guard already used in-process, so the
// command path, the journal and the control channel stay as they were while
// every host effect crosses the typed boundary.
type Remote struct {
	runtimeConvergence runtimeConvergence
	Client             *Client
	// HandoffDir is the daemon-writable directory the executor reads from.
	HandoffDir string
	Now        func() time.Time

	mu     sync.Mutex
	caps   []string
	capsAt time.Time
	// terminal is the terminal observation of the cached capability answer.
	terminal *TerminalObservation
	// support is the last proof of the installed runtime for automatic updates.
	support *stackkitcommand.InstalledUpdateSupport
	// Terminal unit convergence (design 8.2): one request at a time, and a
	// back-off after a failed answer.
	terminalConverging bool
	terminalBackoff    time.Duration
	terminalNextTry    time.Time
}

// Back-off of terminal unit convergence after a failed answer.
const (
	terminalConvergeFirstBackoff = time.Minute
	terminalConvergeMaxBackoff   = 30 * time.Minute
)

// NewRemote returns a Remote speaking to the executor socket.
func NewRemote(socket, handoffDir string) *Remote {
	return &Remote{Client: &Client{Socket: socket}, HandoffDir: handoffDir}
}

func (r *Remote) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// Available reports whether the executor answers; the Guard never assumes it.
func (r *Remote) Available(ctx context.Context) bool {
	var status Status
	// A starting daemon also asks the executor to keep the operations
	// executable in step with the Guard executable.
	return r.Client.CallInto(ctx, OpStatus, StatusParams{SyncOperations: true}, &status) == nil && status.Ready
}

// RemoteStatus is the executor's status.
func (r *Remote) RemoteStatus(ctx context.Context) (Status, error) {
	var status Status
	err := r.Client.CallInto(ctx, OpStatus, nil, &status)
	return status, err
}

// Execute runs one typed command through the executor.
func (r *Remote) Execute(ctx context.Context, command *agentpb.StackKitCommand) *agentpb.StackKitResult {
	return r.ExecuteStreaming(ctx, command, nil)
}

// FailureResult is the bounded failure envelope of a command that did not run.
func (r *Remote) FailureResult(command *agentpb.StackKitCommand, err error) *agentpb.StackKitResult {
	return (&agentpkg.StackKitExecutor{}).FailureResult(command, err)
}

// ExecuteStreaming runs one typed command, forwarding its live log records. A
// command the Guard admitted travels with the exact evidence it was admitted
// under; the executor checks it again.
func (r *Remote) ExecuteStreaming(ctx context.Context, command *agentpb.StackKitCommand, sink func(*agentpb.LogEntry)) *agentpb.StackKitResult {
	params, err := r.executeParams(ctx, command)
	if err != nil {
		return r.FailureResult(command, err)
	}
	if stackkitcommand.IsMutatingCommand(command) {
		defer r.forgetCapabilities()
	}
	started := false
	payload, err := r.Client.Call(ctx, OpStackKitExecute, params, func(frame Frame) {
		switch frame.Type {
		case FrameProcess:
			started = true
			if frame.Process != nil {
				if observe, ok := agentpkg.ProcessObserverFrom(ctx); ok {
					observe(agentpkg.ProcessRef{PID: frame.Process.PID, PGID: frame.Process.PGID, StartTicks: frame.Process.StartTicks})
				}
			}
		case FrameLog:
			entry := &agentpb.LogEntry{}
			if sink != nil && protojson.Unmarshal(frame.Payload, entry) == nil {
				sink(entry)
			}
		}
	})
	if err != nil {
		var denial *Error
		switch {
		case ctx.Err() != nil:
			return r.FailureResult(command, ctx.Err())
		case started && (!errors.As(err, &denial) || denial.Code == CodeUnavailable || stackkitcommand.IsOwnerRecoveryOperation(command.GetOperation())):
			// The effect began and the privileged side vanished before a result:
			// the outcome is unknown, not failed. A started recovery command
			// without any result may have left Pocket ID paused.
			return guardbinding.UnknownOutcomeResult(command.GetCommandId(), "executor_lost_after_start")
		default:
			return r.FailureResult(command, err)
		}
	}
	result := &agentpb.StackKitResult{}
	if err := protojson.Unmarshal(payload, result); err != nil {
		return r.FailureResult(command, fmt.Errorf("the executor sent an unreadable result: %w", err))
	}
	return result
}

// PowerApplicationsStop stops the admitted services through the privileged
// executor.
func (r *Remote) PowerApplicationsStop(ctx context.Context, services []string) (PowerStepResult, error) {
	var result PowerStepResult
	err := r.Client.CallInto(ctx, OpPowerApplicationsStop, PowerApplicationsParams{Services: services}, &result)
	return result, err
}

// PowerStorageQuiesce flushes and unmounts the configured mount units through
// the privileged executor.
func (r *Remote) PowerStorageQuiesce(ctx context.Context, units []string) (PowerStepResult, error) {
	var result PowerStepResult
	err := r.Client.CallInto(ctx, OpPowerStorageQuiesce, PowerStorageParams{Units: units}, &result)
	return result, err
}

// PowerOff asks the privileged executor to power the host off.
func (r *Remote) PowerOff(ctx context.Context) error {
	return r.Client.CallInto(ctx, OpPowerOff, nil, &struct{}{})
}

func (r *Remote) executeParams(ctx context.Context, command *agentpb.StackKitCommand) (ExecuteParams, error) {
	var admitted agentpb.StackKitCommand
	if admission, ok := guardbinding.AdmissionFrom(ctx); ok && protojson.Unmarshal(admission.Raw, &admitted) == nil {
		return ExecuteParams{Command: admission.Raw, Binding: admission.Binding, RequireSignedRuntime: admitted.AutomaticPolicyAuthorized || admitted.GetUpdateInspection() != nil}, nil
	}
	// A command the Guard built itself (a reconciliation probe) has no control
	// plane admission; it is bound to its own digest and a short authority.
	raw, err := protojson.Marshal(command)
	if err != nil {
		return ExecuteParams{}, err
	}
	digest, err := guardbinding.CanonicalDigest(raw)
	if err != nil {
		return ExecuteParams{}, err
	}
	timeout := defaultCommandTimeout
	if command.GetTimeoutSeconds() > 0 {
		timeout = time.Duration(command.GetTimeoutSeconds()) * time.Second
	}
	return ExecuteParams{Command: raw, RequireSignedRuntime: command.GetAutomaticPolicyAuthorized() || command.GetUpdateInspection() != nil, Binding: guardbinding.Binding{
		CommandID: command.GetCommandId(), Operation: command.GetOperation().String(), PayloadDigest: digest,
		AuthorityExpiresAt: r.now().Add(timeout + syntheticAuthorityMargin), ContractVersion: guardbinding.LegacyContractVersion,
	}}, nil
}

// InstalledUpdateSupport is a recent measurement, independent of the capability
// cache. A proof names the time it was measured; the control plane judges its age.
func (r *Remote) InstalledUpdateSupport(ctx context.Context) (*stackkitcommand.InstalledUpdateSupport, error) {
	r.mu.Lock()
	kept := r.support
	r.mu.Unlock()
	if kept != nil {
		if age := r.now().Sub(kept.MeasuredAt); age >= 0 && age < updateSupportReuse {
			return kept, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, supportTimeout+time.Second)
	defer cancel()
	var proof stackkitcommand.InstalledUpdateSupport
	if err := r.Client.CallInto(ctx, OpInstalledUpdateSupport, nil, &proof); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.support = &proof
	r.mu.Unlock()
	return &proof, nil
}

// PowerAvailable reports whether the privileged executor admits the UPS power
// sequence. The daemon never starts the controller on an executor that refuses
// the steps, so a policy cannot report a shutdown the host never ran.
func (r *Remote) PowerAvailable() bool {
	for _, capability := range r.capabilities() {
		if capability == PowerCapability {
			return true
		}
	}
	return false
}

func (r *Remote) capabilities() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.capsAt.IsZero() && r.now().Sub(r.capsAt) < capabilityCacheTTL {
		return append([]string(nil), r.caps...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout+3*time.Second)
	defer cancel()
	var response CapabilitiesAnswer
	if err := r.Client.CallInto(ctx, OpStackKitCapabilities, nil, &response); err != nil {
		r.caps, r.capsAt, r.terminal = nil, r.now(), nil
		return nil
	}
	r.caps, r.capsAt, r.terminal = response.Capabilities, r.now(), response.Terminal
	r.noteTerminalUnits()
	return append([]string(nil), r.caps...)
}

// noteTerminalUnits starts terminal unit convergence when a fresh capability
// answer reports the units stale, and after a failed answer once its back-off
// (1 min, doubling, at most 30 min) has passed. The executor decides whether
// the host may converge at all; a refusal is retried on the next answer.
// r.mu is held.
func (r *Remote) noteTerminalUnits() {
	o := r.terminal
	// The executor refuses convergence while the host is in recovery or an
	// update trial is open, on a Guard-only substrate and without the split
	// unit: the daemon does not ask then.
	if o == nil || r.terminalConverging || !o.Split || o.GuardOnly || o.Recovery || o.TrialOpen {
		return
	}
	now := r.now()
	switch o.Units {
	case guardlayout.TerminalUnitsCurrent:
		r.terminalBackoff, r.terminalNextTry = 0, time.Time{}
		return
	case guardlayout.TerminalUnitsFailed:
		if r.terminalBackoff == 0 {
			r.terminalBackoff, r.terminalNextTry = terminalConvergeFirstBackoff, now.Add(terminalConvergeFirstBackoff)
			return
		}
		if now.Before(r.terminalNextTry) {
			return
		}
		r.terminalBackoff = min(2*r.terminalBackoff, terminalConvergeMaxBackoff)
		r.terminalNextTry = now.Add(r.terminalBackoff)
	case guardlayout.TerminalUnitsStale:
		// After a refusal the stale answer waits out the same back-off.
		if now.Before(r.terminalNextTry) {
			return
		}
	default:
		return
	}
	r.terminalConverging = true
	go r.convergeTerminalUnits()
}

// convergeTerminalUnits asks the executor once. After a success or a failure
// the executor recorded, it drops the cached answer, so the next capability
// read reports the outcome (a failure then backs off as failed). A refusal or
// a request that did not reach the executor keeps the cached answer and backs
// off like a failure (1 min, doubling, at most 30 min), so the executor is not
// asked, and does not log, on every capability read.
func (r *Remote) convergeTerminalUnits() {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout+3*time.Second)
	defer cancel()
	var result TerminalUnitsResult
	err := r.Client.CallInto(ctx, OpTerminalUnitsConverge, nil, &result)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.terminalConverging = false
	switch {
	case err == nil, IsCode(err, CodeFailed):
		// The next answer reports current (which resets the back-off) or
		// failed (which continues it).
		r.capsAt = time.Time{}
	default:
		if r.terminalBackoff == 0 {
			r.terminalBackoff = terminalConvergeFirstBackoff
		} else {
			r.terminalBackoff = min(2*r.terminalBackoff, terminalConvergeMaxBackoff)
		}
		r.terminalNextTry = r.now().Add(r.terminalBackoff)
	}
}

// TerminalContainerAvailable reports whether the executor advertises
// TerminalContainerCapability in its cached capability answer: a container
// terminal session can open on this host.
func (r *Remote) TerminalContainerAvailable() bool {
	return slices.Contains(r.capabilities(), TerminalContainerCapability)
}

// TerminalPosture is the application terminal posture of this Guard from the
// cached capability answer (design 9.3). An executor that reports no terminal
// observation predates the terminal: unsupported.
func (r *Remote) TerminalPosture() string {
	r.capabilities()
	r.mu.Lock()
	defer r.mu.Unlock()
	return terminalPosture(r.terminal)
}

func terminalPosture(observation *TerminalObservation) string {
	switch {
	case observation == nil || !observation.Split || observation.GuardOnly || observation.Recovery || observation.TrialOpen:
		// No session can open now: recovery, an open update trial, a
		// Guard-only substrate, the legacy layout, or an executor that
		// predates the terminal.
		return guardbinding.PostureTerminalUnsupported
	case observation.Switch != TerminalSwitchStateOn:
		return guardbinding.PostureTerminalHostOff
	case observation.Engine != TerminalEngineSupported:
		return guardbinding.PostureTerminalEngineUnsupported
	case observation.Units != guardlayout.TerminalUnitsCurrent:
		return guardbinding.PostureTerminalUnitsStale
	}
	return guardbinding.PostureTerminalAvailable
}

// ProbeDocker runs a fixed container probe through the executor. name and args
// are the discovery seam's own spelling; only the two known probes map.
func (r *Remote) ProbeDocker(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "docker" {
		return nil, fmt.Errorf("probe %q is not a container probe", name)
	}
	kind := ""
	for candidate, argv := range dockerProbes {
		if strings.Join(argv, "\x00") == strings.Join(args, "\x00") {
			kind = candidate
		}
	}
	if kind == "" {
		return nil, fmt.Errorf("container probe %v is not on the allowlist", args)
	}
	var response struct {
		Output []byte `json:"output"`
	}
	if err := r.Client.CallInto(ctx, OpProbeDocker, ProbeDockerParams{Kind: kind}, &response); err != nil {
		return nil, dockerProbeError(err)
	}
	return response.Output, nil
}

// HostSecurityVerify asks the executor for a fresh, read-only observation of the
// host security baseline. The result is the raw StackKits command result; the
// caller judges it.
func (r *Remote) HostSecurityVerify(ctx context.Context) (Observation, error) {
	var observation Observation
	err := r.Client.CallInto(ctx, OpHostSecurityVerify, nil, &observation)
	return observation, err
}

// BackupStatus asks the executor for a read-only observation of the local
// backup repository. An executor from before BackupStatusParams takes none and
// always looks.
func (r *Remote) BackupStatus(ctx context.Context, params BackupStatusParams) (Observation, error) {
	var observation Observation
	if params.Known {
		err := r.Client.CallInto(ctx, OpBackupStatus, params, &observation)
		if !IsCode(err, CodeInvalidRequest) {
			return observation, err
		}
	}
	err := r.Client.CallInto(ctx, OpBackupStatus, nil, &observation)
	return observation, err
}

// ConnectorStatus asks the executor for a read-only observation of the kombify
// connector's service.
func (r *Remote) ConnectorStatus(ctx context.Context) (Observation, error) {
	var observation Observation
	err := r.Client.CallInto(ctx, OpConnectorStatus, nil, &observation)
	return observation, err
}

// HouseholdList asks the executor for a read-only observation of the household
// identities of the node workspace.
func (r *Remote) HouseholdList(ctx context.Context) (Observation, error) {
	var observation Observation
	err := r.Client.CallInto(ctx, OpHouseholdList, nil, &observation)
	return observation, err
}

// ObserveHome asks the executor which StackKits home is installed on this host.
func (r *Remote) ObserveHome(ctx context.Context) (nodehome.Observation, error) {
	var home nodehome.Observation
	err := r.Client.CallInto(ctx, OpHomeObserve, nil, &home)
	return home, err
}

// ResumeIdentityRuntime asks the executor to unpause what an interrupted
// recovery command left paused.
func (r *Remote) ResumeIdentityRuntime(ctx context.Context) (Observation, error) {
	var observation Observation
	err := r.Client.CallInto(ctx, OpRecoveryResume, nil, &observation)
	return observation, err
}

// InterruptedBackups asks the executor which backups keep applications stopped
// and how the named one ended.
func (r *Remote) InterruptedBackups(ctx context.Context, operationID string) (BackupInterruption, error) {
	var result BackupInterruption
	err := r.Client.CallInto(ctx, OpBackupInterrupted, BackupOperationParams{OperationID: operationID}, &result)
	return result, err
}

// ResumeBackup asks the executor to finish one interrupted backup.
func (r *Remote) ResumeBackup(ctx context.Context, operationID string) (BackupInterruption, error) {
	var result BackupInterruption
	err := r.Client.CallInto(ctx, OpBackupResume, BackupOperationParams{OperationID: operationID}, &result)
	return result, err
}

// ProbeDockerKind runs one of the executor's fixed container probes by its kind
// (containers or stats).
func (r *Remote) ProbeDockerKind(ctx context.Context, kind string) ([]byte, error) {
	var response struct {
		Output []byte `json:"output"`
	}
	if err := r.Client.CallInto(ctx, OpProbeDocker, ProbeDockerParams{Kind: kind}, &response); err != nil {
		return nil, dockerProbeError(err)
	}
	return response.Output, nil
}

// Keep verified executable absence typed across the privileged wire. Generic
// executor failures and truncation never become a not-applicable runtime.
func dockerProbeError(err error) error {
	if IsCode(err, CodeNotFound) {
		return errors.Join(exec.ErrNotFound, err)
	}
	return err
}

// ReadManifest reads one allowlisted host manifest through the executor. A
// missing file is os.ErrNotExist, like a direct read.
func (r *Remote) ReadManifest(ctx context.Context, path string) ([]byte, error) {
	var response struct {
		Content []byte `json:"content"`
	}
	if err := r.Client.CallInto(ctx, OpProbeFile, ProbeFileParams{Path: path}, &response); err != nil {
		if IsCode(err, CodeNotFound) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	return response.Content, nil
}

// EnsureRuntime converges the StackKits runtime to the bundle the control plane
// publishes.
func (r *Remote) EnsureRuntime(ctx context.Context, cfg agentpkg.StackKitRuntimeBootstrapConfig) error {
	_, err := r.EnsureRuntimeEvidence(ctx, cfg)
	return err
}

// InstalledRuntimeMatches reports whether the currently installed, verified
// StackKits runtime matches pin without triggering a candidate download.
func (r *Remote) InstalledRuntimeMatches(ctx context.Context, pin *agentpb.StackKitReleasePin) bool {
	if r == nil || r.Client == nil || pin == nil {
		return false
	}
	var description RuntimeDescription
	if err := r.Client.CallInto(ctx, OpRuntimeDescribe, nil, &description); err != nil {
		return false
	}
	return description.MatchesRelease(pin)
}

// EnsureRuntimeEvidence downloads the published bundle with the Guard's
// credential and lets the executor install it.
func (r *Remote) EnsureRuntimeEvidence(ctx context.Context, cfg agentpkg.StackKitRuntimeBootstrapConfig) (agentpkg.StackKitRuntimeConvergenceResult, error) {
	cfg.StageDir = r.HandoffDir
	boundary := runtimeBoundary{
		describe: func(ctx context.Context) (RuntimeDescription, error) {
			var result RuntimeDescription
			err := r.Client.CallInto(ctx, OpRuntimeDescribe, nil, &result)
			return result, err
		},
		preflight: func(ctx context.Context, p RuntimeInstallParams) (RuntimeAdmission, error) {
			var result RuntimeAdmission
			err := r.Client.CallInto(ctx, OpRuntimePreflight, p, &result)
			return result, err
		},
		install: func(ctx context.Context, p RuntimeInstallParams) (RuntimeEvidence, error) {
			var result RuntimeEvidence
			defer r.forgetCapabilities()
			err := r.Client.CallInto(ctx, OpRuntimeInstall, p, &result)
			return result, err
		},
	}
	return r.runtimeConvergence.converge(ctx, cfg, boundary, r.Now)
}

// UpdateDeniedError reports that the executor refused a candidate release on
// policy (signature, freshness, digest, revocation, downgrade, failed trial).
// The installed Guard keeps running.
type UpdateDeniedError struct {
	Code    string
	Message string
}

func (e *UpdateDeniedError) Error() string { return "update denied: " + e.Code + ": " + e.Message }

// releaseEvidence is the signed release document of the control plane.
type releaseEvidence struct {
	CandidateIntent    *guardrelease.CandidateRuntimeIntent `json:"candidate_intent,omitempty"`
	CandidateAdmission *guardbinding.Binding                `json:"candidate_admission,omitempty"`
	Manifest           string                               `json:"manifest"`
	ManifestBundle     json.RawMessage                      `json:"manifest_bundle"`
	ArtifactBundle     json.RawMessage                      `json:"artifact_bundle"`
	SHA256             string                               `json:"sha256"`
	Version            string                               `json:"version"`
}

// EnsureHomelabRuntime converges the Guard executables to the signed release
// the control plane publishes. The unprivileged daemon downloads; the executor
// alone authenticates, stages and switches. It never installs an artifact the
// control plane merely vouches for.
func (r *Remote) EnsureHomelabRuntime(ctx context.Context, cfg agentpkg.HomelabRuntimeConvergenceConfig) (agentpkg.HomelabRuntimeConvergenceResult, error) {
	result := agentpkg.HomelabRuntimeConvergenceResult{Version: strings.TrimSpace(cfg.Version)}
	cfg.StageDir = r.HandoffDir
	localDigest, _ := agentpkg.DigestInstalledExecutable(cfg.AgentPath)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	evidence, err := fetchReleaseEvidence(ctx, client, cfg)
	if err != nil {
		return result, err
	}
	if evidence != nil && evidence.SHA256 == localDigest {
		// The installed executable is the one the signed release names.
		return r.confirmCurrent(ctx, result, evidence)
	}
	// policyRefusal reports an executor refusal of this candidate on policy. The
	// running Guard is unchanged and stays usable; the refusal is reported, not
	// treated as an outage.
	policyRefusal := func(err error) error {
		var refusal *Error
		if errors.As(err, &refusal) && refusal.Code != CodeUnavailable && refusal.Code != CodeFailed && refusal.Code != CodeRecoveryNeeded {
			result.SHA256 = localDigest
			return &UpdateDeniedError{Code: refusal.Code, Message: refusal.Message}
		}
		return err
	}
	params := StageParams{}
	if evidence != nil {
		manifest, decodeErr := base64.StdEncoding.DecodeString(evidence.Manifest)
		if decodeErr != nil {
			return result, fmt.Errorf("the release manifest is not base64: %w", decodeErr)
		}
		files := map[string][]byte{"release-manifest.json": manifest, "release-manifest.sigstore.json": evidence.ManifestBundle, "release-artifact.sigstore.json": evidence.ArtifactBundle}
		for name, content := range files {
			if err := writeHandoffFile(r.HandoffDir, name, content); err != nil {
				return result, err
			}
		}
		params.ManifestFile, params.ManifestBundleFile, params.ArtifactBundleFile = "release-manifest.json", "release-manifest.sigstore.json", "release-artifact.sigstore.json"
		// A release this host refuses anyway (downgrade, floor, revocation, a
		// candidate in its failed-trial or denial cooldown) is not downloaded:
		// downloading it every convergence cycle only to be refused at Stage
		// exhausted the control plane's download budget and answered every
		// further cycle with 429.
		if err := r.Client.CallInto(ctx, OpUpdatePreflight, UpdatePreflightParams{
			ManifestFile: params.ManifestFile, ManifestBundleFile: params.ManifestBundleFile, SHA256: evidence.SHA256,
		}, nil); err != nil {
			return result, policyRefusal(err)
		}
	} else if err := r.Client.CallInto(ctx, OpUpdatePreflight, UpdatePreflightParams{}, nil); err != nil {
		// No signed release (a self-hosted control plane without one): an
		// executor that admits only signed releases refuses whatever arrives,
		// so nothing is downloaded for it.
		return result, policyRefusal(err)
	}
	artifactPath, digest, artifactVersion, notModified, err := agentpkg.FetchHomelabRuntimeArtifact(ctx, cfg, localDigest)
	if err != nil {
		return result, err
	}
	if notModified {
		result.SHA256 = localDigest
		return result, nil
	}
	defer func() { _ = os.Remove(artifactPath) }()
	params.ArtifactFile = filepath.Base(artifactPath)
	if evidence != nil && evidence.SHA256 != digest {
		return result, errors.New("the control plane's signed release does not name the artifact it served")
	}
	if evidence == nil {
		// No signed release: only a host whose executor was configured to admit
		// unsigned local builds accepts this, with the version the control
		// plane announced for the artifact.
		params.Version = artifactVersion
	}
	var staged StageResult
	if err := r.Client.CallInto(ctx, OpUpdateStage, params, &staged); err != nil {
		return result, policyRefusal(err)
	}
	result.SHA256 = staged.SHA256
	if staged.AlreadyCurrent {
		return result, nil
	}
	// The commit restarts this Guard. The hold stays until then.
	release, err := cfg.Hold(ctx)
	if err != nil {
		return result, err
	}
	if err := r.Client.CallInto(ctx, OpUpdateCommit, CommitParams{Version: staged.Version, SHA256: staged.SHA256}, nil); err != nil {
		release()
		return result, err
	}
	result.AgentUpdated = true
	result.Version = staged.Version
	return result, nil
}

func (r *Remote) confirmCurrent(ctx context.Context, result agentpkg.HomelabRuntimeConvergenceResult, evidence *releaseEvidence) (agentpkg.HomelabRuntimeConvergenceResult, error) {
	result.SHA256 = evidence.SHA256
	// Keep the operations executable in step with the Guard executable.
	var status Status
	_ = r.Client.CallInto(ctx, OpStatus, StatusParams{SyncOperations: true}, &status)
	return result, nil
}

// fetchReleaseEvidence asks the control plane for the signed release manifest
// and signature bundles next to the binary. A nil evidence with no error means
// this control plane publishes no signed release.
func fetchReleaseEvidence(ctx context.Context, client *http.Client, cfg agentpkg.HomelabRuntimeConvergenceConfig) (*releaseEvidence, error) {
	evidenceURL, err := releaseEvidenceURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, evidenceURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.AgentToken))
	request.Header.Set("X-Kombify-Runtime-Agent-ID", strings.TrimSpace(cfg.RuntimeAgentID))
	request.Header.Set("X-Kombify-Tenant-ID", strings.TrimSpace(cfg.TenantID))
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return nil, nil
	case http.StatusOK:
	default:
		return nil, &agentpkg.ArtifactHTTPError{Operation: "release evidence request", StatusCode: response.StatusCode, RetryAfter: agentpkg.ArtifactRetryAfter(response.Header.Get("Retry-After"), time.Now())}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxEvidenceResponse+1))
	if err != nil || len(body) > maxEvidenceResponse {
		return nil, errors.New("the release evidence is unreadable or exceeds its bound")
	}
	var envelope struct {
		Data releaseEvidence `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode release evidence: %w", err)
	}
	evidence := envelope.Data
	if len(evidence.SHA256) != sha256.Size*2 || evidence.Manifest == "" || len(evidence.ManifestBundle) == 0 || len(evidence.ArtifactBundle) == 0 {
		return nil, errors.New("the release evidence is incomplete")
	}
	if _, err := hex.DecodeString(evidence.SHA256); err != nil {
		return nil, errors.New("the release evidence names no sha256")
	}
	return &evidence, nil
}

// ReleaseEvidenceAvailable reports whether the control plane publishes a signed
// Guard release. A Guard on the privilege-split layout can neither update nor
// install a StackKits runtime without one, so a root Guard migrates only when it
// does.
func ReleaseEvidenceAvailable(ctx context.Context, client *http.Client, cfg agentpkg.HomelabRuntimeConvergenceConfig) (bool, error) {
	if client == nil {
		client = &http.Client{Timeout: time.Minute}
	}
	evidence, err := fetchReleaseEvidence(ctx, client, cfg)
	return evidence != nil, err
}

// releaseEvidenceURL derives the evidence endpoint from the binary endpoint.
func releaseEvidenceURL(binaryURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(binaryURL))
	if err != nil {
		return "", errors.New("the artifact URL is not a control-plane artifact endpoint")
	}
	for _, endpoint := range []string{"/api/v1/agent/binary/", "/api/v1/agent/stackkit-release/"} {
		if strings.Contains(parsed.Path, endpoint) {
			parsed.Path = strings.Replace(parsed.Path, endpoint, "/api/v1/agent/release-evidence/", 1)
			return parsed.String(), nil
		}
	}
	return "", errors.New("the artifact URL is not a control-plane artifact endpoint")
}

func writeHandoffFile(dir, name string, content []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, name), content, 0o600)
}

// ConfirmTrial records that the running Guard completed an authenticated round
// trip. The supervising executor keeps the new Guard only when it sees this.
func ConfirmTrial(handoffDir, runningVersion string, now time.Time) error {
	raw, err := os.ReadFile(filepath.Join(handoffDir, HandoffTrialFile))
	if err != nil {
		return nil // no trial is running
	}
	var trial struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &trial) != nil || trial.ID == "" {
		return nil
	}
	if strings.TrimSpace(trial.Version) != strings.TrimSpace(runningVersion) {
		// The running Guard is not the candidate; it confirms nothing.
		return nil
	}
	return writeFileAtomic(filepath.Join(handoffDir, HandoffTrialReadyFile), mustJSON(TrialReady{TrialID: trial.ID, Version: trial.Version, At: now.UTC()}), 0o600)
}

func mustJSON(value any) []byte {
	raw, _ := json.Marshal(value)
	return raw
}

// ReadUpdateStatus returns the executor's published update status.
func ReadUpdateStatus(handoffDir string) UpdateStatus {
	raw, err := os.ReadFile(filepath.Join(handoffDir, HandoffStatusFile))
	if err != nil {
		return UpdateStatus{}
	}
	var status UpdateStatus
	if json.Unmarshal(raw, &status) != nil {
		return UpdateStatus{}
	}
	return status
}

// RotateBindingPins hands the executor one signed pin rotation.
func (r *Remote) RotateBindingPins(ctx context.Context, params BindingPinsRotateParams) error {
	return r.Client.CallInto(ctx, OpBindingPinsRotate, params, nil)
}
