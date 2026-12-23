package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	commonobservability "github.com/kombifyio/homelab/internal/gocommon/observability"

	"github.com/kombifyio/homelab/internal/routes"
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
	if projector, ok := v2.serverEventProjector.(signals.UnrepairedProjector); ok {
		outbox.Unrepaired = projector
	}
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
		OnUnrepaired: func(claim signals.Claim, cause error) { reportUnrepaired(claim, cause, log) },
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

// reportUnrepaired names why an automatic repair ended without the service
// running. A restart that could not be carried out is a fault on kombify's side
// and goes to Sentry, so nobody has to report it. A restart that ran without
// helping, the hourly limit and a missing permission are not.
func reportUnrepaired(claim signals.Claim, cause error, log *logger.Logger) {
	class, detail := routes.RepairCause(cause)
	log.Warn("managed_restart_unrepaired", "server_id", claim.Envelope.ServerID, "signal_id", claim.Envelope.SignalID,
		"attempts", claim.Attempts, "cause_class", class, "error", detail)
	if errors.Is(cause, signals.ErrRepairIneffective) || errors.Is(cause, signals.ErrRepairBudget) || errors.Is(cause, routes.ErrInventoryAccessDenied) {
		return
	}
	_ = commonobservability.CaptureErr(context.Background(), fmt.Errorf("automatic restart not carried out (%s): %s", class, detail))
}
