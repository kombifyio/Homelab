package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

const connectorGuidanceField = "user_guidance"

// A connector job retains its original request for authorization and projection.
// Only the effective command can switch to a read after a lost reply.
type applicationConnectorRun struct {
	cfg        StackKitLifecycleConfig
	job        *Job
	req        StackKitLifecycleRequest
	release    stackkitrelease.Release
	catalog    stackkitrelease.AdvancedOperationsCatalog
	retained   map[string]any
	syncer     ExecutionSnapshotSyncFunc
	recovering bool
	refresh    bool
	dispatched bool

	effective    StackKitLifecycleRequest
	id, planHash string
	result       agentpb.StackKitResult
}

func runApplicationConnectorJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	ctx = contextWithJobAuthorization(ctx, job)
	retained := job.Snapshot().Result
	if retained == nil {
		retained = map[string]interface{}{}
	}
	recovering := connectorNeedsObservation(req, retained)
	run := applicationConnectorRun{
		cfg: cfg, job: job, req: req, release: release, retained: retained, recovering: recovering,
	}
	if err := run.qualify(ctx); err != nil {
		return err
	}
	head, err := connectorHead(ctx, cfg, req)
	if err != nil {
		if run.dispatched {
			return run.unconfirmed(ctx, err)
		}
		return NewPermanentError(err)
	}

	run.syncer = q.executionSnapshotSyncer()
	if run.syncer == nil {
		return NewConfigError(fmt.Errorf("durable connector intent persistence unavailable"))
	}
	projection, _ := head.Service.Metadata["application_connector"].(map[string]any)
	if req.Connector.OriginalOperationID != "" && projection["verification_job_id"] == req.DurableJobID && retained["connector_result_proof"] != nil {
		retained["connector_outcome_unresolved"] = false
		if err := run.persist(ctx); err != nil {
			return err
		}
		q.UpdateProgress(job.ID, 100, "Node connector verification already projected")
		return nil
	}

	if err := run.obtainResult(ctx, head); err != nil {
		return err
	}
	return run.verifyResult(ctx, q)
}

func (run *applicationConnectorRun) unconfirmed(ctx context.Context, cause error) error {
	return connectorUnconfirmed(ctx, run.cfg.Sender, run.req, run.job, run.recovering, cause)
}

func (run *applicationConnectorRun) persist(ctx context.Context) error {
	run.job.replaceResult(run.retained)
	if err := run.syncer(ctx, run.job.Snapshot()); err != nil {
		return NewResourceError(err)
	}
	return nil
}

func (run *applicationConnectorRun) qualify(ctx context.Context) error {
	// Catalog qualification is mandatory even on restored jobs. There is no
	// sibling checkout or guessed minimum-release path in production.
	catalog, err := run.release.AdvancedOperations()
	if err != nil {
		return run.catalogFailure(ctx, err)
	}
	for _, op := range []string{"application.connector", "application.connector.verify"} {
		if err := catalog.Dispatchable(op); err != nil {
			return run.catalogFailure(ctx, err)
		}
	}
	run.catalog = catalog
	// Maintenance does not put an owner-approved change in doubt. The Guard
	// still fences other writes while a renewal may be running.
	run.refresh = run.req.Operation == StackKitLifecycleApplicationConnectorVerify && run.req.Connector.OriginalOperationID != ""
	if run.refresh {
		run.retained["connector_outcome_unresolved"] = false
		run.job.replaceResult(run.retained)
	}
	run.dispatched, _ = run.retained["connector_dispatch_intent"].(bool)
	if !run.dispatched && !SupportsConnectorRecovery(run.cfg.Sender) {
		return NewConfigError(fmt.Errorf("connector changes require a recoverable Guard command channel"))
	}
	if !run.dispatched && !run.catalog.ReviewedConnector() {
		return NewConfigError(fmt.Errorf("the pinned release cannot change a reviewed connector"))
	}
	return nil
}

func (run *applicationConnectorRun) catalogFailure(ctx context.Context, err error) error {
	if run.recovering {
		return run.unconfirmed(ctx, err)
	}
	return NewConfigError(err)
}

