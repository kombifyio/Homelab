package signals

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// AdoptedHACause is one separately measured cause of trouble with an adopted
// Home Assistant installation.
type AdoptedHACause struct {
	Class      string
	ReasonCode string
}

// recordedAdoptedHACause is the cause class a new failure observation is
// stored with, so the episode history does not call a missing permission or an
// unreachable server a service failure. Without current evidence the server is
// the cause, also where a permission is missing: nothing else was measured.
// Otherwise it is the classification of the outgoing signal. A pending readback
// keeps its own cause in the store.
func recordedAdoptedHACause(server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime, identity AdoptedHAIdentity, now time.Time) string {
	connStatus, freshness, _ := EvaluateServerFreshness(server, service, now)
	if adoptedHAServerSilent(connStatus, freshness) {
		return incidents.CauseHostFailure
	}
	return classifyAdoptedHAIncident(AdoptedHAIncidentSignalInput{}, identity, connStatus, freshness,
		normalizedServiceHealth(service), incidents.FunctionalCheckNotRun).causeClass
}

// AssessAdoptedHACauses lists every cause that applies now, where the signal
// classification names only the first. It uses the signal's own rules. incident
// is the active incident of exactly this installation, or nil.
//
//   - A lost reply stands beside whatever else is measured.
//   - A service failure, and a permission missing to repair it, are only named
//     on current evidence: without it the state of the service is unknown and
//     the server is the cause.
func AssessAdoptedHACauses(server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime, identity AdoptedHAIdentity, incident *incidents.Incident, now time.Time) []AdoptedHACause {
	connStatus, freshness, _ := EvaluateServerFreshness(server, service, now)
	causes := []AdoptedHACause{}
	if incident != nil && (incident.ReadbackRequired || incident.Status == incidents.StatusAwaitingReadback) {
		causes = append(causes, AdoptedHACause{Class: incidents.CauseUnclearReply, ReasonCode: ErrorCodeOutcomeUnknown})
	}
	functionalCheck := incidents.FunctionalCheckNotRun
	if incident != nil {
		functionalCheck = incident.FunctionalCheckStatus
	}
	if adoptedHAServerSilent(connStatus, freshness) {
		return append(causes, AdoptedHACause{Class: incidents.CauseHostFailure, ReasonCode: hostUnavailableErrorCode(connStatus, freshness)})
	}
	if !isConcreteServiceFailure(normalizedServiceHealth(service), functionalCheck) {
		return causes
	}
	reason := "service_unhealthy"
	if functionalCheck == incidents.FunctionalCheckFailed {
		reason = "functional_check_failed"
	}
	causes = append(causes, AdoptedHACause{Class: incidents.CauseServiceFailure, ReasonCode: reason})
	if !identity.ConsentAllowsRestart || identity.ConsentDigest == "" {
		causes = append(causes, AdoptedHACause{Class: incidents.CausePermissionMissing, ReasonCode: ErrorCodeConsentMissing})
	}
	return causes
}

// adoptedHAServerSilent reports that nothing current is known about a service
// on this server.
func adoptedHAServerSilent(connStatus, freshness string) bool {
	return freshness != FreshnessFresh || (connStatus != ConnectionConnected && connStatus != ConnectionDegraded)
}

func normalizedServiceHealth(service *controlplane.ServiceRuntime) string {
	if service == nil {
		return "unknown"
	}
	return firstNonEmpty(strings.ToLower(strings.TrimSpace(service.HealthState)), "unknown")
}

// AdoptedHAReportedRecovered reports that the server currently measures the
// service healthy, or running where the container declares no health check, no
// earlier than since. It only says that a functional check is worth running; it
// never proves a recovery.
func AdoptedHAReportedRecovered(server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime, since, now time.Time) bool {
	connStatus, freshness, _ := EvaluateServerFreshness(server, service, now)
	health := normalizedServiceHealth(service)
	recovered := health == string(serviceregistry.HealthHealthy) ||
		(health == string(serviceregistry.HealthUnknown) && service.ObservedState == string(serviceregistry.ObservedRunning))
	return !adoptedHAServerSilent(connStatus, freshness) && recovered &&
		service.ObservedAt != nil && !service.ObservedAt.Before(since)
}
