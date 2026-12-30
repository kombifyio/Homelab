package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/apprecipe"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Creating an own application on a server from its desired document (StackKits
// own-application.create.review and own-application.create). The review
// resolves the images and returns what the owner decides on; the approval runs
// exactly that review once. The server's next inventory then shows the
// application as a service with its own-application actions. Before the
// approval the same document can be tried once in isolation
// (own-application.trial), which leaves nothing behind.

type ownApplicationCreationRequest struct {
	// Document is a homelab.own-application/v1, v2, v3 or v5 document. Homelab
	// fills an omitted hostname with own-<name>.<domain of the homelab>, also
	// where a setting holds the placeholder of an app recipe, and completes the
	// addresses of a v5 document (apprecipe.CompleteAddresses).
	Document json.RawMessage `json:"document"`
	// Profile is what the owner says about the application. It is stored with
	// the application once it is created and never sent to the server.
	Profile                   *jobs.OwnApplicationProfile `json:"profile,omitempty"`
	ExpectedInventoryRevision int64                       `json:"expected_inventory_revision"`
}

type ownApplicationTrialRequest struct {
	Document                  json.RawMessage `json:"document"`
	ExpectedInventoryRevision int64           `json:"expected_inventory_revision"`
}

// ownApplicationCreationExecuteRequest approves one reviewed creation. Creation
// repeats what the review answered: the review digest binds the node to the
// plan, this binds whoever approves to it.
type ownApplicationCreationExecuteRequest struct {
	ReviewDigest              string                                  `json:"review_digest"`
	Creation                  *stackkitcommand.OwnApplicationCreation `json:"creation"`
	OwnerApproved             bool                                    `json:"owner_approved"`
	ExpectedInventoryRevision int64                                   `json:"expected_inventory_revision"`
}

// maxOwnApplicationCreationApprovalBytes holds the plan of a project with every
// service: its image references, volumes, allowed targets and addresses.
const maxOwnApplicationCreationApprovalBytes = 64 << 10

type ownApplicationCreationResponse struct {
	JobID     string `json:"job_id"`
	ServerID  string `json:"server_id"`
	Name      string `json:"name"`
	Operation string `json:"operation"`
	Status    string `json:"status"`
	// Profile is what the owner gave with the document.
	Profile *jobs.OwnApplicationProfile `json:"profile,omitempty"`
	// TrialAvailable is set on a review whose document the pinned StackKits
	// release can also try in isolation.
	TrialAvailable bool           `json:"trial_available,omitempty"`
	Result         map[string]any `json:"result,omitempty"`
	Error          string         `json:"error,omitempty"`
}

// ownApplicationCreationTarget is the server an application is created on.
type ownApplicationCreationTarget struct {
	tenant, owner string
	server        *controlplane.ServerRuntime
	stack         *controlplane.Stack
	nodeRef       string
}

// ownApplicationCreationTarget loads the caller's own server and its homelab.
// Whether the server can run own applications now is admitOwnApplicationCreation.
func (h *serviceRuntimeHandlers) ownApplicationCreationTarget(e *httpx.Event) (ownApplicationCreationTarget, error) {
	var t ownApplicationCreationTarget
	owner, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return t, httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.servers.own-applications")
	if err != nil {
		return t, err
	}
	ctx := e.Request.Context()
	server, err := h.servers.GetServerRuntime(ctx, tenant, strings.TrimSpace(e.Request.PathValue("serverId")))
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return t, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the server", nil)
	}
	if err != nil || server == nil || (!isInstanceOwner && !serverRuntimeOwnedBy(*server, owner)) {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Server not found", nil)
	}
	if h.orch == nil || h.jobs == nil {
		return t, ownApplicationRefusal(e, http.StatusServiceUnavailable, "Managed service control is unavailable", "own_application_unavailable")
	}
	t = ownApplicationCreationTarget{tenant: tenant, owner: owner, server: server}
	if server.StackID == "" {
		return t, ownApplicationRefusal(e, http.StatusConflict, "The server runs no homelab yet", "own_application_server_without_homelab")
	}
	if t.stack, err = h.stacks.GetStack(ctx, tenant, server.StackID); err != nil || (!isInstanceOwner && t.stack.OwnerSubjectID != owner) {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Server not found", nil)
	}
	return t, nil
}

