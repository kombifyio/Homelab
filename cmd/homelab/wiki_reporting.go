package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

const (
	wikiQueueLimit       = 256
	wikiSweepPage        = 16
	wikiSweepInterval    = 30 * time.Minute
	wikiOperationTimeout = 30 * time.Second
)

type wikiReportTarget struct {
	tenant, owner, stack string
}

type wikiReporting struct {
	boot     *v2Boot
	log      *logger.Logger
	store    *controlplane.PostgresStore
	reporter routes.WikiReporter
	mu       sync.Mutex
	pending  map[wikiReportTarget]struct{}
}

func newWikiReporting(deps routeDeps) *wikiReporting {
	if !config.RunsSharedWork() || deps.v2 == nil || deps.v2.db == nil {
		return nil
	}
	return &wikiReporting{boot: deps.v2, log: deps.log, store: controlplane.NewPostgresStore(deps.v2.db.DB),
		pending: make(map[wikiReportTarget]struct{})}
}

func (w *wikiReporting) start(lifecycle *backgroundRuntimeLifecycle, orch *orchestrator.Orchestrator) {
	if w == nil {
		return
	}
	w.log.Info("wiki_reporting", "state", w.reporter.State())
	if w.reporter.State() != "ready" {
		return
	}
	orch.AddTerminalJobObserver(w)
	lifecycle.run(w.run)
}

func (w *wikiReporting) enqueueOwner(tenant, owner string) {
	w.enqueue(wikiReportTarget{tenant: tenant, owner: owner})
}

func (w *wikiReporting) enqueue(target wikiReportTarget) {
	if w.reporter.State() != "ready" || target.tenant == "" || (target.owner == "" && target.stack == "") {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) < wikiQueueLimit {
		w.pending[target] = struct{}{}
	}
}

func (w *wikiReporting) ObserveTerminalJob(_ context.Context, job jobs.JobSnapshot) error {
	tenant, _ := job.Payload["tenant_id"].(string)
	owner, _ := job.Payload["owner_id"].(string)
	stack, _ := job.Payload["stack_id"].(string)
	if stack == "" && job.TargetType == "stack" {
		stack = job.TargetID
	}
	if owner != "" {
		w.enqueueOwner(tenant, owner)
	} else {
		w.enqueue(wikiReportTarget{tenant: tenant, stack: stack})
	}
	return nil
}

func (w *wikiReporting) run(ctx context.Context) {
	ctx = w.boot.systemContext(ctx)
	flush := time.NewTicker(5 * time.Second)
	defer flush.Stop()
	sweep := time.NewTimer(time.Minute)
	defer sweep.Stop()
	var tenant, afterOwner string
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			w.reportNext(ctx)
		case <-sweep.C:
			more := w.sweepPage(ctx, &tenant, &afterOwner)
			if more {
				sweep.Reset(2 * time.Minute)
			} else {
				sweep.Reset(wikiSweepInterval)
			}
		}
	}
}

func (w *wikiReporting) reportNext(ctx context.Context) {
	w.mu.Lock()
	var target wikiReportTarget
	for pending := range w.pending {
		target = pending
		delete(w.pending, pending)
		break
	}
	w.mu.Unlock()
	if target.tenant == "" {
		return
	}
	requestCtx, cancel := context.WithTimeout(ctx, wikiOperationTimeout)
	defer cancel()
	if target.stack != "" {
		stack, err := w.store.GetStack(requestCtx, target.tenant, target.stack)
		if err != nil || stack == nil {
			return
		}
		w.enqueueOwner(target.tenant, stack.OwnerSubjectID)
		return
	}
	scope, err := controlplane.NewOwnerInventoryReadScope(target.tenant, target.owner)
	if err != nil {
		return
	}
	delivery, _, err := w.reporter.Report(requestCtx, scope)
	if err != nil && ctx.Err() == nil {
		w.log.Warn("wiki_report_failed", "status", delivery.Status, "reason", delivery.Reason,
			"spaces", len(delivery.Spaces), "failed", delivery.Failed)
	}
}

func (w *wikiReporting) sweepPage(ctx context.Context, tenant, afterOwner *string) bool {
	readCtx, cancel := context.WithTimeout(ctx, wikiOperationTimeout)
	defer cancel()
	if *afterOwner == "" {
		tenants, err := w.store.ListServerProjectionTenants(readCtx, *tenant, 1)
		if err != nil || len(tenants) == 0 {
			if err != nil && ctx.Err() == nil {
				w.log.Warn("wiki_report_sweep_failed", "stage", "tenants")
			}
			*tenant = ""
			return false
		}
		*tenant = tenants[0]
	}
	owners, err := w.store.ListWikiOwners(readCtx, *tenant, *afterOwner, wikiSweepPage)
	if err != nil && ctx.Err() == nil {
		w.log.Warn("wiki_report_sweep_failed", "stage", "owners")
	}
	for _, owner := range owners {
		w.enqueueOwner(*tenant, strings.TrimSpace(owner))
	}
	*afterOwner = ""
	if len(owners) == wikiSweepPage {
		*afterOwner = owners[len(owners)-1]
	}
	return true
}