func (run *applicationConnectorRun) obtainResult(ctx context.Context, head *controlplane.ServiceEventResult) error {
	run.planHash, _ = run.retained["connector_plan_hash"].(string)
	if run.req.Connector.OriginalOperationID != "" {
		run.planHash = run.req.Connector.OriginalPlanHash
	}
	run.effective = run.req
	run.id = run.job.ID
	if restored, err := run.restoreProof(); err != nil || restored {
		return err
	}
	if run.dispatched {
		if run.recovering {
			if err := run.checkDelivery(ctx); err != nil {
				return err
			}
		}
		run.effective.Operation = StackKitLifecycleApplicationConnectorVerify
		run.effective.OwnerApproved = false
		run.id = run.job.ID + "-read-" + fmt.Sprint(time.Now().UnixNano())
	} else if run.req.Operation == StackKitLifecycleApplicationConnector {
		if err := run.admitChange(ctx, head); err != nil {
			return err
		}
	}
	return run.dispatch(ctx)
}

func (run *applicationConnectorRun) restoreProof() (bool, error) {
	proof := run.retained["connector_result_proof"]
	if proof != nil && run.dispatched {
		encoded, _ := json.Marshal(proof)
		var previous agentpb.StackKitResult
		if json.Unmarshal(encoded, &previous) != nil {
			return false, NewPermanentError(fmt.Errorf("retained connector proof is invalid"))
		}
		// A stale pre-CAS read cannot refresh availability. Keep its bytes until a
		// distinct current read replaces them; never reissue the original setup.
		if time.Since(time.Unix(previous.FinishedAtUnix, 0)) > runtimehealth.FreshHeartbeatWindow {
			proof = nil
		}
	}
	if proof != nil {
		encoded, _ := json.Marshal(proof)
		if err := json.Unmarshal(encoded, &run.result); err != nil {
			return false, NewPermanentError(err)
		}
		if verified, _ := run.retained["connector_proof_read_only"].(bool); verified {
			run.effective.Operation = StackKitLifecycleApplicationConnectorVerify
			run.effective.OwnerApproved = false
		}
		run.id = run.result.CommandId
		return true, nil
	}
	return false, nil
}

func (run *applicationConnectorRun) checkDelivery(ctx context.Context) error {
	delivery, err := connectorDelivery(ctx, run.cfg.Sender, run.req.TenantID, run.job)
	if err != nil {
		return connectorWait(run.job, err)
	}
	if delivery.Withdrawn {
		run.retained["connector_outcome_unresolved"] = false
		run.retained["connector_refusal"] = map[string]any{advancedReasonCodeField: "cancelled_before_dispatch"}
		if err := run.persist(ctx); err != nil {
			return err
		}
		return NewPermanentError(agentcontrol.ErrCommandCancelledBeforeDispatch)
	}
	return nil
}

func (run *applicationConnectorRun) admitChange(ctx context.Context, head *controlplane.ServiceEventResult) error {
	cfg, req, job := run.cfg, run.req, run.job
	if head.Revision != req.Connector.Request.Connector.Binding.ServiceRevision {
		return NewPermanentError(fmt.Errorf("connector review is stale"))
	}
	if cfg.ApplicationAuthorize == nil {
		return NewConfigError(fmt.Errorf("connector operate authority unavailable"))
	}
	if err := cfg.ApplicationAuthorize(contextWithJobAuthorization(ctx, job), req.TenantID, req.OwnerID, req.Connector.ServerID); err != nil {
		return NewPermanentError(err)
	}
	// Read the current node plan. The CLI independently requires its own
	// signedApply; a plan or managed flag alone cannot authorize setup.
	planReq := req
	planReq.Connector = nil
	planReq.ServiceKey = ""
	planReq.ServiceID = ""
	planReq.DurableJobID = ""
	planReq.ServiceActionDigest = ""
	planHash, err := planStackKitLifecycleApply(ctx, cfg.Sender, job.ID, planReq, run.release)
	if err != nil {
		return NewResourceError(err)
	}
	head, err = connectorHead(ctx, cfg, req)
	if err != nil {
		return NewPermanentError(err)
	}
	if head.Revision != req.Connector.Request.Connector.Binding.ServiceRevision {
		return NewPermanentError(fmt.Errorf("connector source changed during plan admission"))
	}
	if err = cfg.ApplicationAuthorize(contextWithJobAuthorization(ctx, job), req.TenantID, req.OwnerID, req.Connector.ServerID); err != nil {
		return NewPermanentError(err)
	}
	if _, err = connectorCommand(run.id, run.effective, run.release, planHash); err != nil {
		return NewPermanentError(err)
	}
	run.planHash = planHash
	return run.recordIntent(ctx, true)
}

