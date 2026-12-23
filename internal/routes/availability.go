package routes

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/availability"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// serverTransitionWindowReader is the narrow read the availability projection
// needs: one dimension, one window, oldest first.
type serverTransitionWindowReader interface {
	ListServerTransitionsSince(
		ctx context.Context,
		tenantID, dimension string,
		since time.Time,
		limit int,
	) ([]controlplane.ServerStateTransition, error)
}

// ServiceTransitionWindowReader is the service side of the windowed read.
type ServiceTransitionWindowReader interface {
	ListServiceTransitionsSince(
		ctx context.Context,
		tenantID, dimension string,
		since time.Time,
		limit int,
	) ([]controlplane.ServiceStateTransition, error)
}

// AvailabilityRouteConfig wires the read-only availability projection.
type AvailabilityRouteConfig struct {
	Store       controlplane.ServerRuntimeStore
	Transitions serverTransitionWindowReader
	// Services and ServiceTransitions add the per-service report; either one
	// nil leaves `services` empty.
	Services           controlplane.ServiceRuntimeStore
	ServiceTransitions ServiceTransitionWindowReader
	Now                func() time.Time
}

type availabilityHandlers struct {
	store              controlplane.ServerRuntimeStore
	transitions        serverTransitionWindowReader
	services           controlplane.ServiceRuntimeStore
	serviceTransitions ServiceTransitionWindowReader
	now                func() time.Time
}

// availabilityWindows is the closed set of windows the surface offers. It is a
// closed set rather than a free duration because every window is a full table
// scan of the timeline, and an unbounded one is a denial-of-service knob.
var availabilityWindows = map[string]time.Duration{
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
	"90d": 90 * 24 * time.Hour,
}

// RegisterAvailabilityRoutes exposes the derived availability read model.
func RegisterAvailabilityRoutes(r *httpx.Router, cfg AvailabilityRouteConfig) {
	if cfg.Store == nil || cfg.Transitions == nil {
		return
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	h := availabilityHandlers{
		store: cfg.Store, transitions: cfg.Transitions, services: cfg.Services,
		serviceTransitions: cfg.ServiceTransitions, now: cfg.Now,
	}
	r.GET("/api/v1/monitor/availability", h.report)
}

func (h availabilityHandlers) report(e *httpx.Event) error {
	ownerID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "Authentication required")
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.monitor.availability")
	if tenantErr != nil {
		return tenantErr
	}

	windowKey := strings.TrimSpace(e.Request.URL.Query().Get("window"))
	if windowKey == "" {
		windowKey = "30d"
	}
	span, known := availabilityWindows[windowKey]
	if !known {
		return httpx.BadRequest(e, "Window must be one of 24h, 7d, 30d, 90d", nil)
	}
	serverFilter := strings.TrimSpace(e.Request.URL.Query().Get("server_id"))
	serviceFilter := strings.TrimSpace(e.Request.URL.Query().Get("service_id"))

	end := h.now().UTC()
	window := availability.Window{Start: end.Add(-span), End: end}

	servers, err := h.store.ListServerRuntimesByTenant(e.Request.Context(), tenantID, "")
	if err != nil {
		httpx.RecordDependencyFailure(e, "availability.list.servers", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}

	// The projection reads the connection dimension only; asking the store for
	// one dimension keeps the scan proportional to what is actually folded.
	transitions, err := h.transitions.ListServerTransitionsSince(
		e.Request.Context(), tenantID, "connection", window.Start, 0)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Availability history is unavailable", nil)
	}
	byServer := map[string][]controlplane.ServerStateTransition{}
	for _, transition := range transitions {
		byServer[transition.ServerID] = append(byServer[transition.ServerID], transition)
	}

	inputs := make([]availability.Input, 0, len(servers))
	qualifiers := make([]string, 0, len(servers))
	for i := range servers {
		server := servers[i]
		if !serverRuntimeOwnedBy(server, ownerID) && !isInstanceOwner {
			continue
		}
		if serverFilter != "" && server.ID != serverFilter {
			continue
		}
		if serverFilter == "" && controlplane.ServerHiddenFromCurrentInventory(server) {
			continue
		}
		target := serverregistry.NormalizeRuntimeTarget(server.RuntimeTarget)
		inputs = append(inputs, availability.Input{
			ServerID:     server.ID,
			Name:         serverRuntimeDisplayName(server, target),
			EnrolledAt:   server.CreatedAt,
			CurrentState: server.ConnectionState,
			Transitions:  byServer[server.ID],
			Maintenance:  maintenanceIntervals(server),
		})
		qualifiers = append(qualifiers, serverregistry.DisplayQualifier(target.ProviderID, string(target.Offering), server.ID))
	}
	qualifyAvailabilityInputNames(inputs, qualifiers)
	if serverFilter != "" && len(inputs) == 0 {
		return httpx.NotFound(e, "Server not found")
	}

	serviceReports, svcErr := h.serviceReports(e.Request.Context(), tenantID, window, servers, ownerID, isInstanceOwner, serviceFilter, serverFilter)
	if svcErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Availability history is unavailable", nil)
	}
	if serviceFilter != "" && len(serviceReports) == 0 {
		return httpx.NotFound(e, "Service not found")
	}
	report := availability.BuildFleetReport(window, inputs)
	return httpx.Success(e, http.StatusOK, availabilityResponse{
		Window:      windowKey,
		FleetReport: report,
		Services:    serviceReports,
		// The vocabulary is published with the numbers so a reader never has
		// to guess how a state was accounted for.
		Accounting: availabilityAccounting{
			Up:         []string{string(serverregistry.ConnectionConnected), string(serverregistry.ConnectionDegraded)},
			Down:       []string{string(serverregistry.ConnectionStale), string(serverregistry.ConnectionOffline), string(serverregistry.ConnectionRevoked)},
			Unobserved: []string{string(serverregistry.ConnectionPending), string(serverregistry.ConnectionConnecting)},
			// Planned time of an owner-declared maintenance window; outside
			// observed_seconds and down_seconds.
			Maintenance: []string{availability.StateMaintenance},
			ServiceStates: availabilityServiceAccounting{
				Up: []string{"running"}, Down: []string{"stopped", "error"}, Unobserved: []string{"starting", "unknown"},
			},
		},
	})
}

