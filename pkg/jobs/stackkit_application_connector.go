package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

const StackKitLifecycleApplicationConnector = "application_connector"
const StackKitLifecycleApplicationConnectorVerify = "application_connector_verify"

// An unchanged Guard reports a full inventory every fifteen minutes. Other
// activity can produce earlier inventories. Coalesce maintenance across them.
const ConnectorMaintenanceInterval = 15 * time.Minute

// StackKitLifecycleApplicationHomeGraphSync projects the owner's stored home
// graph onto the node's Home Assistant through the original connector binding.
const StackKitLifecycleApplicationHomeGraphSync = "application_home_graph_sync"

// StackKitLifecycleApplicationHomeGraphLoxoneImport reads the Loxone
// Miniserver structure file read-only on the node of the home graph sync and
// merges its rooms and controls into the owner's stored home graph as a
// proposal (application.home-graph.loxone-import).
const StackKitLifecycleApplicationHomeGraphLoxoneImport = "application_home_graph_loxone_import"

const StackKitLifecycleApplicationHomeGraphAdopt = "application_home_graph_adopt"

func isHomeGraphLifecycleOperation(op string) bool {
	return op == StackKitLifecycleApplicationHomeGraphAdopt || op == StackKitLifecycleApplicationHomeGraphSync || op == StackKitLifecycleApplicationHomeGraphLoxoneImport
}

// This is correlation metadata, not local signedApply or credential authority.
type ApplicationConnectorBinding struct {
	ReleasePin             *agentpb.StackKitReleasePin      `json:"release_pin"`
	ObserveOnly            bool                             `json:"observe_only,omitempty"`
	Request                stackkitcommand.ConnectorRequest `json:"request"`
	ServerID               string                           `json:"server_id"`
	ServerGeneration       int64                            `json:"server_generation"`
	WorkerGeneration       int64                            `json:"worker_generation"`
	LeaseID                string                           `json:"lease_id"`
	ProviderRef            string                           `json:"provider_ref"`
	NodeID                 string                           `json:"node_id"`
	ExpectedIntentRevision int64                            `json:"expected_intent_revision"`
	OriginalOperationID    string                           `json:"original_operation_id,omitempty"`
	OriginalReceiptBase64  string                           `json:"original_receipt_base64,omitempty"`
	OriginalPlanHash       string                           `json:"original_plan_hash,omitempty"`
	ExpectedConnectorJobID string                           `json:"expected_connector_job_id,omitempty"`
	// HomeGraphSpaceID names the stored home graph a StackKitLifecycleApplicationHomeGraphSync
	// run sends; the graph itself is read at run time, never carried in the job.
	HomeGraphSpaceID  string          `json:"home_graph_space_id,omitempty"`
	HomeGraphAdoption json.RawMessage `json:"home_graph_adoption,omitempty"`
}

func IsApplicationConnectorLifecycleOperation(op string) bool {
	return op == StackKitLifecycleApplicationConnector || op == StackKitLifecycleApplicationConnectorVerify || isHomeGraphLifecycleOperation(op)
}

