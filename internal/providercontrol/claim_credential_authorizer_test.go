package providercontrol

import (
	"testing"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

func TestClassifyExecutionClaimAccess(t *testing.T) {
	tests := []struct {
		name      string
		operation providerexecutor.Operation
		phase     providerexecutor.Phase
		want      ExecutionClaimAccess
		wantErr   bool
	}{
		{"plan", providerexecutor.OperationPlan, providerexecutor.PhaseAccepted, ExecutionClaimReadOnly, false},
		{"observe", providerexecutor.OperationObserve, providerexecutor.PhaseAccepted, ExecutionClaimReadOnly, false},
		{"provision dispatch", providerexecutor.OperationProvision, providerexecutor.PhaseAccepted, ExecutionClaimSideEffecting, false},
		{"provision presence", providerexecutor.OperationProvision, providerexecutor.PhaseResourcesBound, ExecutionClaimReadOnly, false},
		{"reconcile", providerexecutor.OperationReconcile, providerexecutor.PhaseAccepted, ExecutionClaimSideEffecting, false},
		{"decommission delete", providerexecutor.OperationDecommission, providerexecutor.PhaseAccepted, ExecutionClaimSideEffecting, false},
		{"decommission accepted poll", providerexecutor.OperationDecommission, providerexecutor.PhaseDeleteAccepted, ExecutionClaimReadOnly, false},
		{"decommission absence poll", providerexecutor.OperationDecommission, providerexecutor.PhaseAbsencePending, ExecutionClaimReadOnly, false},
		{"unknown provision phase", providerexecutor.OperationProvision, providerexecutor.PhasePresent, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := classifyExecutionClaimAccess(tt.operation, tt.phase)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("classifyExecutionClaimAccess() = %q, %v; want %q, err=%v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
