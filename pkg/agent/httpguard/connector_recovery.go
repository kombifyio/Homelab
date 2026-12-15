package httpguard

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

func connectorObservation(c *agentpb.StackKitCommand) bool {
	return c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY && c.DryRun
}

// The signed command is the recovery authority. Never rebuild a privileged
// probe from the daemon's local journal. The journal only has to remember the
// server of a signed change alongside its existing tenant, worker and digest.
func (d *durableOps) connectorServer(binding guardbinding.Binding, cmd *agentpb.StackKitCommand) string {
	if !stackkitcommand.IsApplicationConnectorOperation(cmd.Operation) || binding.ContractVersion != guardbinding.ContractVersion ||
		binding.ServerID == "" || binding.ServerID != d.c.cfg.ServerID || binding.WorkerGeneration != binding.CurrentGeneration ||
		len(d.c.cfg.BindingSigningKeys) == 0 || binding.Signature == "" {
		return ""
	}
	// bindingFor has already checked the signature with these pinned keys.
	return binding.ServerID
}

// A fresh command ID separates an observation from the mutation whose response
// was lost. Reconstruct the original wire payload and compare its entire signed
// digest, including the release, operation, placement, request and plan.
func (d *durableOps) connectorPredecessor(ctx context.Context, store *journal.Store, read *agentpb.StackKitCommand) (string, *guardbinding.Denial) {
	if !connectorObservation(read) {
		return "", nil
	}
	admission, ok := guardbinding.AdmissionFrom(ctx)
	server := d.connectorServer(admission.Binding, read)
	if !ok || server == "" || read.OwnerApproved || stackkitcommand.ValidateCommand(read) != nil {
		return "", guardbinding.Denyf(guardbinding.CodeBindingMismatch, "connector recovery requires a signed observation for this server")
	}
	pending := unsettledMutations(store, read.CommandId)
	if len(pending) == 0 {
		// The original may already have a durable terminal result whose delivery failed.
		return "", nil
	}
	fail := func() (string, *guardbinding.Denial) {
		return "", guardbinding.Denyf(guardbinding.CodeResourceFenced, "connector observation does not match the unresolved change")
	}
	if len(pending) != 1 {
		return fail()
	}
	prior := pending[0]
	previous := prior.Intent
	var hint ReconcileHint
	if prior.State != journal.StateOutcomeUnknown || !d.c.ownsBinding(previous) || previous.ContractVersion != guardbinding.ContractVersion ||
		json.Unmarshal(previous.Hint, &hint) != nil || hint.ConnectorServerID != server {
		return fail()
	}
	nonce, found := strings.CutPrefix(read.CommandId, previous.CommandID+"-read-")
	stamp, err := strconv.ParseInt(nonce, 10, 64)
	if !found || err != nil || stamp <= 0 || strconv.FormatInt(stamp, 10) != nonce {
		return fail()
	}
	original := proto.Clone(read).(*agentpb.StackKitCommand)
	original.CommandId = previous.CommandID
	original.DryRun = false
	switch previous.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR.String():
		if original.ApplicationOperationId != previous.CommandID {
			return fail()
		}
		original.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR
		original.OwnerApproved = true
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY.String():
		if original.ApplicationOperationId == previous.CommandID {
			return fail()
		}
	default:
		return fail()
	}
	if digest, err := guardbinding.DigestOf(original); err != nil || digest != previous.PayloadDigest {
		return fail()
	}
	if err := d.excludeExecutor(prior); err != nil {
		return "", guardbinding.Denyf(guardbinding.CodeResourceFenced, "%v", err)
	}
	return previous.CommandID, nil
}

// Preserve the revision chain of the original command before its observation
// can be acknowledged. Observation proves current custody, never that a
// maintenance run finished a renewal or repaired the consumer handover.
func (d *durableOps) settleConnector(store *journal.Store, id string, read *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if id == "" {
		return nil
	}
	previous, ok := store.Entry(id)
	last, hasResult := previous.Latest()
	if !ok || previous.State != journal.StateOutcomeUnknown || !hasResult || !last.Open() {
		return nil
	}
	var outcome ReconcileOutcome
	if result.Success {
		// ValidateResult checks the pinned CLI attestation, the initial
		// receipt, the deployment and current issuer. A stale success must
		// not reach the job while the earlier command is still fenced.
		if err := stackkitcommand.ValidateResult(result, read); err != nil {
			return errors.New("invalid connector recovery evidence")
		}
		when := time.Unix(result.FinishedAtUnix, 0)
		now := d.opts.Now()
		if when.Before(previous.DispatchedAt.Truncate(time.Second)) || when.After(now.Add(time.Minute)) || now.Sub(when) > runtimehealth.FreshHeartbeatWindow {
			return errors.New("stale connector recovery evidence")
		}
		outcome = ReconcileOutcome{Resolution: guardbinding.ResolutionObservedConverged, Reason: "connector_current_read_verified_original_operation"}
	} else if previous.Intent.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR.String() && stackkitcommand.ConnectorRefusedBeforeChange(read, result) {
		outcome = ReconcileOutcome{Resolution: guardbinding.ResolutionNotApplied, Reason: "home_assistant_connector_not_started"}
	} else {
		return nil
	}
	return d.recordResolution(store, id, last, outcome)
}