func validateApplicationConnectorLifecycleRequest(req *StackKitLifecycleRequest) error {
	if req.Connector == nil || req.Application != nil || req.Connector.ServerID == "" || req.Connector.ServerGeneration <= 0 || req.ServiceID == "" || req.ServiceKey != "smart-home" || req.StackKitInstanceID == "" || req.DurableJobID == "" || req.DryRun || req.Offline {
		return fmt.Errorf("connector requires exact retained service and node authority")
	}
	if b := req.Connector; (b.OriginalOperationID != "" || b.OriginalReceiptBase64 != "" || b.OriginalPlanHash != "") && (b.OriginalOperationID == "" || len(b.OriginalReceiptBase64) > 87384 || (req.Operation != StackKitLifecycleApplicationConnectorVerify && !isHomeGraphLifecycleOperation(req.Operation)) || b.OriginalOperationID == req.DurableJobID || b.OriginalReceiptBase64 == "" || b.OriginalPlanHash == "") {
		return fmt.Errorf("connector refresh requires retained original proof and distinct read identity")
	}
	if req.Connector.ObserveOnly && (req.Operation != StackKitLifecycleApplicationConnectorVerify || req.Connector.OriginalOperationID == "") {
		return fmt.Errorf("connector observation requires an enrolled verification target")
	}
	if homeGraph := isHomeGraphLifecycleOperation(req.Operation); homeGraph != (req.Connector.HomeGraphSpaceID != "") ||
		(homeGraph && (req.Connector.OriginalOperationID == "" || req.OwnerApproved || !homeGraphSpacePattern.MatchString(req.Connector.HomeGraphSpaceID))) {
		return fmt.Errorf("home graph sync requires the original connector proof, a graph space and no mutation approval")
	}
	if (req.Operation == StackKitLifecycleApplicationHomeGraphAdopt) != (len(req.Connector.HomeGraphAdoption) != 0) {
		return fmt.Errorf("adoption document requires adoption operation")
	}
	if req.Operation == StackKitLifecycleApplicationHomeGraphAdopt {
		_, header, err := stackkitcommand.DecodeHomeGraphAdoptionRequest(req.Connector.HomeGraphAdoption)
		if err != nil || header.SpaceID != req.Connector.HomeGraphSpaceID {
			return fmt.Errorf("adoption document differs from space")
		}
	}
	candidate := req.Connector.Request
	if candidate.Connector.Binding.Node == (stackkitcommand.ConnectorNode{}) {
		candidate.Connector.Binding.Node = stackkitcommand.ConnectorNode{SiteRef: "pending", NodeRef: "pending", ExecutionChannelRef: "pending"}
	}
	raw, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	r, err := stackkitcommand.DecodeConnectorRequest(raw)
	if err != nil {
		return err
	}
	if r.Connector.Binding.ResourceID != req.ServiceID {
		return fmt.Errorf("connector resource differs from service")
	}
	if req.Operation == StackKitLifecycleApplicationConnector && !req.OwnerApproved {
		return fmt.Errorf("connector mutation requires Owner approval")
	}
	if req.Operation == StackKitLifecycleApplicationConnectorVerify && req.OwnerApproved {
		return fmt.Errorf("connector verification cannot approve a new change")
	}
	return nil
}

// HomeAssistantComponent reports whether the service is the measured
// Home Assistant container from the managed application. The smart-home
// lifecycle control and sibling daemons do not own this identity.
func HomeAssistantComponent(row *controlplane.ServiceRuntime) bool {
	if row == nil || row.Source != serviceregistry.SourceStackKitsInventory || row.ManagementState != "managed" ||
		row.ServiceKey != "home-assistant" || row.Metadata["application_key"] != "smart-home" {
		return false
	}
	var identity map[string]string
	switch value := row.Metadata["runtime_identity"].(type) {
	case map[string]string:
		identity = value
	case map[string]any:
		identity = make(map[string]string, len(value))
		for key, field := range value {
			identity[key], _ = field.(string)
		}
	}
	return identity["kind"] == "docker_compose_service" && identity["adapter"] == "application-compose" &&
		identity["service"] == row.ServiceKey && identity["container_name"] != "" &&
		ApplicationContainerIdentity(row) != ""
}

// ApplicationConnectorImageDigest consumes only the collector's immutable
// image reference. A mutable tag or an adoption flag cannot grant setup authority.
func ApplicationConnectorImageDigest(service *controlplane.ServiceRuntime) string {
	if service == nil {
		return ""
	}
	image, _ := service.Metadata["image"].(string)
	if _, digest, ok := strings.Cut(image, "@"); ok {
		return digest
	}
	if strings.HasPrefix(image, "sha256:") {
		return image
	}
	return ""
}

func connectorCommand(id string, req StackKitLifecycleRequest, release stackkitrelease.Release, planHash string) (*agentpb.StackKitCommand, error) {
	return connectorCommandForPin(id, req, grpcserver.StackKitReleasePinFor(release), planHash)
}

func connectorCommandForPin(id string, req StackKitLifecycleRequest, pin *agentpb.StackKitReleasePin, planHash string) (*agentpb.StackKitCommand, error) {
	c, err := stackKitCommandForPin(id, req, pin)
	if err != nil {
		return nil, err
	}
	if req.Connector.ReleasePin == nil || !proto.Equal(c.Release, req.Connector.ReleasePin) {
		return nil, fmt.Errorf("connector release pin changed")
	}
	c.ApplicationOperationId = connectorOperationID(req)
	// Only the first dispatch of a maintenance job can rotate and publish.
	// A new command ID after either kind of lost reply always observes.
	c.DryRun = req.Operation == StackKitLifecycleApplicationConnectorVerify &&
		(req.Connector.ObserveOnly || req.Connector.OriginalOperationID == "" || id != req.DurableJobID)
	c.ApplicationConnectorRequestJson, err = json.Marshal(req.Connector.Request)
	if err != nil {
		return nil, err
	}
	c.ExpectedPlanHash = planHash
	return c, stackkitcommand.ValidateCommand(c)
}

