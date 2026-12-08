package main

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

const rilSignalGatewayURLEnv = "HOMELAB_RIL_SIGNAL_GATEWAY_URL"

func bootRILSignalRuntime(v2 *v2Boot, edition config.Edition, revision string, log *logger.Logger) (*signals.PostgresOutbox, *signals.Worker) {
	if v2 == nil || v2.db == nil || v2.db.DB == nil {
		return nil, nil
	}
	outbox := signals.NewPostgresOutbox(v2.db.DB)
	if err := serviceauth.Check(); err != nil {
		log.Warn("ril_signal_publisher_disabled", "reason", "SERVICE_AUTH_ED25519_PRIVATE_KEY malformed")
		return outbox, nil
	}
	if !serviceauth.CanSign("") {
		log.Warn("ril_signal_publisher_disabled", "reason", "SERVICE_AUTH_ED25519_PRIVATE_KEY missing")
		return outbox, nil
	}
	gatewayURL := resolveRILSignalGatewayURL(edition, os.Getenv(rilSignalGatewayURLEnv))
	if gatewayURL == "" {
		log.Warn("ril_signal_publisher_disabled", "reason", "self-hosted gateway URL missing")
		return outbox, nil
	}
	publisher, err := signals.NewGatewayPublisher(
		gatewayURL,
		&http.Client{Timeout: 15 * time.Second},
	)
	if err != nil {
		log.Warn("ril_signal_publisher_disabled", "reason", err.Error())
		return outbox, nil
	}
	ownerSuffix := strings.TrimSpace(revision)
	if len(ownerSuffix) > 12 {
		ownerSuffix = ownerSuffix[:12]
	}
	if ownerSuffix == "" || ownerSuffix == "dev" {
		ownerSuffix = "local"
	}
	worker := &signals.Worker{
		Outbox: outbox, Publisher: publisher,
		Owner: "ril-publisher/" + ownerSuffix, Lease: 30 * time.Second,
		Poll: 2 * time.Second,
		OnError: func(err error) {
			log.Warn("ril_signal_publish_failed", "error", err)
		},
	}
	log.Info("ril_signal_publisher_ready", "gateway", gatewayURL)
	return outbox, worker
}

func resolveRILSignalGatewayURL(edition config.Edition, configured string) string {
	if url := strings.TrimSpace(configured); url != "" {
		return url
	}
	if edition == config.EditionSelfHostOSS {
		return ""
	}
	return signals.DefaultGatewaySignalURL
}