// ownApplicationCreationEnabled reports the owner's own_application_creation
// flag; without a flag service creation stays off.
func (h *serviceRuntimeHandlers) ownApplicationCreationEnabled(ctx context.Context, ownerID string) bool {
	if h.features == nil {
		return false
	}
	enabled, err := h.features.IsEnabled(ctx, features.OwnApplicationCreation, ownerID)
	return err == nil && enabled
}

// requireOwnApplicationCreation refuses while the owner's flag is off, before a
// request is read any further.
func (h *serviceRuntimeHandlers) requireOwnApplicationCreation(e *httpx.Event, ownerID string) error {
	if h.ownApplicationCreationEnabled(e.Request.Context(), ownerID) {
		return nil
	}
	return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Creating own applications is not available yet", map[string]any{"reason_code": "own_application_creation_disabled"})
}

// admitOwnApplicationCreation repeats, for a server, what
// validateServiceActionTarget requires of a service: the caller's operate
// right, a current and connected server, no maintenance and a release that
// runs both steps.
func (h *serviceRuntimeHandlers) admitOwnApplicationCreation(e *httpx.Event, t *ownApplicationCreationTarget, revision int64) error {
	ctx := e.Request.Context()
	// The review already sends the document to the server and is only a step
	// towards the creation, so it needs the same right.
	if err := authorizeOwnerServerOperate(ctx, h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	nodeRef, runs := jobs.RunsOwnApplications(t.stack, stringFromAnyMap(t.server.Metadata, "spec_node_id"))
	// The stored connection lags a server that stopped answering: judge it by
	// the age of its last heartbeat, as the server detail does.
	connection := t.server.ConnectionState
	if demoted, _, _, due := serverregistry.EffectiveDemotion(h.now().UTC(), *t.server); due {
		connection = string(demoted)
	}
	reachable := (connection == string(serverregistry.ConnectionConnected) || connection == string(serverregistry.ConnectionDegraded)) &&
		serverregistry.LifecycleState(t.server.LifecycleState) == serverregistry.LifecycleActive && strings.TrimSpace(t.server.WorkerID) != ""
	switch {
	case !runs:
		return ownApplicationRefusal(e, http.StatusConflict, "This server does not run own applications", "own_application_node_unsupported")
	case strings.TrimSpace(t.stack.StackKitInstanceID) == "":
		return ownApplicationRefusal(e, http.StatusConflict, "The homelab's StackKit instance identity is unavailable", "own_application_instance_unavailable")
	case revision <= 0 || revision != t.server.InventoryRevision:
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Inventory revision is stale",
			map[string]any{inventoryReasonCodeField: serviceActionReasonChanged, "current_inventory_revision": t.server.InventoryRevision})
	case !reachable:
		return ownApplicationRefusal(e, http.StatusConflict, "The server is not connected", serviceActionReasonServerOffline)
	}
	t.nodeRef = nodeRef
	if err := refuseDuringServerMaintenance(e, h.servers, t.tenant, controlplane.ServerMaintenanceScope{ServerID: t.server.ID, AgentID: t.server.WorkerID}); err != nil {
		return err
	}
	if !h.catalogDispatches(ctx, t.tenant, t.stack.ID, stackkitcommand.OwnApplicationCreateOperations()...) {
		return ownApplicationRefusal(e, http.StatusServiceUnavailable, "The pinned StackKits release does not create own applications", "own_application_release_unavailable")
	}
	return nil
}

// ownApplicationNameTaken reports a container of the server's current inventory
// that already runs under the project the new application would get.
func (h *serviceRuntimeHandlers) ownApplicationNameTaken(e *httpx.Event, t ownApplicationCreationTarget, name string) (bool, error) {
	rows, err := h.store.ListServiceRuntimes(e.Request.Context(), t.tenant, t.stack.ID, t.server.ID)
	if err != nil {
		return false, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the server's services", nil)
	}
	for i := range rows {
		if rows[i].ServerID == t.server.ID && ownApplicationNameOf(rows[i]) == name+"-"+t.nodeRef && metadataInt64(rows[i].Metadata, "inventory_revision") == t.server.InventoryRevision {
			return true, nil
		}
	}
	return false, nil
}

