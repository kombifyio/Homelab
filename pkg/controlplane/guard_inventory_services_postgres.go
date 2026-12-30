package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

func prepareGuardInventoryServicesTx(
	ctx context.Context,
	tx *sql.Tx,
	current *ServerRuntime,
	command GuardInventoryProjection,
) (guardInventoryRetainedServices, error) {
	if guardInventoryProjectionFenced(*current, command.Event) || command.Event.Runtime.StackID == "" {
		return guardInventoryRetainedServices{}, nil
	}
	if err := deleteGuardTransientServicesTx(ctx, tx, command); err != nil {
		return guardInventoryRetainedServices{}, err
	}
	return listGuardInventoryRetainedServicesTx(ctx, tx, command)
}

// guardInventoryWrite binds the node and service writes to the accepted server
// revision and the single database timestamp read before the server lock.
type guardInventoryWrite struct {
	tenantID          string
	databaseNow       time.Time
	serverEvent       *ServerEventResult
	projection        GuardInventoryProjection
	committedServices []*ServiceRuntime
	// newlyStopped are the adopted applications this write found stopped
	// against their stored intent.
	newlyStopped map[string]bool
}

func (w *guardInventoryWrite) applyTx(
	ctx context.Context, tx *sql.Tx,
	retainedServices guardInventoryRetainedServices,
	projector ServerEventProjector, observer GuardFailureProjector,
) error {
	reconciled := guardInventoryDiscoveryCanReconcile(w.projection)
	if err := upsertGuardInventoryNodeTx(ctx, tx, w.projection.Node); err != nil {
		return err
	}
	if len(w.projection.Services) > 0 {
		if err := w.applyServicesTx(ctx, tx, projector, reconciled); err != nil {
			return err
		}
	}
	if w.projection.Event.Runtime.StackID == "" {
		return nil
	}
	if err := w.reconcileServicesTx(ctx, tx, retainedServices, reconciled); err != nil {
		return err
	}
	if observer == nil {
		return nil
	}
	if err := w.observeAdoptedFailuresTx(ctx, tx, observer); err != nil {
		return err
	}
	if !w.serverEvent.InventoryRefreshed {
		return w.observeFailuresTx(ctx, tx, observer)
	}
	return nil
}

func guardInventoryServiceHeadIDs(services []GuardInventoryServiceProjection) []string {
	serviceIDs := make([]string, 0, len(services))
	seenIDs := make(map[string]struct{}, len(services))
	for _, service := range services {
		id := strings.TrimSpace(service.Legacy.ID)
		if _, ok := seenIDs[id]; !ok {
			seenIDs[id] = struct{}{}
			serviceIDs = append(serviceIDs, id)
		}
	}
	return serviceIDs
}

func (w *guardInventoryWrite) applyServicesTx(ctx context.Context, tx *sql.Tx, projector ServerEventProjector, reconciled bool) error {
	serviceIDs := guardInventoryServiceHeadIDs(w.projection.Services)
	prefetchedHeads, loadErr := loadServiceAggregateHeadsForUpdateTx(ctx, tx, w.tenantID, serviceIDs)
	if loadErr != nil {
		return loadErr
	}
	observedNow := w.databaseNow.UTC()
	for _, service := range w.projection.Services {
		service.Runtime.Metadata[guardInventoryObservedKey] = true
		// Provenance is per row: normalizeGuardInventoryServiceProjection has
		// already resolved and validated it, defaulting to the batch source.
		event := guardInventoryServiceEvent(service, service.Runtime.Source)
		if reconciled {
			event.Evidence = guardComposeEvidence(w.projection, service.Runtime)
		}
		event.FreshnessOnlyUnchanged = true
		id := strings.TrimSpace(event.ServiceID)
		if err := w.measureStoppedApplicationTx(ctx, tx, prefetchedHeads[id], &event); err != nil {
			return err
		}
		applied, nextHead, upsertErr := applyServiceEventWithHeadTx(ctx, tx, prefetchedHeads[id], event, observedNow)
		if upsertErr != nil {
			return upsertErr
		}
		if observer, ok := projector.(GuardServiceHealthProjector); ok && applied.Applied && len(applied.Transitions) > 0 &&
			serviceregistry.RetainedWorkflowState(nextHead.MigrationStatus, nextHead.Status) == "" {
			if err := projectGuardServiceHealthTx(ctx, tx, observer, w.serverEvent.Server, applied, observedNow); err != nil {
				return err
			}
		}
		prefetchedHeads[id] = nextHead
		if nextHead != nil {
			rt := nextHead.Runtime
			w.committedServices = append(w.committedServices, &rt)
		}
	}
	return nil
}

