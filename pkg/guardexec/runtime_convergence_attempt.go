package guardexec

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/guardrelease"
)

const runtimeCandidateSchema = "homelab.runtime-candidate/v1"

// runtimeAttempt is one convergence attempt over the Guard's single candidate
// record and file.
type runtimeAttempt struct {
	cfg           agentpkg.StackKitRuntimeBootstrapConfig
	boundary      runtimeBoundary
	clock         func() time.Time
	scope         string
	recordPath    string
	candidatePath string
	state         runtimeCandidate
}

// openRuntimeAttempt reads the candidate record and drops one that belongs to
// another control plane, tenant or agent.
func openRuntimeAttempt(cfg agentpkg.StackKitRuntimeBootstrapConfig, b runtimeBoundary, clock func() time.Time) (*runtimeAttempt, error) {
	if cfg.StageDir == "" {
		return nil, errors.New("runtime convergence needs its private handoff directory")
	}
	if err := os.MkdirAll(cfg.StageDir, 0700); err != nil {
		return nil, err
	}
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(cfg.URL+"\x00"+cfg.TenantID+"\x00"+cfg.RuntimeAgentID)))
	a := &runtimeAttempt{
		cfg:           cfg,
		boundary:      b,
		clock:         clock,
		scope:         scope,
		recordPath:    filepath.Join(cfg.StageDir, runtimeCandidateRecord),
		candidatePath: filepath.Join(cfg.StageDir, runtimeCandidateFile),
		state:         runtimeCandidate{Schema: runtimeCandidateSchema, Scope: scope},
	}
	if err := a.loadRecord(); err != nil {
		return nil, err
	}
	if a.state.Scope != scope {
		if err := a.clear(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// run answers with the installed runtime identity or an error, never neither.
func (a *runtimeAttempt) run(ctx context.Context, now time.Time) (*agentpkg.StackKitRuntimeConvergenceResult, error) {
	description, err := a.describeInstalled(ctx, now)
	if err != nil {
		return nil, err
	}
	params, err := a.signedParams(ctx)
	if err != nil {
		return nil, err
	}
	admission, err := a.boundary.preflight(ctx, params)
	if err != nil {
		return nil, a.fail(err)
	}
	if admission.InstalledCurrent && description.Valid {
		return a.settle(description, nil)
	}
	if err = a.bindIdentity(admission); err != nil {
		return nil, err
	}
	a.cfg.Damaged = description.Damaged
	served, err := a.stageCandidate(ctx, params, admission, description)
	if served != nil || err != nil {
		return served, err
	}
	return a.install(ctx, params, admission)
}

func (a *runtimeAttempt) loadRecord() error {
	raw, err := readBounded(a.recordPath, 16<<10)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := decodeStrict(raw, &a.state); err != nil || a.state.Schema != runtimeCandidateSchema || a.state.Failures < 0 || a.state.Failures > 32 {
		return errors.New("runtime candidate record is invalid")
	}
	return nil
}

func (a *runtimeAttempt) clear() error {
	for _, path := range []string{a.candidatePath, a.recordPath} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	a.state = runtimeCandidate{Schema: runtimeCandidateSchema, Scope: a.scope}
	return nil
}

func (a *runtimeAttempt) fail(cause error) error {
	a.state.Failures = min(a.state.Failures+1, 32)
	delay := runtimeBackoff(a.state.Failures)
	var status *agentpkg.ArtifactHTTPError
	if errors.As(cause, &status) {
		delay = max(delay, status.RetryAfter)
	}
	// Start the retry window when the failed operation returned. Describe,
	// signed evidence and an HTTP refusal can consume minutes after entry.
	a.state.NextAttempt = a.clock().UTC().Add(min(delay, 24*time.Hour))
	a.state.Outcome = "refused_or_unknown"
	if err := writeJSONAtomic(a.recordPath, a.state, 0600); err != nil {
		// Still a retry: on a full disk the installed release keeps
		// answering, which is how the owner finds what fills it.
		cause = fmt.Errorf("%w; persist runtime retry: %v", cause, err)
	}
	return &runtimeRetry{After: a.state.NextAttempt, Cause: cause}
}

// clearThenFail drops the candidate before it starts the retry window.
func (a *runtimeAttempt) clearThenFail(cause error) error {
	if err := a.clear(); err != nil {
		return err
	}
	return a.fail(cause)
}

// settle drops the candidate and reports the installed runtime as the outcome.
func (a *runtimeAttempt) settle(description RuntimeDescription, update *agentpkg.StackKitRuntimeUpdate) (*agentpkg.StackKitRuntimeConvergenceResult, error) {
	if err := a.clear(); err != nil {
		return nil, err
	}
	result := installedRuntime(description, update)
	return &result, nil
}

// describeInstalled reads the installed runtime and honors the retry window.
// Marker/describe failures are not an empty cache hint. An acknowledged or
// unknown install is read independently before any possible second effect.
func (a *runtimeAttempt) describeInstalled(ctx context.Context, now time.Time) (RuntimeDescription, error) {
	description, err := a.boundary.describe(ctx)
	if err != nil {
		return RuntimeDescription{}, a.fail(err)
	}
	if !description.Available {
		return RuntimeDescription{}, a.fail(errors.New("StackKits runtime paths are not configured"))
	}
	possibleCommitted := description.Valid && a.state.SHA256 != "" && description.InstalledDigest == a.state.SHA256
	if now.Before(a.state.NextAttempt) && !possibleCommitted {
		return RuntimeDescription{}, &runtimeRetry{After: a.state.NextAttempt, Cause: errors.New("runtime candidate remains in bounded backoff")}
	}
	return description, nil
}

// signedParams fetches the signed release evidence and hands its manifest to
// the installer through the stage directory.
func (a *runtimeAttempt) signedParams(ctx context.Context) (RuntimeInstallParams, error) {
	client := a.cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	signed, err := fetchReleaseEvidence(ctx, client, agentpkg.HomelabRuntimeConvergenceConfig{URL: a.cfg.URL, AgentToken: a.cfg.AgentToken, RuntimeAgentID: a.cfg.RuntimeAgentID, TenantID: a.cfg.TenantID})
	if err != nil {
		return RuntimeInstallParams{}, a.fail(err)
	}
	params := RuntimeInstallParams{}
	if signed == nil {
		return params, nil
	}
	manifest, err := base64.StdEncoding.DecodeString(signed.Manifest)
	if err != nil {
		return RuntimeInstallParams{}, a.fail(errors.New("runtime manifest is not base64"))
	}
	for name, raw := range map[string][]byte{"runtime-manifest.json": manifest, "runtime-manifest.sigstore.json": signed.ManifestBundle} {
		if err := writeHandoffFile(a.cfg.StageDir, name, raw); err != nil {
			return RuntimeInstallParams{}, a.fail(err)
		}
	}
	params.ManifestFile, params.ManifestBundleFile = "runtime-manifest.json", "runtime-manifest.sigstore.json"
	params.CandidateIntent, params.CandidateAdmission = signed.CandidateIntent, signed.CandidateAdmission
	if params.CandidateIntent != nil {
		params.SHA256 = params.CandidateIntent.BundleSHA256
	}
	return params, nil
}

// bindIdentity ties the record to the admitted release and drops a candidate
// retained for another one.
func (a *runtimeAttempt) bindIdentity(admission RuntimeAdmission) error {
	identity := fmt.Sprintf("%x", sha256.Sum256([]byte(a.scope+"\x00"+admission.IdentitySHA256)))
	if a.state.Identity != "" && a.state.Identity != identity {
		if err := a.clear(); err != nil {
			return err
		}
	}
	a.state.Identity = identity
	return nil
}

func verifyRuntimeCandidate(admission RuntimeAdmission, bundle agentpkg.StackKitRuntimeBundle) error {
	if !admission.Signed {
		return errors.New("unsigned runtime bytes cannot be a retained verified candidate")
	}
	info, err := os.Lstat(bundle.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxRuntimeBundle {
		return errors.New("runtime candidate is not a bounded regular file")
	}
	file, err := os.Open(bundle.Path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return guardrelease.VerifyRuntimeBundle(admission.Runtime, file)
}

// stageCandidate leaves a verified candidate file for the install. A non-nil
// result means the installed runtime is already the one Homelab serves.
func (a *runtimeAttempt) stageCandidate(ctx context.Context, params RuntimeInstallParams, admission RuntimeAdmission, description RuntimeDescription) (*agentpkg.StackKitRuntimeConvergenceResult, error) {
	if a.state.SHA256 == "" {
		return a.fetchCandidate(ctx, params, admission, description)
	}
	if description.Valid && description.InstalledDigest != a.state.SHA256 {
		// A retained candidate installs only while Homelab still serves it.
		bundle, err := agentpkg.FetchStackKitRuntimeBundle(ctx, a.cfg, description.InstalledDigest)
		if err != nil {
			return nil, a.fail(err)
		}
		if bundle.NotModified {
			return a.settle(description, withheldRuntime(admission, description))
		}
		_ = os.Remove(bundle.Path)
	}
	return nil, a.checkRetained(admission)
}

func (a *runtimeAttempt) checkRetained(admission RuntimeAdmission) error {
	digest, err := fileDigest(a.candidatePath)
	if err != nil || digest != a.state.SHA256 {
		return a.clearThenFail(errors.New("retained runtime candidate digest changed"))
	}
	if !admission.Signed {
		return a.clearThenFail(errors.New("unverified cached runtime is not reusable"))
	}
	if err := verifyRuntimeCandidate(admission, agentpkg.StackKitRuntimeBundle{Path: a.candidatePath, SHA256: a.state.SHA256}); err != nil {
		return a.clearThenFail(err)
	}
	return nil
}

func (a *runtimeAttempt) fetchCandidate(ctx context.Context, params RuntimeInstallParams, admission RuntimeAdmission, description RuntimeDescription) (*agentpkg.StackKitRuntimeConvergenceResult, error) {
	bundle, err := agentpkg.FetchStackKitRuntimeBundle(ctx, a.cfg, description.InstalledDigest)
	if err != nil {
		return nil, a.fail(err)
	}
	if bundle.NotModified {
		// Homelab serves the node its approved release; a signed newer
		// runtime it withholds waits for the owner's approval. An installed
		// tree that claims the admitted release but fails its signed
		// identity stays refused.
		if description.Valid && (!admission.Signed || stackKitReleaseTag(admission.Version) != stackKitReleaseTag(description.Version)) {
			return a.settle(description, withheldRuntime(admission, description))
		}
		return nil, a.fail(errors.New("control plane reports current runtime without matching authenticated installed tree"))
	}
	if admission.Signed {
		if err := verifyRuntimeCandidate(admission, bundle); err != nil {
			_ = os.Remove(bundle.Path)
			return nil, a.fail(err)
		}
	}
	if params.CandidateIntent != nil && params.CandidateIntent.BundleSHA256 != bundle.SHA256 {
		_ = os.Remove(bundle.Path)
		return nil, a.fail(errors.New("runtime body differs from worker-bound candidate intent"))
	}
	if err := os.Rename(bundle.Path, a.candidatePath); err != nil {
		_ = os.Remove(bundle.Path)
		return nil, a.fail(err)
	}
	a.state.SHA256 = bundle.SHA256
	return nil, writeJSONAtomic(a.recordPath, a.state, 0600)
}

// install dispatches the one bounded install and answers from an independent
// readback of the installed state.
func (a *runtimeAttempt) install(ctx context.Context, params RuntimeInstallParams, admission RuntimeAdmission) (*agentpkg.StackKitRuntimeConvergenceResult, error) {
	params.BundleFile, params.SHA256 = runtimeCandidateFile, a.state.SHA256
	// A durable dispatch fence precedes the one bounded install. Every later
	// attempt needs fresh authority and independent installed-state readback.
	a.state.Failures = min(a.state.Failures+1, 32)
	a.state.NextAttempt = a.clock().UTC().Add(runtimeBackoff(a.state.Failures))
	a.state.Outcome = "install_dispatched"
	if err := writeJSONAtomic(a.recordPath, a.state, 0600); err != nil {
		return nil, err
	}
	_, installErr := a.boundary.install(ctx, params)
	after, readErr := a.boundary.describe(ctx)
	if readErr == nil && after.Valid && after.InstalledDigest == a.state.SHA256 {
		return a.settle(after, nil)
	}
	if installErr == nil {
		installErr = errors.New("runtime install has no independent committed readback")
	}
	if readErr != nil {
		installErr = fmt.Errorf("%w; runtime outcome readback: %v", installErr, readErr)
	}
	return nil, a.recordFailedInstall(admission, installErr)
}

func (a *runtimeAttempt) recordFailedInstall(admission RuntimeAdmission, installErr error) error {
	a.state.Outcome = "refused_or_unknown"
	if !admission.Signed {
		if err := os.Remove(a.candidatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		a.state.SHA256 = ""
	}
	if err := writeJSONAtomic(a.recordPath, a.state, 0600); err != nil {
		return fmt.Errorf("%w; persist outcome: %v", installErr, err)
	}
	return &runtimeRetry{After: a.state.NextAttempt, Cause: installErr}
}
