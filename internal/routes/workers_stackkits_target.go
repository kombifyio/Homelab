package routes

import (
	"context"
	"errors"
	"net/http"
	"strings"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"golang.org/x/mod/semver"
)

// installedStackKitsResources is what a runtime report leaves on the worker:
// the report itself and, beyond the next one, the release it names. A report
// that names none (pending or failed) keeps the release of the one it replaces.
func installedStackKitsResources(previous map[string]any, snapshot runtimeconvergence.Snapshot) map[string]any {
	resources := map[string]any{"runtime_convergence": runtimeconvergence.Map(snapshot)}
	installed, _ := jobs.ReportedStackKitsReleases(&controlplane.Worker{Resources: resources})
	if installed == "" {
		installed, _ = jobs.ReportedStackKitsReleases(&controlplane.Worker{Resources: previous})
	}
	if installed != "" {
		resources[controlplane.WorkerStackKitsInstalledResourceKey] = installed
	}
	return resources
}

// repairStackKitsRuntime decides what a server gets that reports its installed
// runtime as damaged. An empty digest alone means a server without a runtime,
// which receives the published release; a damaged one belongs to the release
// of its home. serve lifts the withholding: the published release is the
// server's own, or it is a newer one that can take the home over. Homelab
// publishes one release only, so in that second case the home counts as an
// update that is not finished yet (StackKitsTargetSourceCLIFirst): it is backed
// up, and changes wait until the owner runs the update. A home whose release
// nothing names any more gets the published one: without it the server never
// runs a command again. Everything else is refused by name, and a known release
// is never lowered.
func (h workerRouteHandlers) repairStackKitsRuntime(e *httpx.Event, published string) (serve, refused bool) {
	named := damagedStackKitsRuntime(e.Request)
	agentID := strings.TrimSpace(e.Request.Header.Get(agentBinaryRuntimeAgentIDHeader))
	tenantID := runtimeAgentTenantIDFromRequest(e)
	if named == "" || h.wst == nil || agentID == "" || tenantID == "" {
		return false, false
	}
	refuse := func(reason, installed string) (bool, bool) {
		logger.Default().Warn("stackkits_runtime_damaged_not_repaired", "worker_id", agentID, "installed", installed, "published", published, "reason", reason)
		_ = httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The server's StackKits runtime is damaged and cannot be replaced: "+reason, nil)
		return false, true
	}
	worker, err := h.wst.GetWorker(e.Request.Context(), tenantID, agentID)
	if err != nil {
		return refuse("the server's own release could not be read", "")
	}
	if worker == nil || strings.TrimSpace(worker.StackID) == "" || controlplane.WorkerStackKitsTargetServes(worker, published) {
		return true, false
	}
	installed, err := h.damagedStackKitsRelease(e.Request.Context(), worker, named)
	if err != nil {
		return refuse("the release of its homelab could not be read", "")
	}
	if installed == "" {
		logger.Default().Warn("stackkits_runtime_served_for_unknown_release", "worker_id", agentID, "published", published)
		return true, false
	}
	order := semver.Compare(stackKitsTag(published), stackKitsTag(installed))
	if order == 0 {
		return true, false
	}
	if reason := damagedStackKitsTakeoverRefusal(order, installed, published); reason != "" {
		return refuse(reason, installed)
	}
	recorder, ok := h.wst.(controlplane.WorkerStackKitsTargetRecorder)
	if !ok {
		return refuse("the change of its release cannot be recorded", installed)
	}
	if err := recorder.RecordWorkerStackKitsTarget(e.Request.Context(), tenantID, agentID, controlplane.WorkerStackKitsTarget{
		Version: published, Outcome: controlplane.StackKitsTargetApproved,
		Source: controlplane.StackKitsTargetSourceCLIFirst, Previous: installed,
	}); err != nil {
		return refuse("the change of its release cannot be recorded", installed)
	}
	logger.Default().Info("stackkits_runtime_served_for_damaged_runtime", "worker_id", agentID, "installed", installed, "published", published)
	return true, false
}

// damagedStackKitsRuntime reads what a server says about its damaged runtime.
// It drops the conditional header of such a request, so that no answer tells
// the server that what it has is current.
func damagedStackKitsRuntime(request *http.Request) string {
	named := strings.TrimSpace(request.Header.Get(agentpkg.StackKitRuntimeDamagedHeader))
	if named != "" {
		request.Header.Del("If-None-Match")
	}
	return named
}

// damagedStackKitsRelease is the release the home of a damaged server is on:
// the one its last update left, the one the server names, the last known, or
// the one of the last recorded Apply. Empty means that nothing names it.
func (h workerRouteHandlers) damagedStackKitsRelease(ctx context.Context, worker *controlplane.Worker, named string) (string, error) {
	installed, _ := jobs.ReportedStackKitsReleases(worker)
	if installed == "" {
		installed, _ = worker.Resources[controlplane.WorkerStackKitsInstalledResourceKey].(string)
	}
	if target, ok := controlplane.WorkerStackKitsTargetOf(worker); ok && installed == "" && target.Outcome == controlplane.StackKitsTargetSucceeded {
		installed = target.Version
	}
	if semver.IsValid(stackKitsTag(named)) {
		installed = named
	}
	if home := controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed); home != "" {
		installed = home
	}
	if semver.IsValid(stackKitsTag(installed)) {
		return installed, nil
	}
	return h.appliedStackKitsRelease(ctx, worker)
}