func (run *applicationConnectorRun) recordIntent(ctx context.Context, unresolved bool) error {
	run.retained["connector_plan_hash"] = run.planHash
	run.retained["connector_dispatch_intent"] = true
	run.retained["connector_outcome_unresolved"] = unresolved
	if err := run.persist(ctx); err != nil {
		return err
	}
	run.dispatched = true
	return nil
}

func (run *applicationConnectorRun) dispatch(ctx context.Context) error {
	command, commandErr := connectorCommand(run.id, run.effective, run.release, run.planHash)
	if commandErr != nil {
		if run.recovering {
			return run.unconfirmed(ctx, commandErr)
		}
		return NewPermanentError(commandErr)
	}
	// Maintenance also retains its intent before any host command.
	if !run.dispatched {
		if err := run.recordIntent(ctx, !run.refresh); err != nil {
			return err
		}
	}
	response, sendErr := sendStackKitCommandBoundedForTenant(ctx, run.cfg.Sender, run.req.TenantID, run.req.AgentID, command)
	if sendErr != nil {
		return connectorUnconfirmed(ctx, run.cfg.Sender, run.req, run.job, true, sendErr)
	}
	if _, unknown := guardbinding.IsUnknownOutcome(response); response == nil || unknown {
		return connectorUnconfirmed(ctx, run.cfg.Sender, run.req, run.job, true, fmt.Errorf("connector result unavailable"))
	}
	proto.Reset(&run.result)
	proto.Merge(&run.result, response)
	return nil
}

func (run *applicationConnectorRun) verifyResult(ctx context.Context, q *Queue) error {
	command, err := connectorCommand(run.id, run.effective, run.release, run.planHash)
	if err != nil {
		return NewPermanentError(err)
	}
	if err = stackkitcommand.ValidateResult(&run.result, command); err != nil {
		return run.unconfirmed(ctx, err)
	}
	if run.recovering && (run.result.Success || stackkitcommand.ConnectorRefusedBeforeChange(command, &run.result)) {
		delivery, deliveryErr := connectorDelivery(ctx, run.cfg.Sender, run.req.TenantID, run.job)
		if deliveryErr != nil || delivery.InFlight {
			return connectorWait(run.job, fmt.Errorf("original connector command has not settled"))
		}
	}

	if !run.result.Success {
		return run.refusal(ctx, command)
	}
	return run.projectResult(ctx, q, command)
}

func (run *applicationConnectorRun) refusal(ctx context.Context, command *agentpb.StackKitCommand) error {
	if run.req.Operation == StackKitLifecycleApplicationConnector && command.ApplicationOperationId == run.job.ID &&
		run.catalog.ReviewedConnector() && stackkitcommand.ConnectorRefusedBeforeChange(command, &run.result) {
		run.retained["connector_refusal"] = map[string]any{advancedReasonCodeField: "home_assistant_connector_not_started"}
		run.retained["connector_outcome_unresolved"] = false
		if err := run.persist(ctx); err != nil {
			return err
		}
		return NewPermanentError(fmt.Errorf("home_assistant_connector_not_started"))
	}
	if refusal := connectorRefusalGuidance(run.result.CommandResultJson); refusal != nil {
		run.retained["connector_refusal"] = refusal
		if err := run.persist(ctx); err != nil {
			return err
		}
	}
	return run.unconfirmed(ctx, fmt.Errorf("pinned CLI did not verify connector outcome; review retained refusal guidance"))
}