func qualifyAvailabilityInputNames(inputs []availability.Input, qualifiers []string) {
	names := make([]string, len(inputs))
	for i := range inputs {
		names[i] = inputs[i].Name
	}
	for i, name := range qualifyCollidingServerNames(names, qualifiers) {
		inputs[i].Name = name
	}
}

type availabilityServiceAccounting struct {
	Up         []string `json:"up"`
	Down       []string `json:"down"`
	Unobserved []string `json:"unobserved"`
}

type availabilityAccounting struct {
	Up          []string `json:"up"`
	Down        []string `json:"down"`
	Unobserved  []string `json:"unobserved"`
	Maintenance []string `json:"maintenance"`
	// ServiceStates is the vocabulary of the per-service report.
	ServiceStates availabilityServiceAccounting `json:"services"`
}

type availabilityResponse struct {
	Window string `json:"window"`
	availability.FleetReport
	Services   []availability.ServiceReport `json:"services"`
	Accounting availabilityAccounting       `json:"accounting"`
}

func maintenanceIntervals(server controlplane.ServerRuntime) []availability.Interval {
	stored := controlplane.ServerMaintenanceIntervals(server)
	out := make([]availability.Interval, 0, len(stored))
	for _, interval := range stored {
		out = append(out, availability.Interval{Start: interval.Start, End: interval.End})
	}
	return out
}

// serviceReports folds the observed-state transitions of the owner's services
// with the same fold as the servers. The host server's maintenance windows
// count as planned time of its services.
func (h availabilityHandlers) serviceReports(
	ctx context.Context, tenantID string, window availability.Window, servers []controlplane.ServerRuntime,
	ownerID string, isInstanceOwner bool, serviceFilter, serverFilter string,
) ([]availability.ServiceReport, error) {
	reports := []availability.ServiceReport{}
	if h.services == nil || h.serviceTransitions == nil {
		return reports, nil
	}
	hosts := map[string]controlplane.ServerRuntime{}
	for _, server := range servers {
		if (!serverRuntimeOwnedBy(server, ownerID) && !isInstanceOwner) || controlplane.ServerHiddenFromCurrentInventory(server) {
			continue
		}
		if serverFilter != "" && server.ID != serverFilter {
			continue
		}
		hosts[server.ID] = server
	}
	services, err := h.services.ListServiceRuntimes(ctx, tenantID, "", "")
	if err != nil {
		return nil, err
	}
	transitions, err := h.serviceTransitions.ListServiceTransitionsSince(ctx, tenantID, "observed", window.Start, 0)
	if err != nil {
		return nil, err
	}
	byService := map[string][]serverregistry.Transition{}
	for _, transition := range transitions {
		byService[transition.ServiceID] = append(byService[transition.ServiceID], serverregistry.Transition{
			ID: transition.ID, TenantID: transition.TenantID, ServerID: transition.ServiceID,
			Dimension: transition.Dimension, FromState: transition.FromState, ToState: transition.ToState,
			ReasonCode: transition.ReasonCode, Source: transition.Source, ObservedAt: transition.ObservedAt,
			Evidence: transition.Evidence, CreatedAt: transition.CreatedAt,
		})
	}
	for _, service := range services {
		host, ok := hosts[service.ServerID]
		if !ok || (serviceFilter != "" && service.ID != serviceFilter) {
			continue
		}
		reports = append(reports, availability.BuildServiceReport(window, availability.Input{
			ServerID: host.ID, ServiceID: service.ID, Name: service.Name,
			EnrolledAt: service.CreatedAt, CurrentState: service.ObservedState,
			Transitions: byService[service.ID], Maintenance: maintenanceIntervals(host),
		}))
	}
	return reports, nil
}