func connectorHead(ctx context.Context, cfg StackKitLifecycleConfig, req StackKitLifecycleRequest) (*controlplane.ServiceEventResult, error) {
	if cfg.Services == nil || cfg.ConnectorAuthorize == nil {
		return nil, fmt.Errorf("connector current authority unavailable")
	}
	if err := cfg.ConnectorAuthorize(ctx, req); err != nil {
		return nil, err
	}
	head, err := cfg.Services.ReadServiceEventHead(ctx, req.TenantID, req.ServiceID)
	if err != nil {
		return nil, err
	}
	b := req.Connector
	source := b.Request.Connector.Binding
	if head.Service.TenantID != req.TenantID || head.Service.StackID != req.StackID || head.Service.ServerID != b.ServerID || !HomeAssistantComponent(head.Service) || ApplicationContainerIdentity(head.Service) != source.ContainerID || ApplicationConnectorImageDigest(head.Service) != source.ImageDigest || head.Service.MutationLock.Locked() {
		return nil, fmt.Errorf("connector service source or intent changed")
	}
	jobID, _ := head.Service.Metadata["application_connector_job_id"].(string)
	if head.Service.Metadata["application_connector_retirement"] != nil && b.Request.Connector.Action != "revoke" {
		return nil, fmt.Errorf("the previous Home Assistant enrollment requires withdrawal")
	}
	intent := ApplicationIntentRevision(head.Service)
	projectedRevision := connectorRevision(head.Service.Metadata["application_connector_projection_revision"])
	projection, _ := head.Service.Metadata["application_connector"].(map[string]any)
	ownProjection := jobID == connectorOperationID(req)
	if b.OriginalOperationID != "" {
		ownProjection = ownProjection && projection["verification_job_id"] == req.DurableJobID
	}
	if intent != b.ExpectedIntentRevision && (!ownProjection || projectedRevision <= 0 || intent != projectedRevision) {
		return nil, fmt.Errorf("connector owner intent changed")
	}

	if jobID != b.ExpectedConnectorJobID && jobID != connectorOperationID(req) {
		return nil, fmt.Errorf("connector projection superseded")
	}
	return head, nil
}

func connectorWait(job *Job, cause error) error {
	// An unavailable receipt never authorizes another mutation. Bound the
	// rate of new commands and replay claims during long outages.
	delay := min(30*time.Minute, max(time.Minute, time.Since(job.CreatedAt)))
	return &JobWaitError{Reason: "waiting_application_connector_verification", Message: "Waiting for a signed check of the original connector operation", ResumeAfter: delay, Cause: cause}
}

func connectorNeedsObservation(req StackKitLifecycleRequest, retained map[string]any) bool {
	if req.Connector == nil || (req.Operation != StackKitLifecycleApplicationConnector && req.Operation != StackKitLifecycleApplicationConnectorVerify) {
		return false
	}
	dispatched, _ := retained["connector_dispatch_intent"].(bool)
	return dispatched && retained["connector_result_proof"] == nil
}

// SupportsConnectorRecovery requires a single tenant-scoped sender that can
// also cancel a change before dispatch and report whether it is in flight.
func SupportsConnectorRecovery(sender StackKitCommandSender) bool {
	_, ok := sender.(interface {
		tenantStackKitCommandSender
		stackKitCommandWithdrawer
	})
	return ok
}

// A read can overtake a command queued before a process died. Only the
// tenant's durable transport can cancel an undelivered original. A delivered
// command must finish its normal journal exchange before we accept the read.
func connectorDelivery(ctx context.Context, sender StackKitCommandSender, tenant string, job *Job) (agentcontrol.CommandWithdrawal, error) {
	if channel, ok := sender.(stackKitCommandWithdrawer); ok {
		return channel.WithdrawQueuedStackKitCommandForTenant(ctx, tenant, job.ID)
	}
	return agentcontrol.CommandWithdrawal{}, fmt.Errorf("connector delivery cannot be determined")
}

func connectorUnconfirmed(ctx context.Context, sender StackKitCommandSender, req StackKitLifecycleRequest, job *Job, unknown bool, cause error) error {
	if req.Operation == StackKitLifecycleApplicationConnectorVerify && req.Connector.OriginalOperationID != "" {
		// A definite maintenance refusal can end immediately. After a lost
		// response, only this job can issue the read that resolves the original
		// command. Keep it until delivery is ruled out or the command settles.
		if !unknown {
			return NewPermanentError(cause)
		}
		if state, err := connectorDelivery(ctx, sender, req.TenantID, job); err == nil && !state.InFlight {
			return NewPermanentError(cause)
		}
	}
	return connectorWait(job, cause)
}

func runApplicationConnectorJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	// Catalog qualification is mandatory even on restored jobs. There is no
	// sibling checkout or guessed minimum-release path in production.
	ctx = contextWithJobAuthorization(ctx, job)
	retained := job.Snapshot().Result
	if retained == nil {
		retained = map[string]interface{}{}
	}
	recovering := connectorNeedsObservation(req, retained)
	unconfirmed := func(cause error) error {
		return connectorUnconfirmed(ctx, cfg.Sender, req, job, recovering, cause)
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		if recovering {
			return unconfirmed(err)
		}
		return NewConfigError(err)
	}
	for _, op := range []string{"application.connector", "application.connector.verify"} {
		if err = catalog.Dispatchable(op); err != nil {
			if recovering {
				return unconfirmed(err)
			}
			return NewConfigError(err)
		}
	}
	// Maintenance does not put an owner-approved change in doubt. The Guard
	// still fences other writes while a renewal may be running.
	refresh := req.Operation == StackKitLifecycleApplicationConnectorVerify && req.Connector.OriginalOperationID != ""
	if refresh {
		retained["connector_outcome_unresolved"] = false
		job.replaceResult(retained)
	}
	dispatched, _ := retained["connector_dispatch_intent"].(bool)
	if !dispatched && !SupportsConnectorRecovery(cfg.Sender) {
		return NewConfigError(fmt.Errorf("connector changes require a recoverable Guard command channel"))
	}
	if !dispatched && !catalog.ReviewedConnector() {
		return NewConfigError(fmt.Errorf("the pinned release cannot change a reviewed connector"))
	}
	head, err := connectorHead(ctx, cfg, req)
	if err != nil {
		if dispatched {
			return unconfirmed(err)
		}
		return NewPermanentError(err)
	}

	syncer := q.executionSnapshotSyncer()
	if syncer == nil {
		return NewConfigError(fmt.Errorf("durable connector intent persistence unavailable"))
	}
	projection, _ := head.Service.Metadata["application_connector"].(map[string]any)
	if req.Connector.OriginalOperationID != "" && projection["verification_job_id"] == req.DurableJobID && retained["connector_result_proof"] != nil {
		retained["connector_outcome_unresolved"] = false
		job.replaceResult(retained)
		if err = syncer(ctx, job.Snapshot()); err != nil {
			return NewResourceError(err)
		}
		q.UpdateProgress(job.ID, 100, "Node connector verification already projected")
		return nil
	}
	planHash, _ := retained["connector_plan_hash"].(string)
	if req.Connector.OriginalOperationID != "" {
		planHash = req.Connector.OriginalPlanHash
	}
	effective := req
	id := job.ID
	var result agentpb.StackKitResult
	proof := retained["connector_result_proof"]
	if proof != nil && dispatched {
		encoded, _ := json.Marshal(proof)
		var previous agentpb.StackKitResult
		if json.Unmarshal(encoded, &previous) != nil {
			return NewPermanentError(fmt.Errorf("retained connector proof is invalid"))
		}
		// A stale pre-CAS read cannot refresh availability. Keep its bytes until a
		// distinct current read replaces them; never reissue the original setup.
		if time.Since(time.Unix(previous.FinishedAtUnix, 0)) > runtimehealth.FreshHeartbeatWindow {
			proof = nil
		}
	}
	if proof != nil {
		encoded, _ := json.Marshal(proof)
		if err = json.Unmarshal(encoded, &result); err != nil {
			return NewPermanentError(err)
		}
		if verified, _ := retained["connector_proof_read_only"].(bool); verified {
			effective.Operation = StackKitLifecycleApplicationConnectorVerify
			effective.OwnerApproved = false
		}
		id = result.CommandId
	} else {
		if dispatched {
			if recovering {
				delivery, err := connectorDelivery(ctx, cfg.Sender, req.TenantID, job)
				if err != nil {
					return connectorWait(job, err)
				}
				if delivery.Withdrawn {
					retained["connector_outcome_unresolved"] = false
					retained["connector_refusal"] = map[string]any{"reason_code": "cancelled_before_dispatch"}
					job.replaceResult(retained)
					if err = syncer(ctx, job.Snapshot()); err != nil {
						return NewResourceError(err)
					}
					return NewPermanentError(agentcontrol.ErrCommandCancelledBeforeDispatch)
				}
			}
			effective.Operation = StackKitLifecycleApplicationConnectorVerify
			effective.OwnerApproved = false
			id = job.ID + "-read-" + fmt.Sprint(time.Now().UnixNano())
		}
		if !dispatched && req.Operation == StackKitLifecycleApplicationConnector {
			if head.Revision != req.Connector.Request.Connector.Binding.ServiceRevision {
				return NewPermanentError(fmt.Errorf("connector review is stale"))
			}
			if cfg.ApplicationAuthorize == nil {
				return NewConfigError(fmt.Errorf("connector operate authority unavailable"))
			}
			if err = cfg.ApplicationAuthorize(contextWithJobAuthorization(ctx, job), req.TenantID, req.OwnerID, req.Connector.ServerID); err != nil {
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
			planHash, err = planStackKitLifecycleApply(ctx, cfg.Sender, job.ID, planReq, release)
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
			if _, err = connectorCommand(id, effective, release, planHash); err != nil {
				return NewPermanentError(err)
			}
			retained["connector_plan_hash"] = planHash
			retained["connector_dispatch_intent"] = true
			retained["connector_outcome_unresolved"] = true
			job.replaceResult(retained)
			if err = syncer(ctx, job.Snapshot()); err != nil {
				return NewResourceError(err)
			}
			dispatched = true
		}
		command, commandErr := connectorCommand(id, effective, release, planHash)
		if commandErr != nil {
			if recovering {
				return unconfirmed(commandErr)
			}
			return NewPermanentError(commandErr)
		}
		// Maintenance also retains its intent before any host command.
		if !dispatched {
			retained["connector_plan_hash"] = planHash
			retained["connector_dispatch_intent"] = true
			retained["connector_outcome_unresolved"] = !refresh
			job.replaceResult(retained)
			if err = syncer(ctx, job.Snapshot()); err != nil {
				return NewResourceError(err)
			}
			dispatched = true
		}
		response, sendErr := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, req.TenantID, req.AgentID, command)
		if sendErr != nil {
			return connectorUnconfirmed(ctx, cfg.Sender, req, job, true, sendErr)
		}
		if _, unknown := guardbinding.IsUnknownOutcome(response); response == nil || unknown {
			return connectorUnconfirmed(ctx, cfg.Sender, req, job, true, fmt.Errorf("connector result unavailable"))
		}
		proto.Reset(&result)
		proto.Merge(&result, response)
	}
	command, err := connectorCommand(id, effective, release, planHash)
	if err != nil {
		return NewPermanentError(err)
	}
	if err = stackkitcommand.ValidateResult(&result, command); err != nil {
		return unconfirmed(err)
	}
	if recovering && (result.Success || stackkitcommand.ConnectorRefusedBeforeChange(command, &result)) {
		delivery, deliveryErr := connectorDelivery(ctx, cfg.Sender, req.TenantID, job)
		if deliveryErr != nil || delivery.InFlight {
			return connectorWait(job, fmt.Errorf("original connector command has not settled"))
		}
	}

	if !result.Success {
		if req.Operation == StackKitLifecycleApplicationConnector && command.ApplicationOperationId == job.ID &&
			catalog.ReviewedConnector() && stackkitcommand.ConnectorRefusedBeforeChange(command, &result) {
			retained["connector_refusal"] = map[string]any{"reason_code": "home_assistant_connector_not_started"}
			retained["connector_outcome_unresolved"] = false
			job.replaceResult(retained)
			if err = syncer(ctx, job.Snapshot()); err != nil {
				return NewResourceError(err)
			}
			return NewPermanentError(fmt.Errorf("home_assistant_connector_not_started"))
		}
		var refusal struct {
			Data struct {
				SchemaVersion string   `json:"schemaVersion"`
				ReasonCode    string   `json:"reasonCode"`
				Message       string   `json:"message"`
				UserGuidance  []string `json:"userGuidance"`
			} `json:"data"`
		}
		if json.Unmarshal(result.CommandResultJson, &refusal) == nil && refusal.Data.SchemaVersion == "stackkit.actionable-error/v1" && len(refusal.Data.Message) <= 2048 && len(refusal.Data.ReasonCode) <= 128 {
			guidance := []string{}
			for _, value := range refusal.Data.UserGuidance {
				if len(value) <= 2048 && len(guidance) < 8 {
					guidance = append(guidance, secrets.Redact(value))
				}
			}
			retained["connector_refusal"] = map[string]any{"reason_code": refusal.Data.ReasonCode, "message": secrets.Redact(refusal.Data.Message), "user_guidance": guidance}
			job.replaceResult(retained)
			if err = syncer(ctx, job.Snapshot()); err != nil {
				return NewResourceError(err)
			}
		}
		return unconfirmed(fmt.Errorf("pinned CLI did not verify connector outcome; review retained refusal guidance"))
	}
	evidence, receipt, err := stackkitcommand.ParseApplicationConnectorEvidence(command, &result)
	if err != nil {
		return unconfirmed(err)
	}
	if req.Connector.OriginalOperationID != "" {
		if evidence.ReceiptBase64 != req.Connector.OriginalReceiptBase64 || result.FinishedAtUnix < job.CreatedAt.Unix() || result.FinishedAtUnix > time.Now().Add(time.Minute).Unix() || time.Since(time.Unix(result.FinishedAtUnix, 0)) > runtimehealth.FreshHeartbeatWindow {
			return unconfirmed(fmt.Errorf("connector refresh lacks fresh exact original receipt evidence"))
		}
	}
	// Retain exact attested bytes before the aggregate CAS; restoration never
	// reissues the mutation. Projection contains no credential or secretRef.
	retained["connector_result_proof"] = &result
	// This durable field records the verification command kind. A scheduled check may maintain an already approved key.
	retained["connector_proof_read_only"] = effective.Operation == StackKitLifecycleApplicationConnectorVerify
	job.replaceResult(retained)
	if err = syncer(ctx, job.Snapshot()); err != nil {
		return NewResourceError(err)
	}
	head, err = connectorHead(ctx, cfg, req)
	if err != nil {
		return unconfirmed(err)
	}
	projection, _ = head.Service.Metadata["application_connector"].(map[string]any)
	if head.Service.Metadata["application_connector_job_id"] != connectorOperationID(req) || (req.Connector.OriginalOperationID != "" && projection["verification_job_id"] != req.DurableJobID) {
		metadata := head.Service.Metadata
		delete(metadata, "application_connector_retirement")
		metadata["application_connector_job_id"] = connectorOperationID(req)
		metadata["application_connector_projection_revision"] = head.Revision + 1
		metadata["application_connector"] = map[string]any{
			"handed_over":         connectorHandedOver(evidence),
			"mcp_setup":           receipt.Result.HomeAssistantConnector.MCPSetup,
			"status":              receipt.Result.HomeAssistantConnector.Issuer.Status,
			"receipt_digest":      evidence.ReceiptDigest,
			"operation_id":        connectorOperationID(req),
			"verification_job_id": job.ID,
			"application_version": receipt.Result.ApplicationVersion,
			"container_id":        req.Connector.Request.Connector.Binding.ContainerID,
			"image_digest":        req.Connector.Request.Connector.Binding.ImageDigest,
			"verified_at":         time.Unix(result.FinishedAtUnix, 0).UTC(),
			"verified_release":    connectorReleaseDigest(command.Release),
			"server_generation":   req.Connector.ServerGeneration,
			"worker_generation":   req.Connector.WorkerGeneration,
			"node_id":             req.Connector.NodeID,
			"lease_id":            req.Connector.LeaseID,
			"provider_ref":        req.Connector.ProviderRef,
			"expires_at":          connectorCurrentExpiry(evidence, receipt),
			"guard_identity":      receipt.Result.HomeAssistantConnector.Issuer.GuardIdentity,
		}
		_, err = cfg.Services.ApplyServiceEvent(ctx, controlplane.ServiceEvent{TenantID: req.TenantID, ServiceID: req.ServiceID, ExpectedRevision: &head.Revision, Authority: controlplane.ServiceEventAuthorityControlPlane, Source: "stackkit-application-connector", ReasonCode: req.Operation, EnforceIdentityBinding: true, Runtime: controlplane.ServiceRuntime{Metadata: metadata}, Evidence: map[string]any{"job_id": job.ID, "receipt_digest": evidence.ReceiptDigest}})
		if err != nil {
			return unconfirmed(err)
		}
	}
	retained["connector_outcome_unresolved"] = false
	job.replaceResult(retained)
	if err = syncer(ctx, job.Snapshot()); err != nil {
		return NewResourceError(err)
	}
	if refresh && command.DryRun {
		q.UpdateProgress(job.ID, 100, "Connector custody verified. Key maintenance is due at the next scheduled check.")
	} else {
		q.UpdateProgress(job.ID, 100, "Node connector receipt verified and projected")
	}
	return nil
}

