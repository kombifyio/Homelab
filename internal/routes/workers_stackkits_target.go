package routes

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
)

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
