package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitLifecycleMonitoringReconcile converges the Uptime Kuma of one server
// to the stacked own applications whose owner chose the monitoring
// integration (StackKits monitoring.reconcile). It carries no parameter: the
// node derives every name and URL from its own signed custody. The result is
// projected onto each stacked application's row as its registration.
const StackKitLifecycleMonitoringReconcile = "monitoring_reconcile"

// MonitoringRegistration is the projection of the last reconcile on a stacked
// own application's row.
type MonitoringRegistration struct {
	Registered bool      `json:"registered"`
	Monitoring string    `json:"monitoring"`
	ReasonCode string    `json:"reason_code,omitempty"`
	JobID      string    `json:"job_id"`
	At         time.Time `json:"at"`
}

// ReadMonitoringRegistration returns the projected registration of a row.
func ReadMonitoringRegistration(service *controlplane.ServiceRuntime) (MonitoringRegistration, bool) {
	var out MonitoringRegistration
	if service == nil || service.Metadata[controlplane.ServiceMonitoringRegistrationKey] == nil {
		return out, false
	}
	raw, _ := json.Marshal(service.Metadata[controlplane.ServiceMonitoringRegistrationKey])
	return out, json.Unmarshal(raw, &out) == nil && out.JobID != ""
}

const (
	monitoringAgentField = "agent_id"
	monitoringJobField   = "job_id"
	// monitoringDeploymentField names the kit deployment in the result.
	monitoringDeploymentField = "kit_deployment_id"
	monitoringSchemaField     = "schema_version"
	// monitoringLifecycleResultSchema is the lifecycle result document.
	monitoringLifecycleResultSchema = "homelab.stackkit-lifecycle-result/v1"
	// MonitoringReleaseUnavailable: the pinned StackKits release has no
	// monitoring.reconcile, or none that covers a created application;
	// nothing was registered.
	MonitoringReleaseUnavailable = "monitoring_release_unavailable"
	// MonitoringNotReported: the node did not name an application Homelab
	// holds as opted in; it is not registered.
	MonitoringNotReported = "monitoring_not_reported"
	monitoringReconciled  = "reconciled"
)

func runMonitoringReconcileJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	if cfg.Services == nil {
		return NewConfigError(fmt.Errorf("application aggregate authority is unavailable"))
	}
	base := map[string]interface{}{
		monitoringSchemaField: monitoringLifecycleResultSchema, monitoringDeploymentField: req.StackID, advancedOperationField: req.Operation, monitoringAgentField: req.AgentID,
	}
	catalog, err := release.AdvancedOperations()
	if err == nil {
		err = catalog.Dispatchable(stackkitcommand.MonitoringReconcileCatalogOperation)
	}
	if err != nil {
		base["success"], base["reason_code"] = false, MonitoringReleaseUnavailable
		job.replaceResult(base)
		_ = projectMonitoringRegistration(ctx, cfg, job.ID, req, stackkitcommand.MonitoringReconcileResult{Status: MonitoringReleaseUnavailable, Monitoring: "none"})
		return NewPermanentError(fmt.Errorf("the pinned StackKits release does not dispatch %s: %w", stackkitcommand.MonitoringReconcileCatalogOperation, err))
	}
	command, err := stackKitLifecycleCommand(job.ID, req, release)
	if err != nil {
		return NewPermanentError(err)
	}
	command.TimeoutSeconds = int32(stackKitReadCommandTimeout / time.Second)
	if err = stackkitcommand.ValidateCommand(command); err != nil {
		return NewPermanentError(err)
	}
	job.setStep("stackkit_dispatch")
	q.UpdateProgress(job.ID, 10, "Dispatching "+stackkitcommand.MonitoringReconcileCatalogOperation)
	result, err := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, req.TenantID, req.AgentID, command)
	if err != nil {
		// The reconcile converges to the node's custody: repeating it is safe.
		return NewResourceError(err)
	}
	answer, err := stackkitcommand.ParseMonitoringReconcileResult(command, result)
	if err != nil {
		base["success"], base["reason_code"] = false, "monitoring_result_invalid"
		job.replaceResult(base)
		return NewPermanentError(err)
	}
	base["success"], base["monitoring"] = answer.Status == "reconciled", map[string]any{
		resultStatusField: answer.Status, "monitoring": answer.Monitoring, "applications": answer.Applications,
		"added": answer.Added, "updated": answer.Updated, "removed": answer.Removed,
	}
	if err := projectMonitoringRegistration(ctx, cfg, job.ID, req, answer); err != nil {
		base["registration_projection"] = "monitoring_registration_not_projected"
	}
	job.replaceResult(base)
	q.UpdateProgress(job.ID, 100, "monitoring "+answer.Status)
	return nil
}

