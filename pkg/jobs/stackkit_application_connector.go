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

const StackKitLifecycleApplicationHomeGraphAdopt = "application_home_graph_adopt"

func isHomeGraphLifecycleOperation(op string) bool {
	return op == StackKitLifecycleApplicationHomeGraphAdopt || op == StackKitLifecycleApplicationHomeGraphSync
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
	if req.Connector == nil ||
		req.Application != nil ||
		req.Connector.ServerID == "" ||
		req.Connector.ServerGeneration <= 0 ||
		req.ServiceID == "" ||
		req.ServiceKey != "smart-home" ||
		req.StackKitInstanceID == "" ||
		req.DurableJobID == "" ||
		req.DryRun ||
		req.Offline {
		return fmt.Errorf("connector requires exact retained service and node authority")
	}
	if err := validateConnectorProof(req); err != nil {
		return err
	}
	if err := validateConnectorHomeGraph(req); err != nil {
		return err
	}
	return validateConnectorBinding(req)
}

func validateConnectorProof(req *StackKitLifecycleRequest) error {
	if b := req.Connector; (b.OriginalOperationID != "" ||
		b.OriginalReceiptBase64 != "" ||
		b.OriginalPlanHash != "") &&
		(b.OriginalOperationID == "" ||
			len(b.OriginalReceiptBase64) > 87384 ||
			(req.Operation != StackKitLifecycleApplicationConnectorVerify &&
				!isHomeGraphLifecycleOperation(req.Operation)) ||
			b.OriginalOperationID == req.DurableJobID ||
			b.OriginalReceiptBase64 == "" ||
			b.OriginalPlanHash == "") {
		return fmt.Errorf("connector refresh requires retained original proof and distinct read identity")
	}
	if req.Connector.ObserveOnly && (req.Operation != StackKitLifecycleApplicationConnectorVerify || req.Connector.OriginalOperationID == "") {
		return fmt.Errorf("connector observation requires an enrolled verification target")
	}
	return nil
}

func validateConnectorHomeGraph(req *StackKitLifecycleRequest) error {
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
	return nil
}

func validateConnectorBinding(req *StackKitLifecycleRequest) error {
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
	if err := validateConnectorSource(head.Service, req); err != nil {
		return nil, err
	}
	if err := validateConnectorIntent(head.Service, req); err != nil {
		return nil, err
	}
	return head, nil
}

func validateConnectorIntent(service *controlplane.ServiceRuntime, req StackKitLifecycleRequest) error {
	b := req.Connector
	jobID, _ := service.Metadata["application_connector_job_id"].(string)
	if service.Metadata["application_connector_retirement"] != nil && b.Request.Connector.Action != "revoke" {
		return fmt.Errorf("the previous Home Assistant enrollment requires withdrawal")
	}
	intent := ApplicationIntentRevision(service)
	projectedRevision := connectorRevision(service.Metadata["application_connector_projection_revision"])
	projection, _ := service.Metadata["application_connector"].(map[string]any)
	ownProjection := jobID == connectorOperationID(req)
	if b.OriginalOperationID != "" {
		ownProjection = ownProjection && projection["verification_job_id"] == req.DurableJobID
	}
	if intent != b.ExpectedIntentRevision && (!ownProjection || projectedRevision <= 0 || intent != projectedRevision) {
		return fmt.Errorf("connector owner intent changed")
	}

	if jobID != b.ExpectedConnectorJobID && jobID != connectorOperationID(req) {
		return fmt.Errorf("connector projection superseded")
	}
	return nil
}

