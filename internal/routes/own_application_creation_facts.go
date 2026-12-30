package routes

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A created own application has no row when its creation ends: the server's
// next inventory adds its containers. The first inventory that shows them
// carries over what the creation stated, so the application appears with its
// status, its choices and the profile the owner gave with the document.

const (
	// ownApplicationCreationRetryAfter bounds how often a container without a
	// known creation asks the job history again.
	ownApplicationCreationRetryAfter = time.Hour
	ownApplicationCreationJobWindow  = 10
)

type ownApplicationCreations struct {
	jobs    controlplane.JobStore
	history controlplane.ServiceJobLister
	store   serviceProjectionStore
	mu      sync.Mutex
	tried   map[string]time.Time
}

// newOwnApplicationCreations returns nil, which carries nothing, when a store
// cannot list the jobs of one subject or write a projection.
func newOwnApplicationCreations(jobStore controlplane.JobStore, services controlplane.ServiceRuntimeStore) *ownApplicationCreations {
	history, lists := jobStore.(controlplane.ServiceJobLister)
	store, writes := services.(serviceProjectionStore)
	if !lists || !writes {
		return nil
	}
	return &ownApplicationCreations{jobs: jobStore, history: history, store: store, tried: map[string]time.Time{}}
}

// carry gives the reported containers of created applications their first
// status and profile. An application Stack it adopted speaks through its own
// record and is left alone. It reports whether a row changed.
func (c *ownApplicationCreations) carry(ctx context.Context, worker *controlplane.Worker, serverID, nodeRef string, rows []controlplane.ServiceRuntime, apps map[string]jobs.StackedApplication, reported map[string]workerInventoryService) bool {
	if c == nil || nodeRef == "" {
		return false
	}
	changed := false
	for i := range rows {
		project := jobs.OwnApplicationProject(rows[i])
		if project == "" || rows[i].ServerID != serverID {
			continue
		}
		if app, known := apps[project]; known && !app.Created {
			continue
		}
		if _, running := reported[controlplane.ServiceContainerIdentity(rows[i])]; !running {
			continue
		}
		status, known := jobs.ReadOwnApplicationStatus(&rows[i])
		if known && status.State != "removed" {
			continue
		}
		name, exact := strings.CutSuffix(strings.TrimPrefix(project, ownApplicationProjectPrefix), "-"+nodeRef)
		if !exact || !stackkitcommand.ValidOwnApplicationName(name) || !c.due(rows[i]) {
			continue
		}
		done, settled, err := c.carryRow(ctx, worker, rows[i], jobs.OwnApplicationSubject(serverID, name), status.At)
		if err != nil {
			slog.Warn("own_application_creation_not_carried", "service_id", rows[i].ID, "error", err.Error())
		}
		if settled && err == nil {
			c.mark(rows[i])
		}
		changed = changed || done
	}
	return changed
}

// carryRow writes the newest creation of the subject that ended after since
// onto the row. settled is false while a creation still runs.
func (c *ownApplicationCreations) carryRow(ctx context.Context, worker *controlplane.Worker, row controlplane.ServiceRuntime, subject string, since time.Time) (done, settled bool, err error) {
	history, err := c.history.ListJobsByService(ctx, worker.TenantID, worker.StackID, subject, ownApplicationCreationJobWindow)
	if err != nil {
		return false, false, err
	}
	settled = true
	for i := range history {
		if !strings.EqualFold(history[i].State, "completed") {
			settled = settled && isTerminalState(history[i].State)
			continue
		}
		job, err := readJobWithPayload(ctx, c.jobs, worker.TenantID, history[i].ID)
		if err != nil {
			return false, false, err
		}
		var request jobs.OwnApplicationRequest
		var answer stackkitcommand.OwnApplicationResult
		if !decodeStored(job.Payload["own_application"], &request) || !decodeStored(job.Result[jobs.OwnApplicationResultField], &answer) ||
			request.Step != stackkitcommand.OwnApplicationCreate || answer.State == "" {
			continue
		}
		at := job.UpdatedAt
		if job.CompletedAt != nil {
			at = *job.CompletedAt
		}
		if !at.After(since) {
			return false, settled, nil
		}
		if err := jobs.ProjectOwnApplicationCreation(ctx, c.store, worker.TenantID, row.ID, job.ID, request, answer, at.UTC()); err != nil {
			return false, false, err
		}
		return true, true, nil
	}
	return false, settled, nil
}

func decodeStored(value, into any) bool {
	encoded, err := json.Marshal(value)
	return err == nil && value != nil && json.Unmarshal(encoded, into) == nil
}

func ownApplicationCreationKey(row controlplane.ServiceRuntime) string {
	return row.ID + "/" + controlplane.ServiceContainerIdentity(row)
}

func (c *ownApplicationCreations) due(row controlplane.ServiceRuntime) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.tried[ownApplicationCreationKey(row)]) >= ownApplicationCreationRetryAfter
}

func (c *ownApplicationCreations) mark(row controlplane.ServiceRuntime) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, at := range c.tried {
		if time.Since(at) >= ownApplicationCreationRetryAfter {
			delete(c.tried, key)
		}
	}
	c.tried[ownApplicationCreationKey(row)] = time.Now()
}