// measureStoppedApplicationTx turns a stopped sample of an adopted application
// that is meant to run into an unhealthy one. Guard cannot: it knows neither the
// adoption nor the stored intent. While a governed action or maintenance changes
// the server, a stop is expected and its intent is only stored afterwards, so
// the sample proves nothing yet.
func (w *guardInventoryWrite) measureStoppedApplicationTx(ctx context.Context, tx *sql.Tx, head *serviceAggregateHead, event *ServiceEvent) error {
	if !stoppedAgainstIntent(head, event.Runtime) {
		return nil
	}
	if head.Runtime.HealthState != string(serviceregistry.HealthUnhealthy) {
		var changing bool
		if err := tx.QueryRowContext(ctx, serverChangeInProgressSQL,
			w.tenantID, w.projection.Event.ServerID, w.projection.Event.SourceID, head.Runtime.StackID).Scan(&changing); err != nil {
			return fmt.Errorf("controlplane: read changes in progress for a stopped application: %w", err)
		}
		if changing {
			return nil
		}
		if w.newlyStopped == nil {
			w.newlyStopped = map[string]bool{}
		}
		w.newlyStopped[head.Runtime.ID] = true
	}
	event.Runtime.HealthState = string(serviceregistry.HealthUnhealthy)
	return nil
}

func stoppedAgainstIntent(head *serviceAggregateHead, sample ServiceRuntime) bool {
	return head != nil && head.Exists && head.Runtime.Metadata["application_adoption"] != nil &&
		head.Runtime.ManagementState == string(serviceregistry.ManagementManaged) &&
		head.Runtime.DesiredState == string(serviceregistry.DesiredRunning) &&
		serviceregistry.RetainedWorkflowState(head.MigrationStatus, head.Status) == "" &&
		sameServiceContainer(head.Runtime, sample) &&
		serviceregistry.CanonicalObservedState(sample.ObservedState) == serviceregistry.ObservedStopped
}

// The age limit keeps a card that never finished from hiding a failure for good.
const serverChangeInProgressSQL = `
	SELECT EXISTS (
		SELECT 1 FROM ril_action_cards card
		WHERE card.tenant_id = $1 AND card.server_id = $2 AND card.status IN ('executing', 'verifying')
			AND card.action_template_json#>>'{primitive,id}' <> 'verify-stackkit-state'
			AND card.execution_started_at > clock_timestamp() - interval '15 minutes'
	) OR EXISTS (
		SELECT 1 FROM server_maintenance_jobs m
		WHERE m.tenant_id = $1 AND m.state IN ` + serverMaintenanceActiveStates + `
			AND m.action <> 'os_update_plan' AND (m.deadline_at IS NULL OR m.deadline_at > clock_timestamp())
			AND (m.server_id = $2 OR m.agent_id = $3 OR m.stack_id = $4)
	)`

func (w *guardInventoryWrite) reconcileServicesTx(ctx context.Context, tx *sql.Tx, retainedServices guardInventoryRetainedServices, reconciled bool) error {
	projection := w.projection
	managedServiceIDs := guardInventoryServiceIDsBySource(projection, projection.ServiceSource)
	if projection.ManifestObserved {
		// Absence of service evidence is not evidence of absence: a manifest
		// that exists but reports no services (e.g. written by a failed or
		// partial apply) must not delete observed history. Only a manifest
		// with at least one observed service may prune stale rows.
		if len(managedServiceIDs) > 0 {
			if err := pruneGuardInventoryServicesTx(
				ctx, tx, w.tenantID, projection.Event.Runtime.StackID,
				projection.Event.ServerID, projection.ServiceSource, managedServiceIDs,
				w.serverEvent.Inventory.Revision,
			); err != nil {
				return err
			}
		} else if err := markGuardInventoryServicesUnavailableTx(
			ctx, tx, w.tenantID, projection.Event.Runtime.StackID,
			projection.Event.ServerID, projection.ServiceSource,
			w.serverEvent.Inventory.Revision,
		); err != nil {
			return err
		}
	}
	if err := stampGuardInventoryServicesRevisionTx(
		ctx, tx, w.tenantID, projection.Event.Runtime.StackID,
		projection.Event.ServerID, serviceSourceObserved, retainedServices.UnverifiedIDs,
		w.serverEvent.Inventory.Revision, false,
	); err != nil {
		return err
	}
	if len(retainedServices.DiscoveredIDs) > 0 {
		if reconciled {
			if err := markGuardDiscoveredServicesAbsentTx(
				ctx, tx, projection, retainedServices.discoveredPresentIDs(),
				w.serverEvent.Inventory.Revision, w.databaseNow.UTC(),
			); err != nil {
				return err
			}
		}
		if err := stampGuardInventoryServicesRevisionTx(
			ctx, tx, w.tenantID, projection.Event.Runtime.StackID,
			projection.Event.ServerID, serviceSourceObserved, retainedServices.DiscoveredIDs,
			w.serverEvent.Inventory.Revision, reconciled,
		); err != nil {
			return err
		}
	}
	return nil
}