func validateConnectorSource(service *controlplane.ServiceRuntime, req StackKitLifecycleRequest) error {
	b := req.Connector
	source := b.Request.Connector.Binding
	if service.TenantID != req.TenantID ||
		service.StackID != req.StackID ||
		service.ServerID != b.ServerID ||
		!HomeAssistantComponent(service) ||
		ApplicationContainerIdentity(service) != source.ContainerID ||
		ApplicationConnectorImageDigest(service) != source.ImageDigest ||
		service.MutationLock.Locked() {
		return fmt.Errorf("connector service source or intent changed")
	}
	return nil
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
	req, err := connectorSetupRequest(original, service)
	if err != nil {
		return StackKitLifecycleRequest{}, err
	}
	projection, _ := service.Metadata["application_connector"].(map[string]any)
	intent := ApplicationIntentRevision(service)
	if err = verifyConnectorProjection(original.ID, service, req.Connector, projection, intent); err != nil {
		return StackKitLifecycleRequest{}, err
	}
	planHash, _ := original.Result["connector_plan_hash"].(string)
	digest, _ := projection["receipt_digest"].(string)
	receipt, targetPin, err := connectorRefreshReceipt(original, req, release, maintenance, planHash, digest)
	if err != nil {
		return StackKitLifecycleRequest{}, err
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

func connectorSetupRequest(original *controlplane.Job, service *controlplane.ServiceRuntime) (StackKitLifecycleRequest, error) {
	var empty StackKitLifecycleRequest
	if original == nil ||
		service == nil ||
		original.State != string(JobStateCompleted) ||
		original.TenantID != service.TenantID ||
		original.StackID != service.StackID ||
		service.MutationLock.Locked() {
		return empty, fmt.Errorf("completed connector setup unavailable")
	}
	req, err := stackKitLifecycleRequestFromJob(&Job{ID: original.ID, TargetID: original.StackID, Payload: original.Payload})
	if err != nil ||
		req.Connector == nil ||
		req.Operation != StackKitLifecycleApplicationConnector ||
		req.DurableJobID != original.ID ||
		req.ServiceID != service.ID ||
		req.Connector.Request.Connector.Action != "ensure" {
		return empty, fmt.Errorf("original owned connector setup unavailable")
	}
	return req, nil
}

func verifyConnectorProjection(originalID string, service *controlplane.ServiceRuntime, binding *ApplicationConnectorBinding, projection map[string]any, intent int64) error {
	if service.Metadata["application_connector_job_id"] != originalID ||
		projection[resultStatusField] != "active" ||
		intent <= 0 ||
		intent != connectorRevision(service.Metadata["application_connector_projection_revision"]) ||
		!HomeAssistantComponent(service) ||
		service.ServerID != binding.ServerID ||
		ApplicationContainerIdentity(service) != binding.Request.Connector.Binding.ContainerID ||
		ApplicationConnectorImageDigest(service) != binding.Request.Connector.Binding.ImageDigest {
		return fmt.Errorf("connector setup projection or owner intent changed")
	}
	return nil
}

func connectorRefreshReceipt(original *controlplane.Job, proofReq StackKitLifecycleRequest, release stackkitrelease.Release, maintenance bool, planHash, digest string) (string, *agentpb.StackKitReleasePin, error) {
	var proof agentpb.StackKitResult
	raw, _ := json.Marshal(original.Result["connector_result_proof"])
	if json.Unmarshal(raw, &proof) != nil {
		return "", nil, fmt.Errorf("original connector proof unavailable")
	}
	if read, _ := original.Result["connector_proof_read_only"].(bool); read {
		proofReq.Operation = StackKitLifecycleApplicationConnectorVerify
		proofReq.OwnerApproved = false
	}
	targetPin := grpcserver.StackKitReleasePinFor(release)
	if !maintenance && !proto.Equal(targetPin, proofReq.Connector.ReleasePin) {
		return "", nil, fmt.Errorf("home graph connector release changed")
	}
	command, err := connectorCommandForPin(proof.CommandId, proofReq, proofReq.Connector.ReleasePin, planHash)
	if err != nil {
		return "", nil, err
	}
	var receipt string
	if maintenance {
		catalog, catalogErr := release.AdvancedOperations()
		if catalogErr != nil || !catalog.ReviewedConnector() {
			return "", nil, fmt.Errorf("connector maintenance requires signed observation support")
		}
		receipt, err = stackkitcommand.RetainedApplicationConnectorReceipt(command, &proof, digest)
		if err != nil {
			return "", nil, err
		}
	} else {
		if err = stackkitcommand.ValidateResult(&proof, command); err != nil {
			return "", nil, err
		}
		evidence, _, err := stackkitcommand.ParseApplicationConnectorEvidence(command, &proof)
		if err != nil || evidence.ReceiptDigest != digest {
			return "", nil, fmt.Errorf("retained setup proof differs from canonical projection")
		}
		receipt = evidence.ReceiptBase64
	}
	return receipt, targetPin, nil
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