func connectorRefusalGuidance(raw []byte) map[string]any {
	var refusal struct {
		Data struct {
			SchemaVersion string   `json:"schemaVersion"`
			ReasonCode    string   `json:"reasonCode"`
			Message       string   `json:"message"`
			UserGuidance  []string `json:"userGuidance"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &refusal) == nil &&
		refusal.Data.SchemaVersion == "stackkit.actionable-error/v1" &&
		len(refusal.Data.Message) <= 2048 &&
		len(refusal.Data.ReasonCode) <= 128 {
		guidance := []string{}
		for _, value := range refusal.Data.UserGuidance {
			if len(value) <= 2048 && len(guidance) < 8 {
				guidance = append(guidance, secrets.Redact(value))
			}
		}
		return map[string]any{advancedReasonCodeField: refusal.Data.ReasonCode, "message": secrets.Redact(refusal.Data.Message), connectorGuidanceField: guidance}
	}
	return nil
}

func (run *applicationConnectorRun) projectResult(ctx context.Context, q *Queue, command *agentpb.StackKitCommand) error {
	req, job, retained, result := run.req, run.job, run.retained, &run.result
	evidence, receipt, err := stackkitcommand.ParseApplicationConnectorEvidence(command, result)
	if err != nil {
		return run.unconfirmed(ctx, err)
	}
	if req.Connector.OriginalOperationID != "" {
		if evidence.ReceiptBase64 != req.Connector.OriginalReceiptBase64 ||
			result.FinishedAtUnix < job.CreatedAt.Unix() ||
			result.FinishedAtUnix > time.Now().Add(time.Minute).Unix() ||
			time.Since(time.Unix(result.FinishedAtUnix, 0)) > runtimehealth.FreshHeartbeatWindow {
			return run.unconfirmed(ctx, fmt.Errorf("connector refresh lacks fresh exact original receipt evidence"))
		}
	}
	// Retain exact attested bytes before the aggregate CAS; restoration never
	// reissues the mutation. Projection contains no credential or secretRef.
	retained["connector_result_proof"] = result
	// This durable field records the verification command kind. A scheduled check may maintain an already approved key.
	retained["connector_proof_read_only"] = run.effective.Operation == StackKitLifecycleApplicationConnectorVerify
	if err := run.persist(ctx); err != nil {
		return err
	}
	if err := run.applyProjection(ctx, command, evidence, receipt); err != nil {
		return err
	}
	retained["connector_outcome_unresolved"] = false
	if err := run.persist(ctx); err != nil {
		return err
	}
	if run.refresh && command.DryRun {
		q.UpdateProgress(job.ID, 100, "Connector custody verified. Key maintenance is due at the next scheduled check.")
	} else {
		q.UpdateProgress(job.ID, 100, "Node connector receipt verified and projected")
	}
	return nil
}

func (run *applicationConnectorRun) applyProjection(ctx context.Context, command *agentpb.StackKitCommand, evidence stackkitcommand.ApplicationConnectorEvidence, receipt stackkitcommand.ConnectorSignedReceipt) error {
	cfg, req, job := run.cfg, run.req, run.job
	head, err := connectorHead(ctx, cfg, req)
	if err != nil {
		return run.unconfirmed(ctx, err)
	}
	projection, _ := head.Service.Metadata["application_connector"].(map[string]any)
	if head.Service.Metadata["application_connector_job_id"] != connectorOperationID(req) ||
		(req.Connector.OriginalOperationID != "" &&
			projection["verification_job_id"] != req.DurableJobID) {
		metadata := head.Service.Metadata
		delete(metadata, "application_connector_retirement")
		metadata["application_connector_job_id"] = connectorOperationID(req)
		metadata["application_connector_projection_revision"] = head.Revision + 1
		metadata["application_connector"] = map[string]any{
			"handed_over":         connectorHandedOver(evidence),
			"mcp_setup":           receipt.Result.HomeAssistantConnector.MCPSetup,
			resultStatusField:     receipt.Result.HomeAssistantConnector.Issuer.Status,
			"receipt_digest":      evidence.ReceiptDigest,
			operationIDField:      connectorOperationID(req),
			"verification_job_id": job.ID,
			"application_version": receipt.Result.ApplicationVersion,
			"container_id":        req.Connector.Request.Connector.Binding.ContainerID,
			"image_digest":        req.Connector.Request.Connector.Binding.ImageDigest,
			verifiedAtField:       time.Unix(run.result.FinishedAtUnix, 0).UTC(),
			"verified_release":    connectorReleaseDigest(command.Release),
			"server_generation":   req.Connector.ServerGeneration,
			"worker_generation":   req.Connector.WorkerGeneration,
			"node_id":             req.Connector.NodeID,
			leaseIDField:          req.Connector.LeaseID,
			"provider_ref":        req.Connector.ProviderRef,
			"expires_at":          connectorCurrentExpiry(evidence, receipt),
			"guard_identity":      receipt.Result.HomeAssistantConnector.Issuer.GuardIdentity,
		}
		_, err = cfg.Services.ApplyServiceEvent(ctx, controlplane.ServiceEvent{
			TenantID: req.TenantID, ServiceID: req.ServiceID, ExpectedRevision: &head.Revision,
			Authority: controlplane.ServiceEventAuthorityControlPlane, Source: "stackkit-application-connector",
			ReasonCode: req.Operation, EnforceIdentityBinding: true,
			Runtime:  controlplane.ServiceRuntime{Metadata: metadata},
			Evidence: map[string]any{monitoringJobField: job.ID, "receipt_digest": evidence.ReceiptDigest},
		})
		if err != nil {
			return run.unconfirmed(ctx, err)
		}
	}
	return nil
}