// creationDocument admits the caller's document and returns it as Homelab
// stores and sends it, with the hostname the homelab gives it.
func (t ownApplicationCreationTarget) creationDocument(raw json.RawMessage) (contract.Application, string, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil && fields != nil && fields["hostname"] == nil {
		var name string
		_ = json.Unmarshal(fields["name"], &name)
		if domain := jobs.StackDomainBase(t.stack.Config); domain != "" && stackkitcommand.ValidOwnApplicationName(name) {
			apprecipe.CompleteAddresses(fields, name, domain)
			raw, _ = json.Marshal(fields)
		}
	}
	// The document of an app recipe leaves its addresses open where a setting, a
	// file or a start command needs them.
	var hostname string
	_ = json.Unmarshal(fields["hostname"], &hostname)
	raw = apprecipe.FillHostnames(raw, hostname)
	application, err := stackkitcommand.AdmitOwnApplicationDocument(raw)
	if err != nil {
		return application, "", err
	}
	document, err := json.Marshal(application)
	if err == nil && apprecipe.HasPlaceholder(string(document)) {
		err = errors.New("the document names an address with " + apprecipe.HostnamePlaceholder + " or " + apprecipe.HostnameMarker("suffix") +
			" that nothing fills in: the homelab has no domain, or no route is called own-" + application.Name + "-<suffix>")
	}
	return application, string(document), err
}

// ownApplicationDocumentRefusal answers a document that is not admitted.
func ownApplicationDocumentRefusal(e *httpx.Event, err error) error {
	reason := stackkitcommand.OwnApplicationReasonDocument
	var refused *stackkitcommand.OwnApplicationDocumentError
	if errors.As(err, &refused) {
		reason = refused.ReasonCode
	}
	return httpx.BadRequest(e, "The own application document is not admitted: "+err.Error(), map[string]any{"field": "document", "reason_code": reason})
}

// tryOwnApplication enqueues the trial of a document: the server starts it once
// in isolation and removes everything again. It needs the same rights as the
// review and no approval.
func (h *serviceRuntimeHandlers) tryOwnApplication(e *httpx.Event) error {
	t, err := h.ownApplicationCreationTarget(e)
	if err != nil {
		return err
	}
	if err := h.requireOwnApplicationCreation(e, t.owner); err != nil {
		return err
	}
	var r ownApplicationTrialRequest
	key, err := decodeBoundedOwnApplicationBody(e, &r, 2*stackkitcommand.MaxOwnApplicationDocumentBytes)
	if err != nil {
		return err
	}
	application, document, err := t.creationDocument(r.Document)
	if err != nil {
		return ownApplicationDocumentRefusal(e, err)
	}
	request := jobs.OwnApplicationRequest{Name: application.Name, Step: stackkitcommand.OwnApplicationTrial, ServerID: t.server.ID, Document: document}
	return h.enqueueOwnApplicationCreation(e, t, key, r.ExpectedInventoryRevision, request, []string{document})
}

// admitDuringTrial refuses a step while a trial runs on the server: the server
// takes one change at a time, so the step would only wait for its end.
func (h *serviceRuntimeHandlers) admitDuringTrial(e *httpx.Event, t ownApplicationCreationTarget) error {
	running, err := h.activeServiceActionJob(e.Request.Context(), t.tenant, t.stack.ID, jobs.OwnApplicationTrialSubject(t.server.ID), "")
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
	}
	if err == nil && running != "" {
		return ownApplicationRefusal(e, http.StatusConflict, "A trial is running on this server; repeat the call once it ended", "own_application_trial_running")
	}
	return nil
}

// reviewOwnApplicationCreation enqueues the dry run of a new own application.
func (h *serviceRuntimeHandlers) reviewOwnApplicationCreation(e *httpx.Event) error {
	t, err := h.ownApplicationCreationTarget(e)
	if err != nil {
		return err
	}
	if err := h.requireOwnApplicationCreation(e, t.owner); err != nil {
		return err
	}
	var r ownApplicationCreationRequest
	key, err := decodeBoundedOwnApplicationBody(e, &r, 2*stackkitcommand.MaxOwnApplicationDocumentBytes+maxOwnApplicationProfileBody)
	if err != nil {
		return err
	}
	application, document, err := t.creationDocument(r.Document)
	if err != nil {
		return ownApplicationDocumentRefusal(e, err)
	}
	request := jobs.OwnApplicationRequest{Name: application.Name, Step: stackkitcommand.OwnApplicationCreateReview, ServerID: t.server.ID, Document: document}
	fingerprint := []string{document}
	if r.Profile != nil {
		profile, err := r.Profile.Normalize()
		if err != nil {
			return ownApplicationProfileRefusal(e, err)
		}
		if !profile.Empty() {
			encoded, _ := json.Marshal(profile)
			request.Profile, fingerprint = &profile, append(fingerprint, string(encoded))
		}
	}
	return h.enqueueOwnApplicationCreation(e, t, key, r.ExpectedInventoryRevision, request, fingerprint)
}

