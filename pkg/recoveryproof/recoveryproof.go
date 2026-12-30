// Package recoveryproof is the Homelab-side consumer of two independent
// proofs about one PostgreSQL-backed application (kombify-StackKits-q9p6,
// Guard A): the dependency-complete application recovery receipt emitted by
// `stackkit advanced restore-drill` (stackkit.application-recovery-receipt/v1,
// standalone or nested inside stackkit.restore-drill-report/v1), and the
// Guard G backup survival receipt (stackkit.guard-backup-survival-receipt/v1).
//
// The two proofs are projected separately. An absent, stale or unqualified
// survival proof never blocks or downgrades an ordinary application restore
// drill; only the combined survival-plus-recovery claim needs both. Every
// refusal is fail-closed and names its reason; nothing here reads a clock,
// a database or the network, so the caller passes the evaluation time.
//
// The package defines self-contained wire structs and imports no other Homelab
// or StackKits package: receipts arrive as bytes and leave as a report.
package recoveryproof

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"time"
)

var drillIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{7,99}$`)

// ProjectRecovery evaluates a Guard A application-recovery receipt on its own.
// It accepts either a standalone `stackkit.application-recovery-receipt/v1`
// document or a `stackkit.restore-drill-report/v1` report carrying
// `applicationRecovery`. It never looks at survival evidence.
func ProjectRecovery(raw []byte, now time.Time, policy Policy) (Claim, error) {
	if err := policy.Validate(); err != nil {
		return Claim{}, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return Claim{Status: StatusAbsent, Reason: "no application recovery receipt"}, nil
	}
	var peek struct {
		SchemaVersion string `json:"schemaVersion"`
	}
	if len(raw) > maxReceiptBytes {
		return Claim{Status: StatusInvalid, Reason: "application recovery receipt is oversized"}, nil
	}
	if err := json.Unmarshal(raw, &peek); err != nil {
		return Claim{Status: StatusInvalid, Reason: fmt.Sprintf("application recovery receipt: not a valid receipt: %v", err)}, nil
	}

	var receipt applicationRecoveryReceiptWire
	switch peek.SchemaVersion {
	case ApplicationRecoveryReceiptSchema:
		if status, err := decodeStrict(raw, &receipt); err != nil {
			return Claim{Status: status, Reason: "application recovery receipt: " + err.Error()}, nil
		}
	case RestoreDrillReportSchema:
		var outer restoreDrillReportWire
		if status, err := decodeStrict(raw, &outer); err != nil {
			return Claim{Status: status, Reason: "restore drill report: " + err.Error()}, nil
		}
		if reason := validateOuterRestoreDrillReport(outer); reason != "" {
			status := StatusIncomplete
			if outer.Status == "failed" {
				status = StatusUnqualified
			}
			return Claim{Status: status, DrillID: outer.DrillID, Reason: "restore drill report: " + reason}, nil
		}
		if outer.ApplicationRecovery == nil {
			return Claim{Status: StatusAbsent, DrillID: outer.DrillID, Reason: "restore drill report has no application recovery receipt"}, nil
		}
		receipt = *outer.ApplicationRecovery
		if receipt.DrillID != outer.DrillID {
			return Claim{Status: StatusInvalid, DrillID: outer.DrillID, Reason: "application recovery drillId differs from outer restore drill report"}, nil
		}
		if outer.AnchorID != "" && receipt.EvidenceAge.SnapshotAnchorID != outer.AnchorID {
			return Claim{Status: StatusInvalid, DrillID: outer.DrillID, Reason: "application recovery snapshotAnchorId differs from outer restore drill report"}, nil
		}
		if outer.RestoreResultID != "" && receipt.EvidenceAge.RestoreResultID != outer.RestoreResultID {
			return Claim{Status: StatusInvalid, DrillID: outer.DrillID, Reason: "application recovery restoreResultId differs from outer restore drill report"}, nil
		}
	default:
		return Claim{Status: StatusInvalid, Reason: fmt.Sprintf("application recovery receipt: unsupported schema %q", peek.SchemaVersion)}, nil
	}

	return evaluateApplicationRecovery(raw, receipt, now, policy), nil
}

func validateOuterRestoreDrillReport(outer restoreDrillReportWire) string {
	switch {
	case outer.Mode != "advanced":
		return fmt.Sprintf("unsupported mode %q", outer.Mode)
	case outer.Operation != "restore.drill":
		return fmt.Sprintf("unsupported operation %q", outer.Operation)
	case !drillIDPattern.MatchString(outer.DrillID):
		return "drillId is missing or malformed"
	case outer.Status != "succeeded":
		return fmt.Sprintf("restore drill status is %q", outer.Status)
	case outer.Activated:
		return "restore drill activated live state"
	case !outer.StagingRemoved:
		return "restore drill did not remove staging"
	case outer.StartedAt.IsZero() || outer.CompletedAt.IsZero():
		return "restore drill timestamps are missing"
	}
	return ""
}

func evaluateApplicationRecovery(raw []byte, r applicationRecoveryReceiptWire, now time.Time, policy Policy) Claim {
	claim := buildRecoveryClaimMetadata(r)
	if r.Status == "failed" {
		reason := "application recovery drill failed"
		if text(r.FailureCode) {
			reason += " (" + r.FailureCode + ")"
		}
		if text(r.Error) {
			reason += ": " + r.Error
		}
		claim.Status = StatusUnqualified
		claim.Reason = reason
		return claim
	}
	if r.Status != "succeeded" {
		claim.Status = StatusIncomplete
		claim.Reason = fmt.Sprintf("application recovery receipt: unsupported status %q", r.Status)
		return claim
	}
	if reason := r.incomplete(); reason != "" {
		claim.Status = StatusIncomplete
		claim.Reason = "application recovery receipt: " + reason
		return claim
	}
	claim.Digest = digestOf(raw)
	completedUTC := r.EvidenceAge.DrillCompletedAt.UTC()
	claim.ObservedAt = &completedUTC
	claim.RecoverySeconds = (r.EvidenceAge.DrillDurationMS + 999) / 1000

	for _, ts := range []struct {
		name string
		at   time.Time
	}{
		{"snapshotCreatedAt", r.EvidenceAge.SnapshotCreatedAt},
		{"restoreCompletedAt", r.EvidenceAge.RestoreCompletedAt},
		{"drillStartedAt", r.EvidenceAge.DrillStartedAt},
		{"drillCompletedAt", r.EvidenceAge.DrillCompletedAt},
	} {
		if ts.at.After(now.Add(policy.MaxFutureSkew)) {
			claim.Status = StatusFuture
			claim.Reason = fmt.Sprintf("application recovery receipt: %s lies in the future", ts.name)
			return claim
		}
	}
	if status, reason, age := freshness(completedUTC, now, policy.RecoveryMaxAge, policy.MaxFutureSkew); status != StatusVerified {
		claim.Status = status
		claim.Reason = "application recovery receipt: " + reason
		claim.AgeSeconds = age
		return claim
	}
	claim.AgeSeconds = max(int64(now.Sub(completedUTC).Seconds()), 0)
	if r.EvidenceAge.DrillDurationMS > policy.MaxRecoverySeconds*1000 {
		claim.Status = StatusUnqualified
		claim.Reason = fmt.Sprintf("measured recovery of %dms exceeds the %ds bound", r.EvidenceAge.DrillDurationMS, policy.MaxRecoverySeconds)
		return claim
	}
	claim.Status = StatusVerified
	return claim
}

func buildRecoveryClaimMetadata(r applicationRecoveryReceiptWire) Claim {
	depsCopy := make(map[string]string, len(r.DependencyVersions))
	for k, v := range r.DependencyVersions {
		depsCopy[k] = v
	}
	scopeLabel := ""
	if r.Scope.LinuxProfile != "" && r.WorkloadRef != "" {
		scopeLabel = r.Scope.LinuxProfile + ":" + r.WorkloadRef
	} else if r.Scope.LinuxProfile != "" {
		scopeLabel = r.Scope.LinuxProfile
	}
	return Claim{
		DrillID: r.DrillID,
		Subject: &Subject{
			NodeID:     r.Scope.NodeRef,
			WorkloadID: r.WorkloadRef,
		},
		Versions: &Versions{
			StackKit:             r.Versions.StackKitVersion,
			Application:          r.AppRelease,
			PostgreSQL:           r.PostgresImage,
			ModuleRef:            r.ModuleRef,
			PlanHash:             r.Versions.PlanHash,
			ManifestHash:         r.Versions.ManifestHash,
			PolicyArtifactDigest: r.Versions.PolicyArtifactDigest,
			KopiaHelperImage:     r.Versions.KopiaHelperImage,
			Dependencies:         depsCopy,
		},
		Scope: scopeLabel,
		ScopeDetail: &ScopeDetail{
			SiteRef:              r.Scope.SiteRef,
			NodeRef:              r.Scope.NodeRef,
			LinuxProfile:         r.Scope.LinuxProfile,
			LiveProject:          r.Scope.LiveProject,
			CloneProject:         r.Scope.CloneProject,
			BackedUpVolumes:      append([]string(nil), r.Scope.BackedUpVolumes...),
			StagedVolumes:        append([]string(nil), r.Scope.StagedVolumes...),
			RestoredVolumes:      append([]string(nil), r.Scope.RestoredVolumes...),
			VerifiedDependencies: append([]string(nil), r.Scope.VerifiedDependencies...),
			ConfigFilesVerified:  append([]string(nil), r.Scope.ConfigFilesVerified...),
			SecretSlotsVerified:  append([]string(nil), r.Scope.SecretSlotsVerified...),
		},
		EvidenceAge: &EvidenceAge{
			SnapshotAnchorID:   r.EvidenceAge.SnapshotAnchorID,
			SnapshotCreatedAt:  r.EvidenceAge.SnapshotCreatedAt.UTC(),
			SnapshotAgeSeconds: r.EvidenceAge.SnapshotAgeSeconds,
			RestoreResultID:    r.EvidenceAge.RestoreResultID,
			RestoreCompletedAt: r.EvidenceAge.RestoreCompletedAt.UTC(),
			DrillStartedAt:     r.EvidenceAge.DrillStartedAt.UTC(),
			DrillCompletedAt:   r.EvidenceAge.DrillCompletedAt.UTC(),
			DrillDurationMS:    r.EvidenceAge.DrillDurationMS,
		},
		Unknowns:         append([]string(nil), r.Unknowns...),
		SnapshotAnchorID: r.EvidenceAge.SnapshotAnchorID,
		DatabaseName:     r.Readiness.DatabaseName,
		PublicTableCount: r.Readiness.PublicTableCount,
		EntryHTTPStatus:  r.Readiness.EntryHTTPStatus,
	}
}

func (r applicationRecoveryReceiptWire) incomplete() string {
	if r.SchemaVersion != ApplicationRecoveryReceiptSchema {
		return "unsupported schema"
	}
	switch {
	case !drillIDPattern.MatchString(r.DrillID):
		return "drillId is missing or malformed"
	case !text(r.ReceiptPath):
		return "receiptPath is missing"
	case !identifier(r.WorkloadRef):
		return "workloadRef is missing or malformed"
	case !identifier(r.ModuleRef):
		return "moduleRef is missing or malformed"
	case !version(r.AppRelease):
		return "appRelease is missing, zero or unpinned"
	case !pinnedImage(r.PostgresImage):
		return "postgresImage is missing, zero or unpinned"
	}
	if reason := r.validateScopeAndVersions(); reason != "" {
		return reason
	}
	if reason := r.validateEvidenceTimestamps(); reason != "" {
		return reason
	}
	if reason := r.validateIsolation(); reason != "" {
		return reason
	}
	if reason := r.validateReadiness(); reason != "" {
		return reason
	}
	if reason := r.validateDataReadback(); reason != "" {
		return reason
	}
	if r.Unknowns == nil {
		return "unknowns array is missing"
	}
	if len(r.Unknowns) > maxListEntries {
		return "unknowns are oversized"
	}
	return ""
}

func (r applicationRecoveryReceiptWire) validateScopeAndVersions() string {
	s := r.Scope
	switch {
	case !identifier(s.SiteRef):
		return "scope.siteRef is missing or malformed"
	case !identifier(s.NodeRef):
		return "scope.nodeRef is missing or malformed"
	case !identifier(s.LinuxProfile):
		return "scope.linuxProfile is missing or malformed"
	case !identifier(s.LiveProject):
		return "scope.liveProject is missing or malformed"
	case !identifier(s.CloneProject):
		return "scope.cloneProject is missing or malformed"
	case s.CloneProject == s.LiveProject:
		return "scope.cloneProject collides with liveProject"
	case len(s.BackedUpVolumes) == 0 || len(s.BackedUpVolumes) > maxListEntries:
		return "scope.backedUpVolumes is empty or oversized"
	case len(s.StagedVolumes) == 0 || len(s.StagedVolumes) > maxListEntries:
		return "scope.stagedVolumes is empty or oversized"
	case len(s.RestoredVolumes) == 0 || len(s.RestoredVolumes) > maxListEntries:
		return "scope.restoredVolumes is empty or oversized"
	case len(s.VerifiedDependencies) == 0 || len(s.VerifiedDependencies) > maxListEntries:
		return "scope.verifiedDependencies is empty or oversized"
	case len(s.ConfigFilesVerified) == 0 || len(s.ConfigFilesVerified) > maxListEntries:
		return "scope.configFilesVerified is empty or oversized"
	case len(s.SecretSlotsVerified) == 0 || len(s.SecretSlotsVerified) > maxListEntries:
		return "scope.secretSlotsVerified is empty or oversized"
	}
	for _, list := range [][]string{s.BackedUpVolumes, s.StagedVolumes, s.RestoredVolumes, s.VerifiedDependencies, s.ConfigFilesVerified, s.SecretSlotsVerified} {
		for _, item := range list {
			if !identifier(item) {
				return fmt.Sprintf("scope entry %q is malformed", item)
			}
		}
	}
	stagedSet := stringSet(s.StagedVolumes)
	for _, bv := range s.BackedUpVolumes {
		if !stagedSet[bv] {
			return fmt.Sprintf("backed-up volume %q is missing from stagedVolumes", bv)
		}
	}
	v := r.Versions
	switch {
	case !version(v.StackKitVersion):
		return "versions.stackkitVersion is missing, zero or unpinned"
	case !digest(v.PlanHash):
		return "versions.planHash is missing or malformed"
	case !digest(v.ManifestHash):
		return "versions.manifestHash is missing or malformed"
	case !digest(v.PolicyArtifactDigest):
		return "versions.policyArtifactDigest is missing or malformed"
	case !pinnedImage(v.KopiaHelperImage):
		return "versions.kopiaHelperImage is missing, zero or unpinned"
	case len(r.DependencyVersions) == 0 || len(r.DependencyVersions) > maxListEntries:
		return "dependencyVersions is empty or oversized"
	}
	for dep, ver := range r.DependencyVersions {
		if !identifier(dep) || !pinnedImage(ver) {
			return fmt.Sprintf("dependencyVersions[%q] is missing or unpinned", dep)
		}
	}
	for _, dep := range s.VerifiedDependencies {
		if _, ok := r.DependencyVersions[dep]; !ok {
			return fmt.Sprintf("verified dependency %q has no pinned version in dependencyVersions", dep)
		}
	}
	return ""
}

func (r applicationRecoveryReceiptWire) validateEvidenceTimestamps() string {
	ea := r.EvidenceAge
	switch {
	case !digest(ea.SnapshotAnchorID):
		return "evidenceAge.snapshotAnchorId is missing or malformed"
	case !digest(ea.RestoreResultID):
		return "evidenceAge.restoreResultId is missing or malformed"
	case ea.SnapshotCreatedAt.IsZero():
		return "evidenceAge.snapshotCreatedAt is missing"
	case ea.SnapshotAgeSeconds < 0:
		return "evidenceAge.snapshotAgeSeconds is negative"
	case ea.RestoreCompletedAt.IsZero():
		return "evidenceAge.restoreCompletedAt is missing"
	case ea.DrillStartedAt.IsZero():
		return "evidenceAge.drillStartedAt is missing"
	case ea.DrillCompletedAt.IsZero():
		return "evidenceAge.drillCompletedAt is missing"
	case ea.DrillDurationMS <= 0:
		return "evidenceAge.drillDurationMs was not measured"
	case ea.DrillCompletedAt.Before(ea.DrillStartedAt):
		return "evidenceAge.drillCompletedAt precedes drillStartedAt"
	case ea.RestoreCompletedAt.Before(ea.SnapshotCreatedAt):
		return "evidenceAge.restoreCompletedAt precedes snapshotCreatedAt"
	case ea.DrillCompletedAt.Before(ea.SnapshotCreatedAt):
		return "evidenceAge.drillCompletedAt precedes snapshotCreatedAt"
	}
	return ""
}

func (r applicationRecoveryReceiptWire) validateIsolation() string {
	iso := r.Isolation
	switch {
	case iso.CloneProject != r.Scope.CloneProject:
		return "isolation.cloneProject differs from scope.cloneProject"
	case !iso.LiveProjectUntouched:
		return "isolation.liveProjectUntouched is false"
	case !iso.LiveVolumesUnmounted:
		return "isolation.liveVolumesUnmounted is false"
	case !iso.InternalNetworksOnly:
		return "isolation.internalNetworksOnly is false"
	case !iso.MasqueradeDisabled:
		return "isolation.masqueradeDisabled is false"
	case !iso.RoutingLabelsStripped:
		return "isolation.routingLabelsStripped is false"
	case !iso.PublishedHostPortsOnlyLoopback:
		return "isolation.publishedHostPortsOnlyLoopback is false"
	case !iso.OutboundNotificationsProhibited:
		return "isolation.outboundNotificationsProhibited is false"
	case iso.OutboundNotificationsDetected:
		return "outbound notifications were detected during the isolated recovery drill"
	case !iso.CloneResourcesCleanedUp:
		return "isolation.cloneResourcesCleanedUp is false"
	}
	return ""
}

func (r applicationRecoveryReceiptWire) validateReadiness() string {
	rd := r.Readiness
	switch {
	case !rd.DatabaseReady:
		return "readiness.databaseReady is false"
	case !identifier(rd.DatabaseName):
		return "readiness.databaseName is missing or malformed"
	case rd.PublicTableCount <= 0:
		return "readiness.publicTableCount is zero"
	case !rd.EntryHTTPReady || rd.EntryHTTPStatus < 200 || rd.EntryHTTPStatus >= 400:
		return "readiness.entryHttpReady failed"
	case len(rd.DependencyChecks) == 0 || len(rd.DependencyChecks) > maxListEntries:
		return "readiness.dependencyChecks is empty or oversized"
	}
	checked := make(map[string]dependencyCheckWire, len(rd.DependencyChecks))
	for _, dc := range rd.DependencyChecks {
		if !identifier(dc.ComponentRef) || !identifier(dc.Role) || !identifier(dc.Lifecycle) || !identifier(dc.State) {
			return fmt.Sprintf("dependency check %q has missing metadata", dc.ComponentRef)
		}
		if !dc.Ready || dc.ExitCode != 0 {
			return fmt.Sprintf("dependency %q is not ready (state=%q exit=%d)", dc.ComponentRef, dc.State, dc.ExitCode)
		}
		checked[dc.ComponentRef] = dc
	}
	for _, dep := range r.Scope.VerifiedDependencies {
		if _, ok := checked[dep]; !ok {
			return fmt.Sprintf("verified dependency %q lacks a readiness check", dep)
		}
	}
	return ""
}

func (r applicationRecoveryReceiptWire) validateDataReadback() string {
	dr := r.DataReadback
	if dr.Method != readbackMethod {
		return fmt.Sprintf("dataReadback.method %q is not %s", dr.Method, readbackMethod)
	}
	if len(dr.Volumes) == 0 || len(dr.Volumes) > maxListEntries {
		return "dataReadback.volumes is empty or oversized"
	}
	restoredSet := stringSet(r.Scope.RestoredVolumes)
	byLive := make(map[string]volumeVerificationWire, len(dr.Volumes))
	for _, vol := range dr.Volumes {
		switch {
		case !identifier(vol.LiveName) || !identifier(vol.CloneName):
			return "dataReadback volume name is missing or malformed"
		case !restoredSet[vol.CloneName]:
			return fmt.Sprintf("dataReadback clone volume %q is missing from scope.restoredVolumes", vol.CloneName)
		case vol.Files <= 0 || vol.Bytes <= 0:
			return fmt.Sprintf("dataReadback volume %q has empty readback (files=%d bytes=%d)", vol.LiveName, vol.Files, vol.Bytes)
		case !digest(vol.Digest):
			return fmt.Sprintf("dataReadback volume %q lacks a sha256 digest", vol.LiveName)
		case !vol.MatchesStaged:
			return fmt.Sprintf("dataReadback volume %q did not match staged data", vol.LiveName)
		}
		if _, dup := byLive[vol.LiveName]; dup {
			return fmt.Sprintf("dataReadback volume %q is listed twice", vol.LiveName)
		}
		byLive[vol.LiveName] = vol
	}
	for _, bv := range r.Scope.BackedUpVolumes {
		if _, ok := byLive[bv]; !ok {
			return fmt.Sprintf("backed-up volume %q lacks dataReadback verification", bv)
		}
	}
	return ""
}

// freshness orders an observation against the evaluation clock.
func freshness(observed, now time.Time, maxAge, skew time.Duration) (Status, string, int64) {
	if observed.After(now.Add(skew)) {
		return StatusFuture, "observation lies in the future", 0
	}
	if age := now.Sub(observed); age > maxAge {
		return StatusStale, fmt.Sprintf("evidence is %s old, the bound is %s", age.Truncate(time.Second), maxAge), int64(age.Seconds())
	}
	return StatusVerified, "", 0
}