// ConnectorRelease keeps reconciliation of existing receipts available on
// older installations. Only a published, reviewed operation can make changes.
type ConnectorRelease struct {
	Pin      *agentpb.StackKitReleasePin
	Reviewed bool
}

func applicationConnectorReleasePin(release *stackkitrelease.Release, err error) (ConnectorRelease, error) {
	if err != nil {
		return ConnectorRelease{}, err
	}
	if release == nil {
		return ConnectorRelease{}, fmt.Errorf("published connector release unavailable")
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return ConnectorRelease{}, err
	}
	for _, op := range []string{"application.connector", "application.connector.verify"} {
		if err = catalog.Dispatchable(op); err != nil {
			return ConnectorRelease{}, err
		}
	}
	return ConnectorRelease{Pin: grpcserver.StackKitReleasePinFor(*release), Reviewed: catalog.ReviewedConnector()}, nil
}

// BindApplicationConnectorNode uses the already-admitted worker's node and the
// existing kit placement authority; public requests cannot choose a channel.
func BindApplicationConnectorNode(req StackKitLifecycleRequest) (StackKitLifecycleRequest, error) {
	b, err := localExecutionBindingForNode(req.StackKit, req.NodeRef)
	if err != nil {
		return req, err
	}
	req.Connector.Request.Connector.Binding.Node = stackkitcommand.ConnectorNode{SiteRef: b.SiteRef, NodeRef: b.NodeRef, ExecutionChannelRef: b.ExecutionChannelRef}
	return req, nil
}

