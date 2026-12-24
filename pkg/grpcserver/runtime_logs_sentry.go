//go:build !kombify_full_local

package grpcserver

import (
	"regexp"
	"time"

	"github.com/getsentry/sentry-go"
)

// runtimeLogVariable matches what differs between two log lines of one cause:
// identifiers, addresses, times and counts.
var runtimeLogVariable = regexp.MustCompile(`[0-9a-fA-F]{8,}|[0-9]+`)

func captureRuntimeLogIfError(entry AgentLogEntry) {
	if runtimeLogLevelRank(entry.Level) < runtimeLogLevelRank("error") {
		return
	}
	if entry.Source == stackKitLogSource && (entry.JobID != "" || entry.Fields["command_id"] != "" || entry.Fields["job_id"] != "") {
		// The output of one command on a home. The job or request that sent the
		// command reports its outcome once; every line of it would repeat that.
		return
	}
	hub := sentry.CurrentHub()
	if hub == nil || hub.Client() == nil {
		return
	}
	hub.WithScope(func(scope *sentry.Scope) {
		// Without this, Sentry puts all of them into one issue: they share the
		// call site.
		scope.SetFingerprint([]string{"runtime-log", firstRuntimeLogValue(entry.Source, "runtime"), runtimeLogVariable.ReplaceAllString(entry.Message, "#")})
		scope.SetTag("source", firstRuntimeLogValue(entry.Source, "runtime"))
		scope.SetTag("level", entry.Level)
		for key, value := range map[string]string{
			"tenant_id":         entry.TenantID,
			"agent_id":          entry.AgentID,
			"stack_id":          entry.StackID,
			"job_id":            entry.JobID,
			"lease_id":          entry.LeaseID,
			"provider":          entry.Provider,
			"runtime_action_id": entry.RuntimeActionID,
			"runtime_target_id": entry.RuntimeTargetID,
			"server_id":         entry.ServerID,
			"service_id":        entry.ServiceID,
			"service_name":      entry.ServiceName,
			"container_id":      entry.ContainerID,
			"trace_id":          entry.TraceID,
		} {
			if value != "" {
				scope.SetTag(key, value)
			}
		}
		scope.SetContext("runtime_log", sentry.Context{
			"id":          entry.ID,
			"timestamp":   entry.Timestamp.Format(time.RFC3339Nano),
			"ingested_at": entry.IngestedAt.Format(time.RFC3339Nano),
			"fields":      entry.Fields,
		})
		hub.CaptureMessage(firstRuntimeLogValue(entry.Message, "runtime error log received"))
	})
}