// MonitoringRegistrations is what a reconcile answer stores, per row ID: the
// registration of every row that runs exactly a stacked application whose
// owner chose monitoring, and nil (remove) for every other own-application row
// that still carries one. Rows resolve only through ResolveStackedApplications.
func MonitoringRegistrations(rows []controlplane.ServiceRuntime, serverID, nodeRef string, answer stackkitcommand.MonitoringReconcileResult, jobID string, at time.Time) map[string]*MonitoringRegistration {
	apps := ResolveStackedApplications(rows, serverID, nodeRef)
	named := map[string]stackkitcommand.MonitoringApplication{}
	for _, app := range answer.Applications {
		named[app.Name] = app
	}
	out := map[string]*MonitoringRegistration{}
	for i := range rows {
		project := OwnApplicationProject(rows[i])
		if project == "" || rows[i].ServerID != serverID {
			continue
		}
		app, stacked := apps[project]
		if !stacked || !app.Monitoring {
			if rows[i].Metadata[controlplane.ServiceMonitoringRegistrationKey] != nil {
				out[rows[i].ID] = nil
			}
			continue
		}
		registration := &MonitoringRegistration{Monitoring: answer.Monitoring, ReasonCode: answer.Status, JobID: jobID, At: at}
		if reported, ok := named[app.Name]; ok {
			registration.Registered, registration.ReasonCode = reported.Registered, reported.ReasonCode
		} else if answer.Status == monitoringReconciled {
			registration.ReasonCode = MonitoringNotReported
			if app.Created {
				// The reconcile of the pinned release reads adopted
				// applications only and leaves a created one out.
				registration.ReasonCode = MonitoringReleaseUnavailable
			}
		}
		if registration.Registered {
			registration.ReasonCode = ""
		}
		out[rows[i].ID] = registration
	}
	return out
}

func projectMonitoringRegistration(ctx context.Context, cfg StackKitLifecycleConfig, jobID string, req StackKitLifecycleRequest, answer stackkitcommand.MonitoringReconcileResult) error {
	rows, err := cfg.Services.ListServiceRuntimes(ctx, req.TenantID, req.StackID, "")
	if err != nil {
		return err
	}
	var firstErr error
	for serviceID, registration := range MonitoringRegistrations(rows, req.MonitoringServerID, req.MonitoringNodeRef, answer, jobID, time.Now().UTC()) {
		var value any
		if registration != nil {
			value = storedProjection(registration)
		}
		if err := writeServiceProjections(ctx, cfg.Services, req.TenantID, serviceID, map[string]any{controlplane.ServiceMonitoringRegistrationKey: value}, "monitoring_registration", jobID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// writeServiceProjections sets (or, with a nil value, removes) control-plane
// projection keys on a row under its current revision, in one event.
func writeServiceProjections(ctx context.Context, services ownApplicationProjectionStore, tenantID, serviceID string, values map[string]any, reason, jobID string) error {
	head, err := services.ReadServiceEventHead(ctx, tenantID, serviceID)
	if err != nil {
		return err
	}
	metadata := map[string]any{}
	for k, v := range head.Service.Metadata {
		metadata[k] = v
	}
	for key, value := range values {
		if value == nil {
			delete(metadata, key)
		} else {
			metadata[key] = value
		}
	}
	patch := controlplane.ServiceRuntime{ManagementState: head.Service.ManagementState, Metadata: metadata}
	_, err = services.ApplyServiceEvent(ctx, controlplane.ServiceEvent{
		TenantID: tenantID, ServiceID: serviceID, ExpectedRevision: &head.Revision, Authority: controlplane.ServiceEventAuthorityControlPlane,
		Source: "homelab-" + reason, ReasonCode: reason, EnforceIdentityBinding: true,
		Runtime: patch, Evidence: map[string]any{monitoringJobField: jobID},
	})
	return err
}

// storedProjection is a projection in the shape row metadata holds.
func storedProjection(value any) map[string]any {
	encoded, _ := json.Marshal(value)
	var stored map[string]any
	_ = json.Unmarshal(encoded, &stored)
	return stored
}
