package main

import (
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// bootDriftScheduler composes the scheduled Advanced drift detection over the
// canonical drift schedule tenant directory. It returns nil when drift
// scheduling is disabled or the control-plane database is unavailable.
func bootDriftScheduler(boot *v2Boot, cfg *config.Config, orch *orchestrator.Orchestrator, log *logger.Logger) *orchestrator.DriftScheduler {
	if cfg == nil || !cfg.Drift.Enabled || orch == nil {
		return nil
	}
	store := controlPlanePostgresStore(boot)
	if store == nil {
		return nil
	}
	scheduler, err := orch.NewDriftScheduler(orchestrator.DriftSchedulerConfig{
		Directory: store,
		Interval:  cfg.Drift.DriftIntervalDuration(),
		Lock:      boot.backgroundLock,
		OnError: func(err error) {
			if log != nil {
				log.Warn("drift_schedule_pass_error", "error", err)
			}
		},
	})
	if err != nil {
		if log != nil {
			log.Warn("drift_scheduler_unavailable", "error", err)
		}
		return nil
	}
	return scheduler
}

// bootLinkRenewalSweeper composes the renewal of Modern Homelab links (S7)
// over the same tenant directory. It returns nil without the control-plane
// database; a pass does nothing while the link contract is unreleased.
func bootLinkRenewalSweeper(boot *v2Boot, orch *orchestrator.Orchestrator, log *logger.Logger) *orchestrator.LinkRenewalSweeper {
	if orch == nil {
		return nil
	}
	store := controlPlanePostgresStore(boot)
	if store == nil {
		return nil
	}
	sweeper, err := orch.NewLinkRenewalSweeper(orchestrator.LinkRenewalSweeperConfig{
		Directory: store,
		Lock:      boot.backgroundLock,
		OnError: func(err error) {
			if log != nil {
				log.Warn("link_renewal_pass_error", "error", err)
			}
		},
	})
	if err != nil {
		if log != nil {
			log.Warn("link_renewal_unavailable", "error", err)
		}
		return nil
	}
	return sweeper
}
