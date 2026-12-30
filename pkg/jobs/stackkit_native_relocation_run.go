package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func runNativeWorkloadRelocation(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req WorkloadRelocationRequest, release stackkitrelease.Release) error {
	req.TransferID = job.ID
	m := &nativeRelocation{cfg: cfg, job: job, q: q, req: req, release: release, clock: systemUnwindClock{}}
	m.outcome = map[string]interface{}{
		"engine": RelocationEngineNative, "use_case": req.UseCase, "workloads": req.Workloads,
		"source_stack_id": req.Source.StackID, "destination_stack_id": req.Destination.StackID,
		"source_agent_id": req.Source.AgentID, "destination_agent_id": req.Destination.AgentID,
		"release_version": release.Receipt().Version, "release_archive_sha256": release.Receipt().ArchiveSHA256,
	}
	m.summary = map[string]interface{}{
		"schema_version": "homelab.workload-relocation-result/v1", WorkloadRelocationResultField: m.outcome,
		"relocation_request_sha256": job.Snapshot().Result["relocation_request_sha256"],
	}
	// A native move needs a sender that fences its commands to this execution
	// and keeps durable command records for the unwind (section 5.3); a
	// channel without them is refused before anything is sent.
	if !NativeMoveCommandChannelSupported(cfg.Sender) {
		m.outcome["reason_code"], m.outcome["state"] = NativeMoveCommandChannelReasonCode, RelocationStatePreflightFailed
		return m.finish(ErrNativeMoveCommandChannelUnfenced, true)
	}
	// Every send of the move, epoch 0's included, detaches the job the
	// moment the Hub reports the fence.
	cfg.Sender = newExecutionLossSender(cfg.Sender, job, q)
	m.cfg = cfg
	// The pinned release must list the configuration projection and this
	// installation must issue the receive grant; otherwise nothing is dispatched.
	operation := TransferConfigurationOperation
	catalog, err := release.AdvancedOperations()
	if err == nil {
		if err = catalog.Dispatchable(TransferConfigurationOperation); err == nil {
			operation = wire.OperationApplicationTransferReceive
			err = catalog.Dispatchable(operation)
		}
	}
	if err != nil {
		m.outcome["reason_code"], m.outcome["state"] = "stackkits_release_too_old", "preflight_failed"
		return m.finish(&AdvancedOperationUnavailableError{Operation: operation, Err: err}, true)
	}
	if err := m.prepareModernRelocation(catalog); err != nil {
		m.outcome["reason_code"], m.outcome["state"] = "stackkits_release_too_old", "preflight_failed"
		return m.finish(err, true)
	}
	receive, ok := cfg.AdvancedIssuer.(TransferReceiveIssuer)
	if !ok || cfg.AdvancedIssuer == nil {
		m.outcome["reason_code"], m.outcome["state"] = "advanced_prerequisite_missing", "preflight_failed"
		return m.finish(&AdvancedPrerequisiteError{Prerequisite: "the application-transfer.receive issuer", Err: advancedissuer.ErrUnavailable}, true)
	}
	m.receive = receive

	directTransferOK := IsDirectlyRoutablePublicIP(req.SourceAddress) && IsDirectlyRoutablePublicIP(req.DestinationAddress)
	relayTransferOK := cfg.TransferRelay != nil && strings.TrimSpace(cfg.TransferRelay.BaseURL()) != ""
	if !directTransferOK && !relayTransferOK {
		m.outcome["reason_code"], m.outcome["state"] = "transfer_transport_unavailable", "preflight_failed"
		return m.finish(fmt.Errorf("neither direct node-to-node public IP reachability nor the encrypted transfer relay is available"), true)
	}
	// A presigned relay needs Guards that pass no bearer token: the first
	// step on each node carries the marker, so the dispatch refuses an older
	// Guard before anything changes.
	presignedRelay := !directTransferOK && cfg.TransferRelay.Presigned()
	transport := relocationTransportInProcess
	switch {
	case directTransferOK:
		transport = relocationTransportDirect
	case presignedRelay:
		transport = relocationTransportPresigned
	}
	// Invariant B (section 6): every command of this move is enqueued only
	// while this job holds its execution.
	ctx = agentcontrol.WithExecutionFence(ctx, agentcontrol.ExecutionFence{TenantID: req.TenantID, JobID: job.ID, OwnerID: controlplane.ProcessExecutionOwnerID()})

	// 1. The source projects its selected applications' portable public
	// configuration: public settings and effective module profiles only. Secret
	// material moves solely inside the existing sealed archive custody.
	job.setStep("stackkit_transfer_configuration")
	q.UpdateProgress(job.ID, 5, "Reading the settings of the applications to move")
	exported, err := m.dispatch(ctx, "configuration", req.Source, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepConfiguration, UseCase: req.UseCase, Workloads: req.Workloads, PresignedRelay: presignedRelay}, nil)
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}
	configuration, err := stackkitcommand.DecodeApplicationTransferConfiguration(exported)
	if err == nil && len(req.Workloads) != 0 && !sameWorkloads(configuration.Workloads, req.Workloads) {
		err = fmt.Errorf("the source portable configuration names other applications than the selection")
	}
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}
	m.outcome["portable_configuration_digest"], m.outcome["configured_workloads"] = configuration.PortableConfigurationDigest, configuration.Workloads
	if err := m.checkpoint(ctx); err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}

	// 2. The destination authors the receiving candidate from that
	// configuration (nothing changes). Inside one Modern Homelab Home authors
	// the same StackSpec with the new placement instead.
	job.setStep("stackkit_transfer_candidate")
	q.UpdateProgress(job.ID, 10, "Preparing the destination server for the move")
	author := m.authorReceiving
	if m.modern != nil {
		author = m.authorRelocation
	}
	candidate, added, err := author(ctx, configuration, exported, presignedRelay)
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(err, false)
	}
	m.outcome["received_workloads"] = added

	// 3. The destination persists and generates the candidate under its admit
	// grant and issues the signed destination admission.
	docs := transferDocuments{operation: job.ID, portableConfiguration: configuration.Configuration, portableConfigurationDigest: configuration.PortableConfigurationDigest}
	job.setStep("stackkit_transfer_admit")
	var missing *AdvancedPrerequisiteError
	docs.admission, err = m.admitDestination(ctx, candidate, configuration.PortableConfigurationDigest)
	if errors.As(err, &missing) {
		m.outcome["state"], m.outcome["reason_code"] = "preflight_failed", "advanced_prerequisite_missing"
		return m.finish(err, true)
	}
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, "")), false)
	}
	var admission struct {
		APIVersion  string `json:"apiVersion"`
		Destination struct {
			OwnerRef                    string `json:"ownerRef"`
			SigningFingerprint          string `json:"signingFingerprint"`
			StackID                     string `json:"stackId"`
			NodeRef                     string `json:"nodeRef"`
			PlanHash                    string `json:"planHash"`
			Nonce                       string `json:"nonce"`
			PortableConfigurationDigest string `json:"portableConfigurationDigest"`
		} `json:"destination"`
	}
	if json.Unmarshal(docs.admission, &admission) != nil || admission.APIVersion != "stackkit.application-transfer-destination/v1" ||
		admission.Destination.OwnerRef != req.Destination.OwnerRef || admission.Destination.StackID != req.Destination.StackKitInstanceID ||
		admission.Destination.NodeRef != req.Destination.NodeRef || admission.Destination.PortableConfigurationDigest != configuration.PortableConfigurationDigest {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(fmt.Errorf("the destination admission differs from the admitted destination custody"), m.withdraw(ctx, admission.Destination.Nonce)), false)
	}
	docs.plan, docs.nonce, docs.destFP = admission.Destination.PlanHash, admission.Destination.Nonce, admission.Destination.SigningFingerprint
	m.outcome["destination_plan_hash"], m.outcome["admission_nonce"], m.outcome["destination_fingerprint"] = docs.plan, docs.nonce, docs.destFP
	if err := m.checkpoint(ctx); err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
	}

	// 3. The source exports the selection to the admitted destination and
	// holds it (migrate): from here on the source stays stopped with its data
	// retained until the destination outcome is verified.
	sourcePlan, err := planStackKitLifecycleApply(ctx, cfg.Sender, job.ID+"-source", req.step(req.Source, StackKitLifecyclePlan), release)
	if err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
	}
	// A presigned relay slot is minted while the source still runs: a relay
	// that cannot carry the move refuses here, never after the stop.
	var slot TransferRelaySlot
	if presignedRelay {
		if err = ctx.Err(); err != nil {
			m.outcome["state"] = "preflight_failed"
			return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
		}
		slot, err = cfg.TransferRelay.AllocateSlot(job.ID, "", RelaySlotTTL, 0)
		if err == nil && (!slot.Presigned || slot.MaxBytes <= 0 || slot.UploadURL == "" || slot.DownloadURL == "") {
			err = fmt.Errorf("the relay answered an incomplete slot")
		}
		if err != nil {
			m.outcome["state"], m.outcome["reason_code"] = "preflight_failed", "transfer_relay_unavailable"
			return m.finish(errors.Join(fmt.Errorf("the encrypted transfer relay cannot take this move; nothing was stopped: %w", err), m.withdraw(ctx, docs.nonce)), false)
		}
		defer m.releaseSlot(slot)
		m.outcome["relay_max_bytes"], m.outcome["relay_slot_id"] = slot.MaxBytes, slot.SlotID
	}
	job.setStep("stackkit_transfer_export")
	q.UpdateProgress(job.ID, 30, "Stopping and exporting the applications on the source server")
	export := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepExport, UseCase: req.UseCase, Workloads: req.Workloads, OperationID: docs.operation,
		DestinationAdmission: docs.admission, DestinationOwner: req.Destination.OwnerRef, DestinationFingerprint: docs.destFP, ExpectedPlanHash: sourcePlan}
	m.outcome["state"], m.outcome["unwind_protocol"] = "exporting", 1
	if err := m.checkpoint(ctx); err != nil {
		m.outcome["state"] = "preflight_failed"
		return m.finish(errors.Join(err, m.withdraw(ctx, docs.nonce)), false)
	}
	docs.receipt, err = m.dispatch(ctx, "export", req.Source, export, nil)
	if err != nil {
		// An export may have held the source before it failed. The source
		// keeps its data; its existing journal answers a later readback.
		m.outcome["state"], m.outcome["source_retained"] = "source_verification_required", true
		return m.finish(errors.Join(fmt.Errorf("the source export did not complete; the source keeps its data: %w", err), m.withdraw(ctx, docs.nonce)), false)
	}
	if err := docs.readReceipt(req.Source.OwnerRef); err != nil {
		m.outcome["state"], m.outcome["source_retained"] = "source_verification_required", true
		return m.finish(err, false)
	}
	// The receipt is durable before anything else is sent (section 5.1):
	// from here on a failure is unwound from the move row.
	m.outcome["transfer_id"], m.outcome["archive_sha256"], m.outcome["state"] = docs.transferID, docs.archive, "transferring"
	m.outcome["source_receipt"] = string(docs.receipt)
	m.outcome["source_retained"], m.outcome["source_state"] = true, "held"
	m.outcome["transferring_at"], m.outcome["transport"] = m.clock.Now().UTC().Format(time.RFC3339), transport
	if err := m.checkpoint(ctx); err != nil {
		return m.transferringCommitFailed(err)
	}
	// The destination must receive exactly the applications the source
	// exported; otherwise the move stops before any data leaves the source.
	if !sameWorkloads(added, docs.workloads) {
		return m.finish(m.unwindInRun(ctx, fmt.Errorf("the destination adds other applications than the source exported")), false)
	}

	// 4. Transfer ciphertext: use direct TCP:8124 when both nodes have directly
	// routable public IPs; otherwise use the single-use HTTPS ciphertext relay.
	job.setStep("stackkit_transfer_copy")
	q.UpdateProgress(job.ID, 45, "Copying the encrypted data to the destination server")
	if !directTransferOK {
		m.outcome["transfer_transport"] = "relay"
		if !presignedRelay {
			var slotErr error
			slot, slotErr = cfg.TransferRelay.AllocateSlot(job.ID, docs.archive, 30*time.Minute, 0)
			if slotErr != nil {
				return m.finish(m.unwindInRun(ctx, fmt.Errorf("allocate encrypted transfer relay slot: %w", slotErr)), false)
			}
			defer m.releaseSlot(slot)
		}
	}
	if err = m.copyPhase(ctx, docs, directTransferOK, slot); err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}

	// 5. The destination adopts the transferred credentials before its first
	// Apply, applies its admitted plan, then imports and reads back the data.
	job.setStep("stackkit_transfer_prepare")
	q.UpdateProgress(job.ID, 60, "Preparing the applications on the destination server")
	received := m.receivedRequest(docs)
	capability, err := m.receiveGrant(ctx, "prepare", candidate.SpecHash)
	if err == nil {
		received.Step = stackkitcommand.TransferStepPrepare
		_, err = m.dispatch(ctx, "prepare", req.Destination, received, capability)
	}
	if err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	job.setStep("stackkit_transfer_apply")
	q.UpdateProgress(job.ID, 70, "Starting the applications on the destination server")
	if err = m.applyNode(ctx, unwindSideDestination, req.Destination, docs.plan); err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	job.setStep("stackkit_transfer_import")
	q.UpdateProgress(job.ID, 80, "Moving the data into the destination applications")
	if capability, err = m.receiveGrant(ctx, "import", candidate.SpecHash); err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	// The import is never repeated. Its dispatch is durable first, so an
	// unwind that finds the destination's journal open knows the import may
	// hold it (section 7.3).
	m.outcome["import_dispatched"] = true
	if err = m.checkpoint(ctx); err != nil {
		delete(m.outcome, "import_dispatched")
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	received.Step = stackkitcommand.TransferStepImport
	docs.outcome, err = m.dispatch(ctx, "import", req.Destination, received, capability)
	if err != nil {
		// Unanswered or refused, the import may have committed: the abort is
		// the safe probe and refuses a committed destination.
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	readback, err := docs.verifyOutcome("activated")
	if err != nil {
		return m.finish(m.unwindInRun(ctx, err), false)
	}
	m.outcome["destination_readback"] = readback
	m.outcome["destination_outcome"] = string(docs.outcome)
	m.outcome["state"] = "destination_verified"
	if err := m.checkpoint(ctx); err != nil {
		return m.finish(err, false)
	}

	// Inside one Modern Homelab the saved setup follows the application now:
	// it runs on the destination whatever the source still has to do.
	recordErr := m.recordPlacement(ctx)

	// 6. Only now is the source retired: its selection leaves the desired
	// intent, it stays stopped and its data is retained.
	job.setStep("stackkit_transfer_finish")
	q.UpdateProgress(job.ID, 90, "Retiring the applications on the source server; their data is kept")
	finished, err := m.retireSource(ctx, docs)
	if err != nil {
		m.outcome["state"] = "moved_source_retirement_pending"
		return m.finish(errors.Join(fmt.Errorf("the applications run on the destination; the source stays stopped with its data until it is retired: %w", err), recordErr), false)
	}
	var source struct {
		SourceState string `json:"sourceState"`
	}
	_ = json.Unmarshal(finished, &source)
	m.outcome["state"], m.outcome["source_state"] = "moved", source.SourceState
	if err := m.settlePlacement(ctx, recordErr); err != nil {
		return m.finish(err, false)
	}
	q.UpdateProgress(job.ID, 100, "The applications run on the destination server")
	return m.finish(nil, false)
}
