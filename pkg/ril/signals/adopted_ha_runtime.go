package signals

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
)

// RegisterRemediation installs a remediation template for one alert rule on
// this outbox without mutating the package-wide DefaultRemediationPolicy.
func (o *PostgresOutbox) RegisterRemediation(rule string, template RemediationTemplate) {
	if o == nil || strings.TrimSpace(rule) == "" || template == nil {
		return
	}
	if o.remediation == nil {
		o.remediation = RemediationPolicy{}
	}
	o.remediation[strings.TrimSpace(rule)] = template
}

// ProjectAdoptedHAFailure implements controlplane.AdoptedHAFailureProjector.
// Inside the Guard inventory transaction it:
//  1. Verifies the failing service is an adopted Home Assistant instance
//     (native StackKits services return nil immediately).
//  2. Deduplicates active incidents or reopens cleanly on post-closure
//     recurrence via incidents.ObserveFailureTx (ignoring stale pre-closure
//     samples).
//  3. Builds the fail-closed K34/K37/K39 RIL incident envelope (preserving
//     #7263 consent enforcement, freshness, lost-reply readback locks, and
//     prior episode history).
//  4. Commits the signal to ril_signal_outbox; when the registered
//     AlertRuleAdoptedHAIncident remediation policy admits a restart card,
//     Emit creates the governed card and binds it to the incident episode in
//     the same transaction.
func (o *PostgresOutbox) ProjectAdoptedHAFailure(
	ctx context.Context,
	tx *sql.Tx,
	server *controlplane.ServerRuntime,
	service *controlplane.ServiceRuntime,
	observedAt time.Time,
) error {
	if o == nil || tx == nil || server == nil || service == nil {
		return nil
	}
	if strings.TrimSpace(server.OwnerSubjectID) == "" {
		return nil
	}
	identity, err := ExtractAdoptedHAIdentity(service, server.TenantID, server.OwnerSubjectID)
	if errors.Is(err, ErrNotAdoptedHomeAssistant) {
		return nil
	}
	if err != nil {
		return err
	}
	now := observedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, freshness, sampleAt := EvaluateServerFreshness(server, service, now)
	if sampleAt.IsZero() {
		sampleAt = now
	}
	obsRes, err := incidents.ObserveFailureTx(ctx, tx, incidents.FailureObservation{
		TenantID:          server.TenantID,
		OwnerSubjectID:    server.OwnerSubjectID,
		ServerID:          server.ID,
		ServiceID:         identity.ServiceID,
		ServiceControlKey: adoptedServiceControlKey(service),
		ContainerID:       identity.ContainerID,
		SourceRevision:    identity.SourceRevision,
		AdoptionID:        identity.AdoptionID,
		SourceMode:        identity.SourceMode,
		CauseClass:        recordedAdoptedHACause(server, service, identity, now),
		FreshnessStatus:   freshness,
		ObservedAt:        sampleAt,
	})
	if err != nil {
		return err
	}
	if obsRes.Disposition == incidents.DispositionStaleIgnored {
		return nil
	}
	obs, env, err := BuildAdoptedHAIncidentObservation(AdoptedHAIncidentSignalInput{
		TenantID:       server.TenantID,
		OwnerSubjectID: server.OwnerSubjectID,
		Server:         server,
		Service:        service,
		Incident:       obsRes.Incident,
		Now:            now,
	})
	if errors.Is(err, ErrInvalidSignal) || errors.Is(err, ErrNotAdoptedHomeAssistant) {
		return nil
	}
	if err != nil {
		return err
	}
	obs.runtimeServer = server
	obs.runtimeService = service
	obs.runtimeIncident = obsRes.Incident
	_, _, err = o.emitTx(ctx, tx, obs, env)
	return err
}

func adoptedServiceControlKey(service *controlplane.ServiceRuntime) string {
	if service == nil {
		return ""
	}
	if service.Metadata != nil {
		if raw, ok := service.Metadata["declared_control_service_key"].(string); ok && strings.TrimSpace(raw) != "" {
			return strings.TrimSpace(raw)
		}
	}
	return strings.TrimSpace(service.ServiceKey)
}

var _ controlplane.AdoptedHAFailureProjector = (*PostgresOutbox)(nil)