// executeOwnApplicationCreation approves one completed creation review: the
// document and the images it resolved are created, once. The approval repeats
// the plan it approves; one that differs in anything is refused.
func (h *serviceRuntimeHandlers) executeOwnApplicationCreation(e *httpx.Event) error {
	t, err := h.ownApplicationCreationTarget(e)
	if err != nil {
		return err
	}
	if err := h.requireOwnApplicationCreation(e, t.owner); err != nil {
		return err
	}
	var r ownApplicationCreationExecuteRequest
	if _, err = decodeBoundedOwnApplicationBody(e, &r, maxOwnApplicationCreationApprovalBytes); err != nil {
		return err
	}
	if !r.OwnerApproved || r.ReviewDigest == "" || r.Creation == nil {
		return httpx.BadRequest(e, "The creation requires the reviewed digest, the reviewed creation and Owner approval", nil)
	}
	review, reviewed, answer, err := h.ownApplicationCreationJob(e, t)
	if err != nil {
		return err
	}
	if reviewed.Step != stackkitcommand.OwnApplicationCreateReview || answer.Creation == nil {
		return ownApplicationRefusal(e, http.StatusConflict, "The job is not a reviewed creation", "own_application_review_mismatch")
	}
	if err := h.requireRetainedReview(e, review, answer, r.ReviewDigest); err != nil {
		return err
	}
	if fields := r.Creation.DiffersFrom(*answer.Creation); len(fields) != 0 {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The approved creation differs from the retained review in "+strings.Join(fields, ", "),
			map[string]any{"reason_code": "own_application_review_mismatch", "fields": fields})
	}
	// Opening an address to people outside the household is the owner's own
	// decision (D-2026-11-20-06), never one an agent states for them.
	if answer.Creation.OpenToEveryone() && agentOriginated(e.Request.Context()) {
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "This application would be open to everyone on the internet without a sign-in; only the owner approves that, in their own session",
			map[string]any{"reason_code": terminalReasonOwnerSessionRequired})
	}
	request := jobs.OwnApplicationRequest{
		Name: reviewed.Name, Step: stackkitcommand.OwnApplicationCreate, ServerID: t.server.ID, Document: reviewed.Document,
		ResolvedImage: answer.Creation.ResolvedImage, ResolvedImages: answer.Creation.ResolvedImages, ReviewDigest: answer.ReviewDigest, ReviewJobID: review.ID,
		Profile: reviewed.Profile,
	}
	// Single-use, as every own-application review: see executeOwnApplicationOperation.
	return h.enqueueOwnApplicationCreation(e, t, "own-application-execute:"+review.ID, r.ExpectedInventoryRevision, request, []string{"execute", review.ID, r.ReviewDigest})
}

