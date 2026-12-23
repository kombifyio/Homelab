package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// Monitoring reconcile: `stackkit monitoring reconcile --json` (catalog
// operation monitoring.reconcile). It converges the node's Uptime Kuma to the
// stacked own applications whose owner chose the monitoring integration. The
// command carries no parameter: StackKits derives the applications, their
// URLs and the Kuma endpoint on the node from its signed custody and the
// container engine, so nothing a request names reaches its argv.
const (
	MonitoringReconcileCatalogOperation = "monitoring.reconcile"
	MonitoringReconcileResultVersion    = "stackkit.monitoring-reconcile/v1"
	maxMonitoringApplications           = 256
)

// Monitoring reconcile statuses StackKits reports.
var monitoringReconcileStatuses = []string{
	"reconciled", "monitoring_not_active", "monitoring_auth_required", "monitoring_unreachable", "monitoring_ambiguous", "monitoring_failed",
}

// MonitoringApplication is one opted-in application after a reconcile.
type MonitoringApplication struct {
	Name       string `json:"name"`
	Registered bool   `json:"registered"`
	ReasonCode string `json:"reasonCode,omitempty"`
}

// MonitoringReconcileResult is the data document of a reconcile.
type MonitoringReconcileResult struct {
	APIVersion   string                  `json:"apiVersion"`
	Monitoring   string                  `json:"monitoring"`
	Status       string                  `json:"status"`
	Applications []MonitoringApplication `json:"applications"`
	Added        []string                `json:"added"`
	Updated      []string                `json:"updated"`
	Removed      []string                `json:"removed"`
}

func validateMonitoringReconcileCommand(command *agentpb.StackKitCommand) error {
	if command.OwnerApproved || command.DryRun || len(command.CandidateSpecJson) != 0 || len(command.InventoryJson) != 0 ||
		len(command.AdvancedCapability) != 0 || command.ServiceKey != "" || command.OwnApplicationName != "" || command.RilExecutionProof != nil {
		return fmt.Errorf("StackKit monitoring reconcile takes no parameter")
	}
	return nil
}

// ParseMonitoringReconcileResult reads the data document of a successful
// reconcile and bounds it.
func ParseMonitoringReconcileResult(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (MonitoringReconcileResult, error) {
	var out MonitoringReconcileResult
	if command == nil || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE {
		return out, fmt.Errorf("monitoring reconcile command is required")
	}
	if err := ValidateResult(result, command); err != nil {
		return out, err
	}
	var envelope struct {
		SchemaVersion string          `json:"schemaVersion"`
		Command       string          `json:"command"`
		Status        string          `json:"status"`
		Data          json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil || envelope.SchemaVersion != CommandResultVersion || envelope.Status != commandResultStatusSuccess {
		return out, fmt.Errorf("monitoring reconcile returned no successful %s document", CommandResultVersion)
	}
	if err := json.Unmarshal(envelope.Data, &out); err != nil || out.APIVersion != MonitoringReconcileResultVersion {
		return out, fmt.Errorf("monitoring reconcile returned no %s document", MonitoringReconcileResultVersion)
	}
	return out, out.validate()
}

func (out MonitoringReconcileResult) validate() error {
	if !slices.Contains(monitoringReconcileStatuses, out.Status) || (out.Monitoring != "uptime-kuma" && out.Monitoring != "none") || len(out.Applications) > maxMonitoringApplications {
		return fmt.Errorf("monitoring reconcile result is out of contract")
	}
	for _, app := range out.Applications {
		if !ValidOwnApplicationName(app.Name) || (app.ReasonCode != "" && !slices.Contains(monitoringReconcileStatuses, app.ReasonCode)) {
			return fmt.Errorf("monitoring reconcile result names an invalid application")
		}
	}
	return nil
}
