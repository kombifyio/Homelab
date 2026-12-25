package main

import (
	"database/sql"
	"fmt"
	"os"

	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/routes"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/ril/signals"
)

func bootMonitoring(cfg *config.Config, grpcSrv *grpcserver.Server, log *logger.Logger, dbPool *sql.DB, notificationOutbox *productnotifications.Outbox, rilSignalOutbox *signals.PostgresOutbox) *monitoringBoot {
	boot := &monitoringBoot{
		dataDir: cfg.Monitoring.TSDBDir,
		status: routes.MonitoringStatusMetadata{
			QueryBackend:       "embedded-tsdb",
			IngestBackend:      "embedded-tsdb",
			CollectorMode:      cfg.Monitoring.CollectorMode,
			CompatibilityMode:  "dual-ingest",
			IngestFreshnessTTL: cfg.Monitoring.IngestFreshnessTTLDuration(),
			OTLPRequirement:    cfg.Monitoring.OTLPLaneRequirement,
			LegacyRequirement:  cfg.Monitoring.LegacyPushLaneRequirement,
		},
	}
	boot.tsdb = newMonitorTSDB(cfg, grpcSrv, log)
	boot.notifyOutbox = notificationOutbox
	outboxes, optional := buildAlertNotifiers(notificationOutbox, rilSignalOutbox)
	// Drive health sends directly. The alert engine stages the two outboxes
	// with its own transitions and sends the optional channels only once.
	boot.alertNotifier = combinedNotifier(append(outboxes, optional...))
	// A failed TSDB is nil; wrapping that nil pointer in the interface would make
	// every query dereference it and crash the process, so leave the backend unset.
	if boot.tsdb != nil {
		boot.queryBackend = boot.tsdb
	}
	configureRemoteMonitoringBackend(cfg, log, boot)
	if boot.tsdb == nil || grpcSrv == nil {
		boot.status.IngestBackend = "unavailable"
		boot.status.CompatibilityMode = "query-only"
	}
	if boot.queryBackend != nil {
		var alertStore monitoring.AlertStateStore
		if dbPool != nil {
			alertStore = monitoring.NewPostgresAlertStateStore(dbPool)
		}
		boot.alertEngine = monitoring.NewAlertEngine(boot.queryBackend, combinedNotifier(optional), monitoring.DefaultAlertRulesForOutboxRetention(serverRegistryOutboxRetention()), monitoring.AlertEngineConfig{
			Outboxes: outboxes,
			Interval: cfg.Monitoring.AlertIntervalDuration(),
			Logger:   log.Logger,
			Store:    alertStore,
		})
	}
	return boot
}

func newMonitorTSDB(cfg *config.Config, grpcSrv *grpcserver.Server, log *logger.Logger) *monitoring.MonitorTSDB {
	monitorTSDB, err := monitoring.NewMonitorTSDB(monitoring.TSDBConfig{
		DataDir: cfg.Monitoring.TSDBDir,
		Logger:  log.Logger,
	})
	if err != nil {
		fmt.Printf("  Monitoring:    TSDB init failed: %v\n", err)
		return nil
	}
	if grpcSrv != nil {
		grpcSrv.SetMonitorTSDB(monitorTSDB)
	}
	return monitorTSDB
}

func configureRemoteMonitoringBackend(cfg *config.Config, log *logger.Logger, boot *monitoringBoot) {
	if cfg.Monitoring.QueryBackendURL == "" {
		return
	}
	remote, err := monitoring.NewHTTPPromQLBackend(monitoring.HTTPPromQLBackendConfig{
		BaseURL: cfg.Monitoring.QueryBackendURL,
		Logger:  log.Logger,
	})
	if err != nil {
		log.Error("monitor_query_backend_invalid", "url", cfg.Monitoring.QueryBackendURL, "error", err)
		return
	}
	boot.remote = remote
	boot.queryBackend = remote
	boot.status.QueryBackend = "remote-promql"
	boot.status.QueryBackendURL = remote.RedactedBaseURL()
	log.Info("monitor_query_backend_remote", "url", remote.RedactedBaseURL())
}

func buildAlertNotifiers(notificationOutbox *productnotifications.Outbox, rilSignalOutbox *signals.PostgresOutbox) (outboxes, optional []monitoring.Notifier) {
	if notificationOutbox != nil {
		outboxes = append(outboxes, &productAlertNotifier{outbox: notificationOutbox})
	}
	if rilSignalOutbox != nil {
		outboxes = append(outboxes, &rilSignalAlertNotifier{outbox: rilSignalOutbox})
	}
	if tgToken := os.Getenv("HOMELAB_ALERT_TELEGRAM_TOKEN"); tgToken != "" {
		if chatID := os.Getenv("HOMELAB_ALERT_TELEGRAM_CHAT_ID"); chatID != "" {
			optional = append(optional, monitoring.NewTelegramNotifier(tgToken, chatID))
		}
	}
	if webhookURL := os.Getenv("HOMELAB_ALERT_WEBHOOK_URL"); webhookURL != "" {
		optional = append(optional, monitoring.NewWebhookNotifier(webhookURL))
	}
	return outboxes, optional
}

func combinedNotifier(notifiers []monitoring.Notifier) monitoring.Notifier {
	if len(notifiers) == 0 {
		return nil
	}
	return monitoring.NewMultiNotifier(notifiers...)
}