// enqueueOwnApplicationCreation queues a step that takes a document: the trial,
// the review or the creation.
func (h *serviceRuntimeHandlers) enqueueOwnApplicationCreation(e *httpx.Event, t ownApplicationCreationTarget, key string, revision int64, request jobs.OwnApplicationRequest, fingerprint []string) error {
	subject := request.DocumentSubject()
	digest := sha256.Sum256([]byte(strings.Join(append([]string{t.tenant, subject, request.Step, strconv.FormatInt(revision, 10)}, fingerprint...), "\x00")))
	lifecycle := jobs.StackKitLifecycleRequest{
		StackID: t.stack.ID, StackKitInstanceID: t.stack.StackKitInstanceID, TenantID: t.tenant, OwnerID: t.owner,
		Operation: jobs.StackKitLifecycleOwnApplication, OwnerApproved: request.Step == stackkitcommand.OwnApplicationCreate, ServiceID: subject,
		DurableJobID: jobs.StackKitServiceActionJobID(t.tenant, t.owner, key), ServiceActionDigest: hex.EncodeToString(digest[:]),
		OwnApplication: &request,
	}
	accepted := func(jobID, status string) error {
		return httpx.Success(e, http.StatusAccepted, ownApplicationCreationResponse{
			JobID: jobID, ServerID: t.server.ID, Name: request.Name, Operation: "own-application." + request.Step, Status: status, Profile: request.Profile,
		})
	}
	existing, err := h.replayedServiceJob(e, t.tenant, lifecycle)
	if err != nil {
		return err
	}
	if existing != nil {
		return accepted(existing.ID, serviceActionJobStatus(existing.State))
	}
	if err := h.admitOwnApplicationCreation(e, &t, revision); err != nil {
		return err
	}
	if request.Step == stackkitcommand.OwnApplicationTrial && !h.catalogDispatches(e.Request.Context(), t.tenant, t.stack.ID, stackkitcommand.OwnApplicationTrialOperation) {
		return ownApplicationRefusal(e, http.StatusServiceUnavailable, "The pinned StackKits release does not try own applications", "own_application_trial_unavailable")
	}
	if err := h.admitDuringTrial(e, t); err != nil {
		return err
	}
	if taken, err := h.ownApplicationNameTaken(e, t, request.Name); err != nil {
		return err
	} else if taken {
		return ownApplicationRefusal(e, http.StatusConflict, "The server already runs an own application of this name", "own_application_name_in_use")
	}
	lifecycle.AgentID, request.NodeRef = t.server.WorkerID, t.nodeRef
	jobID, status, err := h.reserveServiceJob(e, t.tenant, t.stack.ID, serviceJobSubject{id: subject, serverID: t.server.ID, controlKey: "own-" + request.Name, cards: true}, lifecycle)
	if err != nil {
		return err
	}
	return accepted(jobID, status)
}

// ownApplicationCreationJob reads the trial or creation job of the path with
// the request it carried. The job names its application, so its subject is
// checked against this server and, for a creation, that name.
func (h *serviceRuntimeHandlers) ownApplicationCreationJob(e *httpx.Event, t ownApplicationCreationTarget) (*controlplane.Job, jobs.OwnApplicationRequest, stackkitcommand.OwnApplicationResult, error) {
	var request jobs.OwnApplicationRequest
	var answer stackkitcommand.OwnApplicationResult
	jobID := strings.TrimSpace(e.Request.PathValue("jobId"))
	job, err := h.jobWithPayload(e.Request.Context(), t.tenant, jobID)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return nil, request, answer, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the own application operation", nil)
	}
	if err == nil {
		encoded, _ := json.Marshal(job.Payload["own_application"])
		_ = json.Unmarshal(encoded, &request)
	}
	if !stackkitcommand.OwnApplicationStepTakesDocument(request.Step) {
		return nil, request, answer, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Own application operation not found", nil)
	}
	request.ServerID = t.server.ID
	job, answer, err = h.ownApplicationJob(e, t.tenant, t.owner, t.stack.ID, request.DocumentSubject(), jobID)
	return job, request, answer, err
}

// readOwnApplicationCreation returns one trial, review or creation job: its
// status, the node's outcome and reason code and, for a review, what the owner
// decides on.
func (h *serviceRuntimeHandlers) readOwnApplicationCreation(e *httpx.Event) error {
	t, err := h.ownApplicationCreationTarget(e)
	if err != nil {
		return err
	}
	job, request, _, err := h.ownApplicationCreationJob(e, t)
	if err != nil {
		return err
	}
	result, errorCode := ownApplicationJobAnswer(job)
	return httpx.Success(e, http.StatusOK, ownApplicationCreationResponse{
		JobID: job.ID, ServerID: t.server.ID, Name: request.Name, Operation: "own-application." + request.Step,
		Status: serviceActionJobStatus(job.State), Profile: request.Profile, Result: result, Error: errorCode,
		TrialAvailable: request.Step == stackkitcommand.OwnApplicationCreateReview &&
			h.catalogDispatches(e.Request.Context(), t.tenant, t.stack.ID, stackkitcommand.OwnApplicationTrialOperation),
	})
}