func connectorRevision(value any) int64 {
	raw, _ := json.Marshal(value)
	var result int64
	_ = json.Unmarshal(raw, &result)
	return result
}

func connectorOperationID(req StackKitLifecycleRequest) string {
	if req.Connector != nil && req.Connector.OriginalOperationID != "" {
		return req.Connector.OriginalOperationID
	}
	return req.DurableJobID
}

// A fresh maintenance job can validate the original receipt under a newer
// admitted release. An in-flight job always keeps its own immutable pin.
func ApplicationConnectorRefreshRequestForStack(ctx context.Context, original *controlplane.Job, service *controlplane.ServiceRuntime) (StackKitLifecycleRequest, error) {
	return connectorRequestForStack(ctx, original, service, true)
}

// A home-graph change still requires the live original evidence and pin.
// Permission to recheck a receipt cannot authorize another operation.
func homeGraphConnectorRequestForStack(ctx context.Context, original *controlplane.Job, service *controlplane.ServiceRuntime) (StackKitLifecycleRequest, error) {
	return connectorRequestForStack(ctx, original, service, false)
}

func connectorRequestForStack(ctx context.Context, original *controlplane.Job, service *controlplane.ServiceRuntime, maintenance bool) (StackKitLifecycleRequest, error) {
	if service == nil {
		return StackKitLifecycleRequest{}, fmt.Errorf("connector source is unavailable")
	}
	release, err := TargetStackKitReleaseForStack(ctx, service.TenantID, service.StackID)
	if err != nil || release == nil {
		return StackKitLifecycleRequest{}, fmt.Errorf("admitted connector release unavailable")
	}
	return applicationConnectorRefreshRequest(original, service, *release, maintenance, time.Now())
}

