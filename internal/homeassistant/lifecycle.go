package homeassistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/ril/workflows"
)

var pinnedCoreVersion = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,2}\.[0-9]+$`)
var pinnedOSVersion = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{1,3}(\.[0-9]{1,3})?$`)

// Restore validates a retained backup on a separately authorized isolated target.
// It never replaces the production source or applies a fresh-install baseline.
func (b *InstanceBinding) Restore(ctx context.Context, operationID, backupOperationID string, recovery *MigrationBinding) (map[string]any, error) {
	if !b.lifecycleReady() || operationID == "" || backupOperationID == "" || recovery == nil || recovery.Runtime == nil || recovery.SourceCore == nil || recovery.TargetCore == nil || recovery.TargetCore.Endpoint() == b.Core.Endpoint() || recovery.SourceCore.Endpoint() != b.Core.Endpoint() || !b.Supervisor.grants.Restore {
		return nil, ErrUnauthorized
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	expectedInstallation, err := b.verifyInstallation(ctx)
	if err != nil {
		return nil, err
	}
	if expectedInstallation != "" && recovery.SourceCore != b.Core {
		if _, err = recovery.SourceCore.proveInstallation(ctx, expectedInstallation); err != nil {
			return nil, err
		}
	}
	archives, err := b.Archives.Bind(ctx)
	if err != nil {
		return nil, err
	}
	backup, err := b.retainedBackup(ctx, backupOperationID)
	if err != nil {
		return nil, err
	}
	archive, err := retainedIn(archives, backup)
	if err != nil {
		return nil, err
	}
	input := map[string]any{"owner_id": recovery.OwnerID, "request": map[string]any{"source_service_id": recovery.SourceServiceID, "target_binding_ref": recovery.TargetBindingRef, "authorization_ref": recovery.AuthorizationRef}, "evidence": map[string]any{workflows.ActHASourceArchive: backup}}
	// Use the source archive custody, keeping its key outside native backup bytes.
	bound := *recovery
	bound.Custody, bound.Archives = b.Custody, boundArchive(archives)
	if err = bound.authorize(input); err != nil {
		return nil, err
	}
	if err = bound.separateTarget(ctx, b.Core, b.Supervisor.client); err != nil {
		return nil, err
	}
	key := b.operationKey("instance-restore", operationID)
	if err = b.unused(ctx, "instance-restore", operationID); err != nil {
		return nil, err
	}
	_, begun, err := b.Custody.Lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	if !begun {
		// A copy that cannot be read must not start a target.
		if err = archives.Verify(ctx, archive); err != nil {
			return nil, err
		}
	}
	// The target belongs to this restore before anything happens to it. What the
	// first caller recorded counts, also for one that asked at the same time.
	intent, _, err := bound.takeTarget(ctx, key, map[string]any{"backup_operation_id": backupOperationID, "target_binding_ref": recovery.TargetBindingRef, "started_at": moment(time.Now())})
	if err != nil {
		return nil, err
	}
	if str(intent, "backup_operation_id") != backupOperationID || str(intent, "target_binding_ref") != recovery.TargetBindingRef {
		return nil, ErrUnauthorized
	}
	defer recovery.Runtime.Hold()()
	out, err := bound.restoreIsolated(workflow.WithIdempotencyKey(ctx, key), input)
	// A target that still starts gets the time a step of a move has. Afterwards the
	// caller reads that nothing advanced and may still repeat the operation.
	if started, e := time.Parse(time.RFC3339Nano, str(intent, "started_at")); observeAgain(err) && e == nil && time.Since(started) < restoreWindow {
		return pending(), nil
	}
	return out, err
}

const restoreWindow = 15 * time.Minute

func (b *MigrationBinding) restoreIsolated(ctx context.Context, input map[string]any) (map[string]any, error) {
	done, err := b.prepareTarget(ctx, workflow.IdempotencyKeyFromContext(ctx))
	if err != nil {
		return nil, err
	}
	if !done {
		return pending(), nil
	}
	out, err := b.restore(ctx, input)
	if err != nil || out["pending"] == true {
		return out, err
	}
	out, err = b.verifyRestore(ctx, input)
	if err == nil {
		out["complete"] = true
	}
	return out, err
}

func (b *InstanceBinding) lifecycleReady() bool {
	return b != nil && b.BindingRef != "" && len(b.Entry) > 0 && b.ManagementScope == "managed" && b.Origin != "existing" && b.Core != nil && b.Supervisor != nil && b.Custody != nil && b.Archives != nil && b.DependencyAssessmentRef != ""
}

// Backup is resumable native full backup plus encrypted off-instance readback.
// The caller repeats the same operation ID while pending; no native POST replay.
func (b *InstanceBinding) Backup(ctx context.Context, operationID string) (map[string]any, error) {
	if b != nil && b.Recovery != nil {
		return b.recoveryBackup(ctx, operationID)
	}
	if !b.lifecycleReady() || operationID == "" || !b.Supervisor.BackupAllowed() {
		return nil, ErrUnauthorized
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.verifyInstallation(ctx); err != nil {
		return nil, err
	}
	archives, err := b.Archives.Bind(ctx)
	if err != nil {
		return nil, err
	}
	if err = b.unused(ctx, "instance-backup", operationID); err != nil {
		return nil, err
	}
	source, err := b.Core.stateBefore(ctx, b.Custody, b.backupKey(operationID))
	if err != nil {
		return nil, err
	}
	return declaredDependencies(createNativeArchive(ctx, b.backupKey(operationID), b.Supervisor, b.Core, source, b.Custody, archives, b.DependencyAssessmentRef, "", archiveProvenance{}))
}

// PostUpdateVerificationError reports that an update's post-update health,
// device effect or recovery check against the actual installation did not pass.
// Nothing is marked complete and no retry is dispatched automatically.
type PostUpdateVerificationError struct {
	Target               string                `json:"target"`
	Version              string                `json:"version"`
	ObservedVersion      string                `json:"observed_version,omitempty"`
	FromVersion          string                `json:"from_version,omitempty"`
	RecoveryStatus       string                `json:"recovery_status"`
	DeviceEffectVerified bool                  `json:"device_effect_verified"`
	RecoveryVerified     bool                  `json:"recovery_verified"`
	Check                FunctionalCheckResult `json:"post_update_verification"`
}

func (e *PostUpdateVerificationError) Error() string {
	switch e.RecoveryStatus {
	case "unchanged":
		return fmt.Sprintf("home Assistant %s update to %s did not take effect; installation still reports prior version %s and recovery is unproven", e.Target, e.Version, e.ObservedVersion)
	case "failed":
		return fmt.Sprintf("home Assistant %s post-update verification failed on the installation (%s)", e.Target, e.Check.ReasonCode)
	default:
		return fmt.Sprintf("home Assistant %s update to %s could not be verified on the installation (%s)", e.Target, e.Version, e.Check.ReasonCode)
	}
}

// ExpectedEffectSource names how an update's expected_effect was authorized.
const (
	ExpectedEffectSourceBinding      = "binding"
	ExpectedEffectSourceService      = "service"
	ExpectedEffectSourceOwnerRequest = "owner_request"
)

// ExpectedEffectBinding pairs an owner-confirmed ExpectedEffect with its
// authorization provenance and an optional live re-check executed immediately
// before certifying completion.
type ExpectedEffectBinding struct {
	Effect   *ExpectedEffect
	Source   string
	Reverify func(context.Context) bool
}

// Update requires this exact encrypted archive to have passed a native isolated
// restore. Recovery proof is produced by verifyRestore, never a request flag.
// The durable update intent is not resubmitted after an uncertain response.
func (b *InstanceBinding) Update(ctx context.Context, operationID, version, backupOperationID string) (map[string]any, error) {
	return b.UpdateTarget(ctx, operationID, "core", version, backupOperationID)
}

func (b *InstanceBinding) UpdateTarget(ctx context.Context, operationID, target, version, backupOperationID string) (map[string]any, error) {
	binding := ExpectedEffectBinding{Effect: b.ExpectedEffect}
	if b.ExpectedEffect != nil {
		binding.Source = ExpectedEffectSourceBinding
	}
	return b.UpdateTargetWithBinding(ctx, operationID, target, version, backupOperationID, binding)
}

// UpdateTargetWithBinding runs or follows a pinned Core or OS update and
// verifies both Core recovery and a fresh post-update run of an actively
// authorized owner-confirmed device effect against the actual installation
// before completing the update.
func (b *InstanceBinding) UpdateTargetWithBinding(ctx context.Context, operationID, target, version, backupOperationID string, effectBinding ExpectedEffectBinding) (map[string]any, error) {
	if target == "" {
		target = "core"
	}
	validVersion := target == "core" && pinnedCoreVersion.MatchString(version) || target == "os" && pinnedOSVersion.MatchString(version)
	if !b.lifecycleReady() || !b.Supervisor.grants.Update || operationID == "" || backupOperationID == "" || !validVersion {
		return nil, ErrUnauthorized
	}
	wantCfg, err := expectedEffectConfigFrom(effectBinding.Effect)
	if err != nil {
		return nil, err
	}
	if wantCfg != nil && !validExpectedEffectSource(effectBinding.Source) {
		return nil, ErrUnauthorized
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	expectedInstallation, err := b.verifyInstallation(ctx)
	if err != nil {
		return nil, err
	}
	archives, err := b.Archives.Bind(ctx)
	if err != nil {
		return nil, err
	}
	backup, err := b.retainedBackup(ctx, backupOperationID)
	if err != nil {
		return nil, err
	}
	archive, err := retainedIn(archives, backup)
	if err != nil {
		return nil, err
	}
	if err = archives.Verify(ctx, archive); err != nil {
		return nil, err
	}
	if _, err = b.Custody.ReadRecoveryKey(ctx, b.backupKey(backupOperationID)); err != nil {
		return nil, err
	}
	recovery, _, err := b.Custody.Lookup(ctx, "verified-recovery/"+archive.SHA256)
	if err != nil {
		return nil, err
	}
	if recovery["verified"] != true || recovery["values_verified"] != true || str(recovery, "archive_sha256") != archive.SHA256 {
		return nil, errors.New("exact archive isolated recovery proof required")
	}
	key := b.operationKey("instance-update", operationID)
	order := map[string]any{"target": target, "version": version, "archive_sha256": archive.SHA256}
	intent, begun, err := b.Custody.Lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	if begun && intent["complete"] == true {
		if err = verifyUpdateIntentMatch(order, intent, wantCfg); err != nil {
			return nil, err
		}
		return b.finishVerifiedReceipt(ctx, key, target, version, intent)
	}
	observed, err := b.Core.Observe(ctx)
	if err != nil {
		if begun && errors.Is(err, ErrUnavailable) {
			if matchErr := verifyUpdateIntentMatch(order, intent, wantCfg); matchErr != nil {
				return nil, matchErr
			}
			return pendingUpdateUnreachable(target, version, archive.SHA256, target == "os" && intent["submitted"] == true), nil
		}
		return nil, err
	}
	observedVersion := observed.CoreVersion
	if target == "os" {
		platform, e := b.Supervisor.Observe(ctx)
		if e != nil {
			if begun && errors.Is(e, ErrUnavailable) {
				if matchErr := verifyUpdateIntentMatch(order, intent, wantCfg); matchErr != nil {
					return nil, matchErr
				}
				return pendingUpdateUnreachable(target, version, archive.SHA256, intent["submitted"] == true), nil
			}
			return nil, e
		}
		observedVersion = platform.OSVersion
	}
	if begun {
		return b.followUpdate(ctx, key, order, intent, wantCfg, effectBinding, observed.CoreVersion, observedVersion)
	}
	if observed.CoreVersion != str(recovery, "core_version") {
		return nil, errors.New("recovery proof does not match current Core version")
	}
	running, err := b.Core.running(ctx)
	if err != nil {
		return nil, err
	}
	if running.RecoveryMode {
		return nil, &PostUpdateVerificationError{
			Target: target, Version: version, ObservedVersion: observedVersion, FromVersion: observedVersion,
			RecoveryStatus: "failed",
			Check: FunctionalCheckResult{
				Status: FunctionalCheckFailed, Classification: FunctionalCheckClassUnhealthy,
				ReasonCode: "home_assistant_recovery_mode", CoreVersion: observed.CoreVersion,
				CoreState: strings.ToUpper(strings.TrimSpace(running.State)), CheckedAt: time.Now().UTC(), ReadOnly: true,
			},
		}
	}
	if running.SafeMode {
		return nil, &PostUpdateVerificationError{
			Target: target, Version: version, ObservedVersion: observedVersion, FromVersion: observedVersion,
			RecoveryStatus: "failed",
			Check: FunctionalCheckResult{
				Status: FunctionalCheckFailed, Classification: FunctionalCheckClassUnhealthy,
				ReasonCode: "home_assistant_safe_mode", CoreVersion: observed.CoreVersion,
				CoreState: strings.ToUpper(strings.TrimSpace(running.State)), CheckedAt: time.Now().UTC(), ReadOnly: true,
			},
		}
	}
	if strings.ToUpper(strings.TrimSpace(running.State)) != "RUNNING" {
		return nil, errors.New("home Assistant Core must be running before starting an update")
	}
	if err = b.unused(ctx, "instance-update", operationID); err != nil {
		return nil, err
	}
	if expectedInstallation == "" {
		liveID, idErr := b.Core.InstallationID(ctx)
		if idErr != nil {
			return nil, idErr
		}
		expectedInstallation = liveID
	}
	order["from_version"] = observedVersion
	order["from_core_version"] = observed.CoreVersion
	if expectedInstallation != "" {
		order["installation_id"] = expectedInstallation
	}
	if wantCfg != nil {
		inventory, failure := b.Core.Effects(ctx)
		if failure != nil {
			return nil, &PostUpdateVerificationError{
				Target: target, Version: version, ObservedVersion: observedVersion, FromVersion: observedVersion,
				RecoveryStatus: "failed", Check: *failure,
			}
		}
		if _, confirmErr := wantCfg.confirmIn(inventory); confirmErr != nil {
			return nil, confirmErr
		}
		// Only record the confirmed target and its authorization provenance
		// before dispatch; the post-update baseline trace is captured only
		// after Supervisor is idle at the intended version so a pre-update
		// automation run can never pass it.
		order["expected_effect"] = encodeExpectedEffectConfig(wantCfg)
		order["expected_effect_source"] = effectBinding.Source
		if preClock := inventory.latestUpdated(); !preClock.IsZero() {
			order["from_clock"] = preClock.UTC().Format(time.RFC3339Nano)
		}
	}
	if _, err = b.verifyInstallation(ctx); err != nil {
		return nil, err
	}
	// A server that ends from here on leaves an order that is never sent again.
	sending, cancel := context.WithTimeout(ctx, orderSent)
	defer cancel()
	intent, won, err := b.updateOrders().admit(ctx, key, orderSent, order, func(last map[string]any) bool { return b.updateOver(ctx, backup, last) })
	if err != nil {
		return nil, err
	}
	if !won {
		// Another caller of this ID recorded and sends it.
		return b.followUpdate(ctx, key, order, intent, wantCfg, effectBinding, observed.CoreVersion, observedVersion)
	}
	if target == "os" {
		err = b.Supervisor.SubmitOSUpdate(sending, version)
	} else {
		err = b.Supervisor.SubmitCoreUpdate(sending, version)
	}
	if err != nil {
		return nil, err
	}
	if target == "os" {
		intent["submitted"] = true
		if err = b.Custody.Save(ctx, key, intent); err != nil {
			return nil, err
		}
		return map[string]any{
			"pending": true, "reboot_required": true, "target": "os", "version": version,
			"from_version": observedVersion, "device_effect_verified": false, "recovery_verified": false,
		}, nil
	}
	return map[string]any{
		"pending": true, "target": target, "version": version,
		"from_version": observedVersion, "device_effect_verified": false, "recovery_verified": false,
	}, nil
}

// followUpdate observes a recorded update and measures Core recovery and a
// post-update run of the owner-confirmed device effect directly against the
// actual installation. It never sends an update.
func (b *InstanceBinding) followUpdate(ctx context.Context, key string, order, intent map[string]any, callerEffect *ExpectedEffectConfig, effectBinding ExpectedEffectBinding, observedCoreVersion, observedVersion string) (map[string]any, error) {
	if err := verifyUpdateIntentMatch(order, intent, callerEffect); err != nil {
		return nil, err
	}
	target, version, sha := str(order, "target"), str(order, "version"), str(order, "archive_sha256")
	if intent["complete"] == true {
		return b.finishVerifiedReceipt(ctx, key, target, version, intent)
	}
	fromVersion := str(intent, "from_version")
	if recordedID := str(intent, "installation_id"); recordedID != "" {
		if _, err := b.Core.proveInstallation(ctx, recordedID); err != nil {
			return nil, err
		}
	}
	effectiveCfg, effectiveSource, effectiveWant, revoked, err := resolveUpdateExpectedEffect(intent, callerEffect, effectBinding.Source, target, version)
	if err != nil {
		return nil, err
	}
	if observedVersion == version {
		// The version is reached before the Supervisor is done with it; stay
		// pending until Supervisor is idle and post-update verification passes.
		if !b.Supervisor.idle(ctx) {
			return pendingUpdateInProgress(target, version, observedVersion, observedCoreVersion, sha, true), nil
		}
		if revoked {
			return pendingUpdateEffectLapsed(target, version, observedCoreVersion, sha), nil
		}
		check := b.Core.FunctionalCheck(ctx, FunctionalCheckOptions{ExpectedEffect: effectiveWant})
		if target == "core" && check.CoreVersion != "" && check.CoreVersion != version {
			check.Status = FunctionalCheckPending
			check.Classification = FunctionalCheckClassUnproven
			check.ReasonCode = "home_assistant_version_mismatch"
			check.Trace = nil
		}
		if check.Passed() && effectiveWant != nil && effectiveWant.Start != nil {
			return b.completeVerifiedUpdate(ctx, key, target, version, sha, intent, effectiveCfg, effectiveSource, effectBinding.Reverify, check)
		}
		if check.Status == FunctionalCheckPending {
			// Record a fresh post-update baseline only here (after Supervisor
			// is idle and the intended version is observed) and require a
			// subsequent automation run strictly after this baseline.
			if savedDone, err := b.recordPostUpdateBaseline(ctx, key, target, version, intent, effectiveCfg, effectiveSource, effectiveWant, check.Trace); err != nil {
				return nil, err
			} else if savedDone != nil {
				return savedDone, nil
			}
			return map[string]any{
				"pending":                  true,
				"target":                   target,
				"version":                  version,
				"version_reached":          true,
				"archive_sha256":           sha,
				"device_effect_verified":   false,
				"recovery_verified":        false,
				"post_update_verification": check,
			}, nil
		}
		return nil, &PostUpdateVerificationError{
			Target: target, Version: version, ObservedVersion: observedVersion, FromVersion: fromVersion,
			RecoveryStatus: "failed", DeviceEffectVerified: false, RecoveryVerified: false, Check: check,
		}
	}
	if target == "os" && intent["submitted"] == true {
		if running, err := b.Core.running(ctx); err == nil && (running.RecoveryMode || running.SafeMode) {
			check := b.Core.FunctionalCheck(ctx, FunctionalCheckOptions{ExpectedEffect: withoutStart(effectiveWant)})
			return nil, &PostUpdateVerificationError{
				Target: target, Version: version, ObservedVersion: observedVersion, FromVersion: fromVersion,
				RecoveryStatus: "failed", DeviceEffectVerified: false, RecoveryVerified: false, Check: check,
			}
		}
		return map[string]any{
			"pending": true, "reboot_required": true, "target": "os", "version": version,
			"observed_version": observedVersion, "archive_sha256": sha,
			"device_effect_verified": false, "recovery_verified": false,
		}, nil
	}
	if !b.Supervisor.idle(ctx) {
		return pendingUpdateInProgress(target, version, observedVersion, observedCoreVersion, sha, false), nil
	}
	// Target version was not reached and Supervisor is idle: inspect live Core
	// health without ever treating a prior version staying in place as proven
	// recovery.
	check := b.Core.FunctionalCheck(ctx, FunctionalCheckOptions{ExpectedEffect: withoutStart(effectiveWant)})
	recoveryStatus := "uncertain"
	switch {
	case check.Status == FunctionalCheckFailed:
		recoveryStatus = "failed"
	case fromVersion != "" && observedVersion == fromVersion:
		recoveryStatus = "unchanged"
	}
	return nil, &PostUpdateVerificationError{
		Target: target, Version: version, ObservedVersion: observedVersion, FromVersion: fromVersion,
		RecoveryStatus:       recoveryStatus,
		DeviceEffectVerified: false,
		RecoveryVerified:     false,
		Check:                check,
	}
}

// completeVerifiedUpdate re-verifies the installation and active effect
// authorization, then persists the verified completed receipt before finishing
// the durable order so a failure saving the receipt never releases the order
// early; a failure finishing the order is healed on retry by
// finishVerifiedReceipt.
func (b *InstanceBinding) completeVerifiedUpdate(ctx context.Context, key, target, version, sha string, intent map[string]any, effectiveCfg *ExpectedEffectConfig, effectiveSource string, reverify func(context.Context) bool, check FunctionalCheckResult) (map[string]any, error) {
	if _, err := b.verifyInstallation(ctx); err != nil {
		return nil, err
	}
	if recordedID := str(intent, "installation_id"); recordedID != "" {
		if _, err := b.Core.proveInstallation(ctx, recordedID); err != nil {
			return nil, err
		}
	}
	if reverify != nil && !reverify(ctx) {
		return pendingUpdateEffectLapsed(target, version, check.CoreVersion, sha), nil
	}
	if err := b.updateOrders().checkHeld(ctx, key); err != nil {
		return nil, err
	}
	completed := maps.Clone(intent)
	completed["complete"] = true
	completed[target+"_version"] = version
	completed["core_version"] = check.CoreVersion
	completed["device_effect_verified"] = true
	completed["recovery_verified"] = true
	completed["post_update_verification"] = check
	if effectiveCfg != nil && completed["expected_effect"] == nil {
		completed["expected_effect"] = encodeExpectedEffectConfig(effectiveCfg)
	}
	if effectiveSource != "" && str(completed, "expected_effect_source") == "" {
		completed["expected_effect_source"] = effectiveSource
	}
	if err := b.Custody.Save(ctx, key, completed); errors.Is(err, errReceiptComplete) {
		saved, found, lookupErr := b.Custody.Lookup(ctx, key)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if !found {
			return nil, ErrOutcomeUncertain
		}
		return b.finishVerifiedReceipt(ctx, key, target, version, saved)
	} else if err != nil {
		return nil, err
	}
	if err := b.updateOrders().finish(ctx, key); err != nil {
		return nil, err
	}
	return completedUpdateAnswer(completed), nil
}

// finishVerifiedReceipt refuses to claim an unverified complete receipt (such
// as a legacy receipt saved without post-update verification) and ensures the
// durable order is marked finished before returning the finalized result.
func (b *InstanceBinding) finishVerifiedReceipt(ctx context.Context, key, target, version string, intent map[string]any) (map[string]any, error) {
	if !verifiedCompletedUpdate(intent) {
		return nil, &PostUpdateVerificationError{
			Target: target, Version: version, FromVersion: str(intent, "from_version"),
			RecoveryStatus: "uncertain", DeviceEffectVerified: false, RecoveryVerified: false,
			Check: FunctionalCheckResult{
				Status: FunctionalCheckUnknown, Classification: FunctionalCheckClassUnproven,
				ReasonCode: "post_update_verification_missing", CheckedAt: time.Now().UTC(), ReadOnly: true,
			},
		}
	}
	if err := b.updateOrders().finish(ctx, key); err != nil {
		return nil, err
	}
	return completedUpdateAnswer(intent), nil
}

func verifiedCompletedUpdate(intent map[string]any) bool {
	if intent["complete"] != true || intent["device_effect_verified"] != true || intent["recovery_verified"] != true {
		return false
	}
	raw, ok := intent["post_update_verification"]
	if !ok || raw == nil {
		return false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	var check FunctionalCheckResult
	if json.Unmarshal(encoded, &check) != nil || !check.Passed() {
		return false
	}
	if str(intent, "target") == "core" && check.CoreVersion != str(intent, "version") {
		return false
	}
	return true
}

func withoutStart(want *ExpectedEffect) *ExpectedEffect {
	if want == nil {
		return nil
	}
	copy := *want
	copy.Start = nil
	return &copy
}

func verifyUpdateIntentMatch(order, intent map[string]any, callerEffect *ExpectedEffectConfig) error {
	if str(intent, "target") != str(order, "target") || str(intent, "version") != str(order, "version") || str(intent, "archive_sha256") != str(order, "archive_sha256") {
		return ErrUnauthorized
	}
	recorded, err := decodeExpectedEffectConfig(intent["expected_effect"])
	if err != nil {
		return ErrUnauthorized
	}
	if recorded != nil && callerEffect != nil && !recorded.sameTarget(callerEffect) {
		return ErrUnauthorized
	}
	return nil
}

func validExpectedEffectSource(source string) bool {
	return source == ExpectedEffectSourceBinding || source == ExpectedEffectSourceService || source == ExpectedEffectSourceOwnerRequest
}

// resolveUpdateExpectedEffect returns the active expected effect for this
// follow-up poll. A saved service-backed, binding-backed, or unattributed
// expected_effect never certifies an update after the underlying service
// permission, owner confirmation, binding config, or live installation link
// has been withdrawn or lost: only an active matching callerEffect (or an
// explicit owner_request confirmation recorded on this update) stays in force.
func resolveUpdateExpectedEffect(intent map[string]any, callerEffect *ExpectedEffectConfig, callerSource, target, version string) (*ExpectedEffectConfig, string, *ExpectedEffect, bool, error) {
	recorded, err := decodeExpectedEffectConfig(intent["expected_effect"])
	if err != nil {
		return nil, "", nil, false, ErrUnauthorized
	}
	recordedSource := str(intent, "expected_effect_source")
	var cfg *ExpectedEffectConfig
	var source string
	if recorded != nil {
		if callerEffect != nil {
			if !recorded.sameTarget(callerEffect) {
				return nil, "", nil, false, ErrUnauthorized
			}
			cfg = recorded
			source = recordedSource
			if source == "" || callerSource == ExpectedEffectSourceOwnerRequest {
				source = callerSource
			}
		} else if recordedSource == ExpectedEffectSourceOwnerRequest {
			cfg = recorded
			source = recordedSource
		} else {
			// Permission, confirmation, binding config, or live installation
			// backing the recorded expected_effect is no longer active.
			return nil, "", nil, true, nil
		}
	} else if callerEffect != nil {
		cfg = callerEffect
		source = callerSource
	}
	if cfg == nil {
		return nil, "", nil, false, nil
	}
	want, err := cfg.ExpectedEffect()
	if err != nil {
		return nil, "", nil, false, err
	}
	if start, ok := decodePostUpdateEffectStart(intent["post_update_effect_start"], target, version); ok {
		want.Start = start
	}
	return cfg, source, want, false, nil
}

func (b *InstanceBinding) recordPostUpdateBaseline(ctx context.Context, key, target, version string, intent map[string]any, cfg *ExpectedEffectConfig, source string, want *ExpectedEffect, trace *EffectTrace) (map[string]any, error) {
	if want == nil || want.Start != nil || trace == nil {
		return nil, nil
	}
	baseline := *trace
	if fromClock, err := time.Parse(time.RFC3339Nano, str(intent, "from_clock")); err == nil && fromClock.After(baseline.At) {
		baseline.At = fromClock.UTC()
	}
	updated := maps.Clone(intent)
	if cfg != nil && updated["expected_effect"] == nil {
		updated["expected_effect"] = encodeExpectedEffectConfig(cfg)
	}
	if source != "" && str(updated, "expected_effect_source") == "" {
		updated["expected_effect_source"] = source
	}
	if str(updated, "installation_id") == "" {
		if liveID, idErr := b.Core.InstallationID(ctx); idErr == nil && liveID != "" {
			updated["installation_id"] = liveID
		}
	}
	updated["post_update_effect_start"] = encodePostUpdateEffectStart(target, version, &baseline)
	if err := b.Custody.Save(ctx, key, updated); errors.Is(err, errReceiptComplete) {
		saved, found, lookupErr := b.Custody.Lookup(ctx, key)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if !found {
			return nil, ErrOutcomeUncertain
		}
		return b.finishVerifiedReceipt(ctx, key, target, version, saved)
	} else if err != nil {
		return nil, err
	}
	return nil, nil
}

func pendingUpdateEffectLapsed(target, version, observedCoreVersion, sha string) map[string]any {
	return map[string]any{
		"pending":                true,
		"target":                 target,
		"version":                version,
		"version_reached":        true,
		"archive_sha256":         sha,
		"device_effect_verified": false,
		"recovery_verified":      false,
		"post_update_verification": FunctionalCheckResult{
			Status:         FunctionalCheckPending,
			Classification: FunctionalCheckClassUnproven,
			ReasonCode:     "expected_effect_changed",
			CoreVersion:    observedCoreVersion,
			CheckedAt:      time.Now().UTC(),
			ReadOnly:       true,
		},
	}
}

func completedUpdateAnswer(intent map[string]any) map[string]any {
	target, version, sha := str(intent, "target"), str(intent, "version"), str(intent, "archive_sha256")
	out := map[string]any{
		"complete":                 true,
		"target":                   target,
		target + "_version":        version,
		"archive_sha256":           sha,
		"device_effect_verified":   true,
		"recovery_verified":        true,
		"post_update_verification": intent["post_update_verification"],
	}
	if coreVersion := str(intent, "core_version"); coreVersion != "" {
		out["core_version"] = coreVersion
	}
	return out
}

func pendingUpdateInProgress(target, version, observedVersion, observedCoreVersion, sha string, versionReached bool) map[string]any {
	return map[string]any{
		"pending":                true,
		"target":                 target,
		"version":                version,
		"observed_version":       observedVersion,
		"version_reached":        versionReached,
		"archive_sha256":         sha,
		"device_effect_verified": false,
		"recovery_verified":      false,
		"post_update_verification": FunctionalCheckResult{
			Status:         FunctionalCheckPending,
			Classification: FunctionalCheckClassStarting,
			ReasonCode:     "home_assistant_update_in_progress",
			CoreVersion:    observedCoreVersion,
			CheckedAt:      time.Now().UTC(),
			ReadOnly:       true,
		},
	}
}

func pendingUpdateUnreachable(target, version, sha string, rebootRequired bool) map[string]any {
	out := map[string]any{
		"pending":                true,
		"target":                 target,
		"version":                version,
		"archive_sha256":         sha,
		"device_effect_verified": false,
		"recovery_verified":      false,
		"post_update_verification": FunctionalCheckResult{
			Status:         FunctionalCheckPending,
			Classification: FunctionalCheckClassUnreachable,
			ReasonCode:     "home_assistant_unreachable",
			CheckedAt:      time.Now().UTC(),
			ReadOnly:       true,
		},
	}
	if rebootRequired {
		out["reboot_required"] = true
	}
	return out
}

func encodeExpectedEffectConfig(cfg *ExpectedEffectConfig) map[string]any {
	out := map[string]any{
		"trigger_entity_id":    strings.TrimSpace(cfg.TriggerEntityID),
		"automation_entity_id": strings.TrimSpace(cfg.AutomationEntityID),
		"device_entity_id":     strings.TrimSpace(cfg.DeviceEntityID),
		"state":                strings.TrimSpace(cfg.State),
	}
	if cfg.Value != nil {
		out["value"] = map[string]any{"kind": cfg.Value.Kind, "amount": cfg.Value.Amount}
	}
	return out
}

func decodeExpectedEffectConfig(raw any) (*ExpectedEffectConfig, error) {
	if raw == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var cfg ExpectedEffectConfig
	if err := json.Unmarshal(encoded, &cfg); err != nil {
		return nil, err
	}
	if _, err := cfg.ExpectedEffect(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func encodePostUpdateEffectStart(target, version string, trace *EffectTrace) map[string]any {
	return map[string]any{
		"target":     target,
		"version":    version,
		"trigger":    trace.Trigger,
		"automation": trace.Automation,
		"device":     trace.Device,
		"at":         trace.At.UTC().Format(time.RFC3339Nano),
	}
}

func decodePostUpdateEffectStart(raw any, target, version string) (*EffectTrace, bool) {
	m, ok := raw.(map[string]any)
	if !ok || str(m, "target") != target || str(m, "version") != version {
		return nil, false
	}
	at, err := time.Parse(time.RFC3339Nano, str(m, "at"))
	trace := EffectTrace{Trigger: str(m, "trigger"), Automation: str(m, "automation"), Device: str(m, "device"), At: at.UTC()}
	if err != nil || trace.Trigger == "" || trace.Automation == "" || trace.Device == "" {
		return nil, false
	}
	return &trace, true
}

// updateOver says that an update nobody saw finish no longer runs. The way back
// has to hold what it left behind. An installed OS update waits for a restart of
// the host without any job, so only its version or a later start settles it.
func (b *InstanceBinding) updateOver(ctx context.Context, backup, last map[string]any) bool {
	orderedAt, err := time.Parse(time.RFC3339Nano, str(last, "ordered_at"))
	made := recordIn(backup)
	if err != nil || made == nil || !made.TakenAt.After(orderedAt) || !b.Supervisor.idle(ctx) {
		return false
	}
	if str(last, "target") != "os" {
		return true
	}
	if platform, err := b.Supervisor.Observe(ctx); err == nil && platform.OSVersion == str(last, "version") {
		return true
	}
	until, err := time.Parse(time.RFC3339Nano, str(last, "until"))
	return err == nil && b.Supervisor.startedAfter(ctx, until)
}