// appliedStackKitsRelease is the release of the last Apply recorded for the
// worker's server, or "" when none is recorded.
func (h workerRouteHandlers) appliedStackKitsRelease(ctx context.Context, worker *controlplane.Worker) (string, error) {
	reader, ok := h.wst.(controlplane.AppliedStateReader)
	if !ok {
		return "", nil
	}
	rows, err := reader.ListStackAppliedStates(ctx, worker.TenantID, worker.StackID)
	if errors.Is(err, controlplane.ErrAppliedStateNotProvisioned) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	serverID := workerServerID(*worker, runtimeLeaseIDFromMetadata(worker.Capabilities))
	var newest controlplane.StackAppliedState
	for _, row := range rows {
		if (row.ServerID == "" || row.ServerID == serverID) && row.ReasonCode != jobs.AppliedStateReasonDestroyed &&
			semver.IsValid(stackKitsTag(row.Release.Version)) && row.ObservedAt.After(newest.ObservedAt) {
			newest = row
		}
	}
	return newest.Release.Version, nil
}

// damagedStackKitsTakeoverRefusal says why the published release cannot take
// over a home on installed; empty means it can. order compares the two.
func damagedStackKitsTakeoverRefusal(order int, installed, published string) string {
	switch {
	case order < 0:
		return "its homelab runs a newer release than this Homelab offers"
	case controlplane.StackKitsUpdatesOnHold || jobs.PocketID3UpgradeHeld(installed, published):
		return "the update to the offered release is on hold"
	case jobs.UpgradeSourceTooOld(installed):
		return "its homelab is too old for the offered release"
	}
	return ""
}

func stackKitsTag(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
}

// withheldStackKitsRuntime reports whether Homelab keeps a deployed node on
// its installed StackKits runtime. A newer CLI refuses every plan an older one
// compiled, so a deployed node receives the published release only as the
// target of a succeeded owner-approved governed upgrade, or of an approved one
// whose own CLI cannot run it (jobs.UpgradeNeedsTargetCLI); until then the
// runtime endpoint answers 304 for the installed bundle and the Guard reports
// the published release as available. A security patch takes the same path:
// Homelab starts its governed upgrade without approval (pkg/stackkitsupdate)
// and never serves a runtime under a plan the installed CLI compiled. A node
// without a deployment or without an installed runtime receives the published
// release. A node bound to a stack that never applied anything gets it through
// the target its first rollout records (jobs.AdmitFirstRolloutStackKitsRelease).
// A node whose installed release refuses its own home gets it at once: otherwise
// neither its backup nor any change to it ever starts again.
func (h workerRouteHandlers) withheldStackKitsRuntime(e *httpx.Event, published, installedDigest, publishedDigest string) bool {
	if installedDigest == "" || installedDigest == publishedDigest || h.wst == nil {
		return false
	}
	agentID := strings.TrimSpace(e.Request.Header.Get(agentBinaryRuntimeAgentIDHeader))
	tenantID := runtimeAgentTenantIDFromRequest(e)
	if agentID == "" || tenantID == "" {
		return false
	}
	worker, err := h.wst.GetWorker(e.Request.Context(), tenantID, agentID)
	if err != nil {
		return true
	}
	if worker == nil || strings.TrimSpace(worker.StackID) == "" {
		return false
	}
	if controlplane.WorkerStackKitsTargetServes(worker, published) {
		return false
	}
	backupReason := ""
	if h.posture != nil {
		// A status read despite the refusal names it too: that command reports
		// the last backup and makes no new one.
		if posture, postureErr := h.posture.Posture(e.Request.Context(), tenantID, agentID); postureErr == nil && posture != nil {
			backupReason = posture.Backup.ReasonCode
		}
	}
	installed, _ := jobs.ReportedStackKitsReleases(worker)
	// A node with an unfinished upgrade belongs to that upgrade.
	if controlplane.WorkerStackKitsUpgradeUnfinished(worker, installed) != "" || !jobs.StackKitsRefusesHome(installed, published, backupReason) {
		return true
	}
	recorder, ok := h.wst.(controlplane.WorkerStackKitsTargetRecorder)
	if !ok {
		return true
	}
	if err := recorder.RecordWorkerStackKitsTarget(e.Request.Context(), tenantID, agentID, controlplane.WorkerStackKitsTarget{
		Version: published, Outcome: controlplane.StackKitsTargetApproved,
		Source: controlplane.StackKitsTargetSourceRefusedHome, Previous: installed,
	}); err != nil {
		return true
	}
	logger.Default().Info("stackkits_runtime_served_for_refused_home", "worker_id", agentID, "installed", installed, "published", published, "reason", backupReason)
	return false
}