func connectorReleaseDigest(pin *agentpb.StackKitReleasePin) string {
	raw, _ := json.Marshal(pin)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func applicationConnectorRefreshRequest(original *controlplane.Job, service *controlplane.ServiceRuntime, release stackkitrelease.Release, maintenance bool, now time.Time) (StackKitLifecycleRequest, error) {
	var empty StackKitLifecycleRequest
	if original == nil || service == nil || original.State != "completed" || original.TenantID != service.TenantID || original.StackID != service.StackID || service.MutationLock.Locked() {
		return empty, fmt.Errorf("completed connector setup unavailable")
	}
	req, err := stackKitLifecycleRequestFromJob(&Job{ID: original.ID, TargetID: original.StackID, Payload: original.Payload})
	if err != nil || req.Connector == nil || req.Operation != StackKitLifecycleApplicationConnector || req.DurableJobID != original.ID || req.ServiceID != service.ID || req.Connector.Request.Connector.Action != "ensure" {
		return empty, fmt.Errorf("original owned connector setup unavailable")
	}
	projection, _ := service.Metadata["application_connector"].(map[string]any)
	intent := ApplicationIntentRevision(service)
	if service.Metadata["application_connector_job_id"] != original.ID || projection["status"] != "active" || intent <= 0 || intent != connectorRevision(service.Metadata["application_connector_projection_revision"]) || !HomeAssistantComponent(service) || service.ServerID != req.Connector.ServerID || ApplicationContainerIdentity(service) != req.Connector.Request.Connector.Binding.ContainerID || ApplicationConnectorImageDigest(service) != req.Connector.Request.Connector.Binding.ImageDigest {
		return empty, fmt.Errorf("connector setup projection or owner intent changed")
	}
	planHash, _ := original.Result["connector_plan_hash"].(string)
	var proof agentpb.StackKitResult
	raw, _ := json.Marshal(original.Result["connector_result_proof"])
	if json.Unmarshal(raw, &proof) != nil {
		return empty, fmt.Errorf("original connector proof unavailable")
	}
	proofReq := req
	if read, _ := original.Result["connector_proof_read_only"].(bool); read {
		proofReq.Operation = StackKitLifecycleApplicationConnectorVerify
		proofReq.OwnerApproved = false
	}
	targetPin := grpcserver.StackKitReleasePinFor(release)
	if !maintenance && !proto.Equal(targetPin, proofReq.Connector.ReleasePin) {
		return empty, fmt.Errorf("home graph connector release changed")
	}
	command, err := connectorCommandForPin(proof.CommandId, proofReq, proofReq.Connector.ReleasePin, planHash)
	if err != nil {
		return empty, err
	}
	digest, _ := projection["receipt_digest"].(string)
	var receipt string
	if maintenance {
		catalog, catalogErr := release.AdvancedOperations()
		if catalogErr != nil || !catalog.ReviewedConnector() {
			return empty, fmt.Errorf("connector maintenance requires signed observation support")
		}
		receipt, err = stackkitcommand.RetainedApplicationConnectorReceipt(command, &proof, digest)
		if err != nil {
			return empty, err
		}
	} else {
		if err = stackkitcommand.ValidateResult(&proof, command); err != nil {
			return empty, err
		}
		evidence, _, err := stackkitcommand.ParseApplicationConnectorEvidence(command, &proof)
		if err != nil || evidence.ReceiptDigest != digest {
			return empty, fmt.Errorf("retained setup proof differs from canonical projection")
		}
		receipt = evidence.ReceiptBase64
	}
	req.Operation, req.OwnerApproved = StackKitLifecycleApplicationConnectorVerify, false
	req.Connector.OriginalOperationID = original.ID
	req.Connector.OriginalReceiptBase64 = receipt
	req.Connector.OriginalPlanHash = planHash
	req.Connector.ExpectedIntentRevision = intent
	req.Connector.ExpectedConnectorJobID = original.ID
	req.Connector.ReleasePin = targetPin
	target := connectorReleaseDigest(targetPin)
	// First contact after a pin change can only observe. A subsequent job
	// can maintain the key after this pin proved the exact original receipt.
	req.Connector.ObserveOnly = maintenance && projection["verified_release"] != target
	// A terminal failure must not absorb every future maintenance request.
	// Repeated reads in the same interval coalesce. An unresolved job still
	// excludes a different ID through the service operation reservation.
	identity := fmt.Sprintf("connector-read:%s:%d", original.ID, intent)
	if maintenance {
		identity += fmt.Sprintf(":%s:%d:%t", target, now.Truncate(ConnectorMaintenanceInterval).Unix(), req.Connector.ObserveOnly)
	}
	req.DurableJobID = StackKitServiceActionJobID(req.TenantID, req.OwnerID, identity)
	fingerprint := sha256.Sum256([]byte(identity + ":" + digest))
	req.ServiceActionDigest = hex.EncodeToString(fingerprint[:])
	return NormalizeStackKitLifecycleRequest(req)
}

// Only the latest signed read can attest that the current generation
// reached the private file. The original issue receipt cannot prove that.
func connectorHandedOver(evidence stackkitcommand.ApplicationConnectorEvidence) bool {
	return evidence.CurrentIssuer != nil && evidence.CurrentIssuer.Status == "active" && evidence.CurrentIssuer.HandedOver
}

// connectorCurrentExpiry is the expiry of the rotating credential the node
// holds now, or the receipt's for a revoked connector.
func connectorCurrentExpiry(evidence stackkitcommand.ApplicationConnectorEvidence, receipt stackkitcommand.ConnectorSignedReceipt) time.Time {
	if evidence.CurrentIssuer != nil {
		return evidence.CurrentIssuer.ExpiresAt.UTC()
	}
	return receipt.Result.HomeAssistantConnector.Issuer.ExpiresAt
}
