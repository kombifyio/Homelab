package routes

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// jobPhaseView is one phase of a job as the owner sees it.
type jobPhaseView struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Message    string `json:"message,omitempty"`
	ObservedAt string `json:"observed_at,omitempty"`
}

const (
	// jobETAMinSamples is how many finished jobs of the same type and
	// operation an estimate needs; with fewer, estimated_completion_at is
	// omitted rather than guessed.
	jobETAMinSamples = 3
	jobETAMaxSamples = 10
	jobETASampleScan = 200
)

// jobEnrichment adds what a progress display needs to a job read: the phases
// of a StackKit lifecycle job, the service and server the job acts on, the
// target version of an application update and an estimated completion.
// Everything is read from what the job already recorded; nothing is invented.
type jobEnrichment struct {
	ctx      context.Context
	tenantID string
	services controlplane.ServiceRuntimeStore
	// samples lazily loads recent jobs of the tenant (or stack) the estimate
	// is computed from.
	samples      func() []controlplane.Job
	loadedSample bool
	sample       []controlplane.Job
	names        map[string]string
	hosts        map[string]string
	now          time.Time
}

func newJobEnrichment(ctx context.Context, tenantID string, services controlplane.ServiceRuntimeStore, samples func() []controlplane.Job) *jobEnrichment {
	return &jobEnrichment{ctx: ctx, tenantID: tenantID, services: services, samples: samples, names: map[string]string{}, hosts: map[string]string{}, now: time.Now().UTC()}
}

func jobReceipt(job controlplane.Job) map[string]any {
	receipt, _ := mapFromJSONAny(job.Result["service_action_receipt"])
	return receipt
}

// jobOperation is the operation a job runs: the service action of its
// receipt, else the StackKit lifecycle operation of its payload or result.
func jobOperation(job controlplane.Job) string {
	return firstNonEmptyString(
		stringFromAnyMap(jobReceipt(job), "action"),
		stringFromAnyMap(job.Payload, "operation"),
		stringFromAnyMap(job.Result, "operation"),
	)
}

func (en *jobEnrichment) apply(details map[string]any, job controlplane.Job) {
	if en == nil {
		return
	}
	receipt := jobReceipt(job)
	if operation := jobOperation(job); operation != "" {
		details["operation"] = operation
	}
	if target := jobTargetServer(job); target.serverID != "" {
		details["server_id"] = target.serverID
	}
	if serviceID := firstNonEmptyString(stringFromAnyMap(receipt, "service_id"), stringFromAnyMap(job.Result, "service_id")); serviceID != "" {
		details["service_id"] = serviceID
		if key := stringFromAnyMap(receipt, "service_key"); key != "" {
			details["service_key"] = key
		}
		if name := en.serviceName(serviceID, stringFromAnyMap(receipt, "service_key")); name != "" {
			details["service_name"] = name
		}
		if _, known := details["server_id"]; !known && en.hosts[serviceID] != "" {
			details["server_id"] = en.hosts[serviceID]
		}
	}
	if version := stringFromAnyMap(receipt, "version"); version != "" {
		details["target_version"] = version
	}
	if lifecycle := stackRuntimeLifecycleFromResult(job.Result); lifecycle != nil && len(lifecycle.Phases) > 0 {
		phases := make([]jobPhaseView, 0, len(lifecycle.Phases))
		index := 0
		for i, phase := range lifecycle.Phases {
			phases = append(phases, jobPhaseView{ID: phase.ID, Status: phase.Status, Message: phase.Message, ObservedAt: phase.ObservedAt})
			if phase.ID == lifecycle.CurrentPhase {
				index = i + 1
			}
		}
		details["phases"] = phases
		details["phase_count"] = len(phases)
		if lifecycle.CurrentPhase != "" {
			details["current_phase"] = lifecycle.CurrentPhase
		}
		if index > 0 {
			details["phase_index"] = index
		}
	}
	if estimate := en.estimatedCompletion(job); estimate != nil {
		details["estimated_completion_at"] = estimate.Format(time.RFC3339)
	}
}

func (en *jobEnrichment) serviceName(serviceID, fallback string) string {
	if name, ok := en.names[serviceID]; ok {
		return name
	}
	name := strings.TrimSpace(fallback)
	if en.services != nil {
		if service, err := en.services.GetServiceRuntime(en.ctx, en.tenantID, serviceID); err == nil && service != nil {
			if strings.TrimSpace(service.Name) != "" {
				name = strings.TrimSpace(service.Name)
			}
			en.hosts[serviceID] = strings.TrimSpace(service.ServerID)
		}
	}
	en.names[serviceID] = name
	return name
}

// estimatedCompletion is started_at plus the median duration of the last
// completed jobs of the same type and operation. It is nil for a job that is
// not running and when fewer than jobETAMinSamples such jobs exist. A job that
// already runs longer than the median keeps the estimate in the past.
func (en *jobEnrichment) estimatedCompletion(job controlplane.Job) *time.Time {
	if job.State != "running" || job.StartedAt == nil || en.samples == nil {
		return nil
	}
	if !en.loadedSample {
		en.sample, en.loadedSample = en.samples(), true
	}
	operation := jobOperation(job)
	finished := make([]controlplane.Job, 0, len(en.sample))
	for _, candidate := range en.sample {
		if candidate.ID == job.ID || candidate.Type != job.Type || candidate.State != "completed" ||
			candidate.StartedAt == nil || candidate.CompletedAt == nil ||
			!candidate.CompletedAt.After(*candidate.StartedAt) || jobOperation(candidate) != operation {
			continue
		}
		finished = append(finished, candidate)
	}
	sort.Slice(finished, func(i, j int) bool { return finished[i].CompletedAt.After(*finished[j].CompletedAt) })
	if len(finished) > jobETAMaxSamples {
		finished = finished[:jobETAMaxSamples]
	}
	if len(finished) < jobETAMinSamples {
		return nil
	}
	durations := make([]time.Duration, 0, len(finished))
	for _, candidate := range finished {
		durations = append(durations, candidate.CompletedAt.Sub(*candidate.StartedAt))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	median := durations[len(durations)/2]
	if len(durations)%2 == 0 {
		median = (durations[len(durations)/2-1] + durations[len(durations)/2]) / 2
	}
	estimate := job.StartedAt.UTC().Add(median)
	return &estimate
}