// AdoptedHAFailureProjector observes unhealthy adopted Home Assistant services
// inside the Guard inventory projection transaction without altering native
// StackKits managed failure projection.
type AdoptedHAFailureProjector interface {
	ProjectAdoptedHAFailure(ctx context.Context, tx *sql.Tx, server *ServerRuntime, service *ServiceRuntime, observedAt time.Time) error
}

// observeAdoptedFailuresTx skips a refresh of an unchanged inventory, except for
// an application whose stop only became a failure with this write.
func (w *guardInventoryWrite) observeAdoptedFailuresTx(ctx context.Context, tx *sql.Tx, observer GuardFailureProjector) error {
	adoptedObserver, ok := observer.(AdoptedHAFailureProjector)
	if !ok {
		return nil
	}
	for _, committed := range w.committedServices {
		if committed == nil || committed.HealthState != string(serviceregistry.HealthUnhealthy) ||
			committed.ManagementState != "managed" || committed.Metadata["application_adoption"] == nil ||
			(w.serverEvent.InventoryRefreshed && !w.newlyStopped[committed.ID]) {
			continue
		}
		if err := adoptedObserver.ProjectAdoptedHAFailure(ctx, tx, w.serverEvent.Server, committed, w.databaseNow.UTC()); err != nil {
			return err
		}
	}
	return nil
}

func (w *guardInventoryWrite) observeFailuresTx(ctx context.Context, tx *sql.Tx, observer GuardFailureProjector) error {
	for i := range w.projection.Services {
		service := &w.projection.Services[i].Runtime
		if service.Source != serviceregistry.SourceStackKitsInventory || service.HealthState != string(serviceregistry.HealthUnhealthy) {
			continue
		}
		// All services in this inventory share the Guard event time.
		// Report excessive skew once without logging service or owner data.
		if lead := w.projection.Event.ObservedAt.Sub(w.databaseNow); lead > maxMeasurementLead {
			slog.WarnContext(ctx, "managed_recovery_clock_ahead", "lead_ms", lead.Milliseconds(), "limit_ms", maxMeasurementLead.Milliseconds())
			break
		}
		if err := observeManagedFailureTx(ctx, tx, observer, w.serverEvent.Server, service); err != nil {
			return err
		}
	}
	return nil
}

// guardInventoryServiceEvent binds the legacy compatibility row and the
// measured runtime row of one Guard service observation into a single
// authority-labeled command against the shared physical row.
func guardInventoryServiceEvent(
	projection GuardInventoryServiceProjection,
	serviceSource string,
) ServiceEvent {
	legacy, runtime := projection.Legacy, projection.Runtime
	patch := *cloneServiceRuntime(runtime)
	patch.InstanceID = firstNonEmpty(runtime.InstanceID, legacy.InstanceID)
	patch.Name = firstNonEmpty(runtime.Name, legacy.Name, runtime.ServiceKey)
	patch.Source = serviceSource
	patch.Metadata = mergeMaps(legacy.Metadata, runtime.Metadata)
	if patch.Capabilities == nil {
		patch.Capabilities = []string{}
	}
	if patch.Access == nil {
		patch.Access = map[string]any{}
	}
	accessURL, _ := runtime.Access["url"].(string)
	observedAt := time.Time{}
	if runtime.ObservedAt != nil {
		observedAt = runtime.ObservedAt.UTC()
	}
	return ServiceEvent{
		TenantID:               legacy.TenantID,
		ServiceID:              legacy.ID,
		Authority:              ServiceEventAuthorityGuard,
		Source:                 serviceSource,
		ObservedAt:             observedAt,
		Runtime:                patch,
		NodeID:                 legacy.NodeID,
		URL:                    firstNonEmpty(strings.TrimSpace(accessURL), legacy.URL),
		MigrationStatus:        legacy.MigrationStatus,
		EnforceIdentityBinding: true,
	}
}
