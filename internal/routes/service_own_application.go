package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"

	ownapp "github.com/kombifyio/homelab/internal/ownapplication"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Own-application lifecycle of an application StackKits runs as an own
// application, adopted with "Stack it" or created (StackKits own-application.*,
// docs/OWN_APPLICATIONS.md "Managed nodes"). Every mutation is two steps: a
// dry run returns the review digest, and the owner approves exactly that
// review; the job then issues the own-application.lifecycle capability for
// this application, action, operation and review digest. Status, logs and
// backup need no review.
const serviceActionOwnApplication = "own_application"

// ownApplicationReviewLifetime bounds how long a completed dry run may be
// approved: the capability it leads to lives at most as long.
const ownApplicationReviewLifetime = 15 * time.Minute

// Own-application actions a row advertises in own_application.actions.
const (
	ownAppActionStatus             = "status"
	ownAppActionLogs               = "logs"
	ownAppActionBackup             = "backup"
	ownAppActionStart              = "start"
	ownAppActionStop               = "stop"
	ownAppActionRestart            = "restart"
	ownAppActionUpdate             = "update"
	ownAppActionRollback           = "rollback"
	ownAppActionRemove             = "remove"
	ownAppActionCheckpointRollback = "checkpoint_rollback"
	ownAppActionCheckpointDiscard  = "checkpoint_discard"
)

// serviceOwnApplication marks a container StackKits runs as an own
// application. Its Compose project is stackkit-own-<name>-<node>; the name is
// resolved with the stack's node, never guessed from the project.
type serviceOwnApplication struct {
	ProjectRef         string                          `json:"project_ref"`
	Name               string                          `json:"name,omitempty"`
	Actions            []string                        `json:"actions"`
	ReasonCode         string                          `json:"reason_code,omitempty"`
	Status             *jobs.OwnApplicationStatus      `json:"status,omitempty"`
	IntegrationOptions *jobs.StackItIntegrationOptions `json:"integration_options,omitempty"`
	// Profile is what the owner said about the application, ProfileDefaults
	// what the catalog provides where the profile says nothing.
	Profile         *jobs.OwnApplicationProfile `json:"profile,omitempty"`
	ProfileDefaults *jobs.OwnApplicationProfile `json:"profile_defaults,omitempty"`
	// Security and Monitoring are the results of the two optional Stack it
	// integrations, set only while the single resolver resolves the row to a
	// stacked application whose owner chose them.
	Security   *ownApplicationSecurity      `json:"security,omitempty"`
	Monitoring *jobs.MonitoringRegistration `json:"monitoring,omitempty"`
	// entry marks the container the node's record names as the one people open.
	entry bool
}

type ownApplicationNamesKey struct{}
type ownApplicationAdoptionsKey struct{}

// withOwnApplicationNames carries the Stack it adoption records and names of
// every stack in rows, so read projections and version/CVE evaluators resolve
// an own application's name, source_image and integration_options without
// guessing where its name ends and its node reference begins.
func withOwnApplicationNames(ctx context.Context, rows []controlplane.ServiceRuntime) context.Context {
	names := map[string][]string{}
	adoptions := map[string][]jobs.OwnApplicationAdoption{}
	for i := range rows {
		if record, ok := jobs.ReadOwnApplicationAdoption(&rows[i]); ok && (record.State == "stacked" || record.State == "released") {
			if !slices.Contains(names[rows[i].StackID], record.Name) {
				names[rows[i].StackID] = append(names[rows[i].StackID], record.Name)
			}
			adoptions[rows[i].StackID] = append(adoptions[rows[i].StackID], record)
		}
	}
	ctx = context.WithValue(ctx, ownApplicationNamesKey{}, names)
	return context.WithValue(ctx, ownApplicationAdoptionsKey{}, adoptions)
}

func ownApplicationAdoptionsFrom(ctx context.Context, stackID string) ([]jobs.OwnApplicationAdoption, bool) {
	adoptions, ok := ctx.Value(ownApplicationAdoptionsKey{}).(map[string][]jobs.OwnApplicationAdoption)
	if !ok {
		return nil, false
	}
	return adoptions[stackID], true
}

// ownApplicationAdoptionFor is the Stack it record of exactly the application
// the row runs; an own application created on the server has none.
func (h *serviceRuntimeHandlers) ownApplicationAdoptionFor(ctx context.Context, service controlplane.ServiceRuntime) (jobs.OwnApplicationAdoption, bool) {
	if ownApplicationNameOf(service) == "" {
		return jobs.OwnApplicationAdoption{}, false
	}
	ctx = h.ownApplicationRecords(ctx, service)
	name := h.ownApplicationNameFor(ctx, service)
	records, _ := ownApplicationAdoptionsFrom(ctx, service.StackID)
	for _, record := range records {
		if name != "" && record.Name == name {
			return record, true
		}
	}
	return jobs.OwnApplicationAdoption{}, false
}

// ownApplicationRecords returns ctx with the Stack it records of the row's
// stack, read once when the caller carries none.
func (h *serviceRuntimeHandlers) ownApplicationRecords(ctx context.Context, service controlplane.ServiceRuntime) context.Context {
	if _, ok := ownApplicationNamesFrom(ctx, service.StackID); ok || h.store == nil {
		return ctx
	}
	rows, err := h.store.ListServiceRuntimes(ctx, service.TenantID, service.StackID, "")
	if err != nil {
		return ctx
	}
	return withOwnApplicationNames(ctx, rows)
}

func (h *serviceRuntimeHandlers) ownApplicationIntegrationOptions(ctx context.Context, service controlplane.ServiceRuntime) *jobs.StackItIntegrationOptions {
	if status, ok := jobs.ReadOwnApplicationStatus(&service); ok && status.IntegrationOptions != nil {
		return status.IntegrationOptions
	}
	if record, ok := h.ownApplicationAdoptionFor(ctx, service); ok && record.IntegrationOptions != nil {
		return record.IntegrationOptions
	}
	return nil
}

// ownApplicationSourceImage is the published image of an own application's
// container: by the node's signed status, else by its Stack it record.
func (h *serviceRuntimeHandlers) ownApplicationSourceImage(ctx context.Context, service controlplane.ServiceRuntime) string {
	image := jobs.OwnApplicationImage(service)
	if appcatalog.ParseImage(image).Tag != "" {
		return image
	}
	if record, ok := h.ownApplicationAdoptionFor(ctx, service); ok {
		composeService := stringMapFromAny(service.Metadata["runtime_identity"])["service"]
		if source := firstNonEmptyString(record.SourceImages[composeService], record.SourceImage); source != "" {
			return source
		}
	}
	return firstNonEmptyString(image, stringFromAnyMap(service.Metadata, "image"))
}

// ownApplicationUpdatedPart is the container a tag update of this row replaces,
// empty for an application of one container. StackKits updates the containers of
// a homelab.own-application/v5 document one by one and those of an earlier
// project through its document only; reason says why this row has no update.
func (h *serviceRuntimeHandlers) ownApplicationUpdatedPart(ctx context.Context, service controlplane.ServiceRuntime) (part, reason string) {
	status, ok := jobs.ReadOwnApplicationStatus(&service)
	if !ok || len(status.SourceImages) == 0 {
		return "", ""
	}
	part = jobs.OwnApplicationRowService(service)
	switch {
	case status.DocumentVersion != contract.APIVersionV5:
		return "", "project_unsupported"
	case status.SourceImages[part] == "":
		return "", "service_unknown"
	}
	if catalog, err := h.pinnedCatalog(ctx, service.TenantID, service.StackID); err != nil || !catalog.UpdatesOwnApplicationService() {
		return "", "own_application_release_unavailable"
	}
	return part, ""
}

func ownApplicationNamesFrom(ctx context.Context, stackID string) ([]string, bool) {
	names, ok := ctx.Value(ownApplicationNamesKey{}).(map[string][]string)
	if !ok {
		return nil, false
	}
	return names[stackID], true
}

// resolveOwnApplicationName picks the adopted name whose project the row runs
// (stackkit-own-<name>-<node>); the longest match wins, none resolves to "".
func resolveOwnApplicationName(projectSuffix string, names []string) string {
	resolved := ""
	for _, name := range names {
		if strings.HasPrefix(projectSuffix, name+"-") && len(name) > len(resolved) {
			resolved = name
		}
	}
	return resolved
}

// ownApplicationNameFor resolves an own application row's name. StackKits runs
// it as project stackkit-own-<name>-<node>, so the stack's own-application node
// makes the name exact, for an application adopted with Stack it and for one
// created on the server alike. Without that node the name stays unknown: a
// guess could hand "wiki-db" the actions of "wiki". Only a read projection
// without a stack store falls back to the Stack it records in ctx.
func (h *serviceRuntimeHandlers) ownApplicationNameFor(ctx context.Context, service controlplane.ServiceRuntime) string {
	suffix := ownApplicationNameOf(service)
	if suffix == "" {
		return ""
	}
	if h.stacks == nil {
		names, _ := ownApplicationNamesFrom(ctx, service.StackID)
		return resolveOwnApplicationName(suffix, names)
	}
	node := h.resolverFor(ctx).load(ctx, service.TenantID, service.StackID)
	name, exact := strings.CutSuffix(suffix, "-"+node.nodeRef)
	if !node.ok || !exact || !stackkitcommand.ValidOwnApplicationName(name) {
		return ""
	}
	return name
}

// ownApplicationProjection is the read model of an own application row and
// the actions it admits now. Enforcement repeats every condition.
func (h *serviceRuntimeHandlers) ownApplicationProjection(ctx context.Context, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, observedState string) *serviceOwnApplication {
	suffix := ownApplicationNameOf(service)
	if suffix == "" {
		return nil
	}
	out := &serviceOwnApplication{ProjectRef: ownApplicationProjectPrefix + suffix, Actions: []string{}}
	if status, ok := jobs.ReadOwnApplicationStatus(&service); ok {
		out.Status = &status
		out.entry = status.EntryService != "" && jobs.OwnApplicationEntryRow(service)
	}
	out.Name = h.ownApplicationNameFor(ctx, service)
	out.IntegrationOptions = h.ownApplicationIntegrationOptions(ctx, service)
	if profile, ok := jobs.ReadOwnApplicationProfile(&service); ok {
		out.Profile = &profile
	}
	out.ProfileDefaults = ownApplicationProfileDefaults(service)
	out.Security, out.Monitoring = h.optionalIntegrationResults(ctx, service)
	switch {
	case out.Name == "":
		out.ReasonCode = "own_application_not_stacked"
	case server == nil || (server.ConnectionState != string(serverregistry.ConnectionConnected) && server.ConnectionState != string(serverregistry.ConnectionDegraded)):
		out.ReasonCode = "own_application_guard_unavailable"
	case !h.catalogDispatches(ctx, service.TenantID, service.StackID, stackkitcommand.OwnApplicationOperations()...):
		out.ReasonCode = "own_application_release_unavailable"
	}
	if out.ReasonCode != "" {
		return out
	}
	out.Actions = append(out.Actions, ownAppActionStatus, ownAppActionLogs)
	if service.MutationLock.Locked() || len(serviceGroupLockSources(service)) != 0 {
		out.ReasonCode = "service_locked"
		return out
	}
	state := observedState
	if out.Status != nil && out.Status.State != "" {
		state = out.Status.State
	}
	switch state {
	case "running":
		out.Actions = append(out.Actions, ownAppActionStop, ownAppActionRestart)
		if _, reason := h.ownApplicationUpdatedPart(ctx, service); reason == "" {
			out.Actions = append(out.Actions, ownAppActionUpdate)
		}
	case "stopped", "exited":
		out.Actions = append(out.Actions, ownAppActionStart)
	}
	out.Actions = append(out.Actions, ownAppActionRollback, ownAppActionBackup, ownAppActionRemove)
	if out.Status != nil && out.Status.Checkpoint != nil {
		switch out.Status.Checkpoint.State {
		case "retained", "kept":
			out.Actions = append(out.Actions, ownAppActionCheckpointRollback, ownAppActionCheckpointDiscard)
		case "restored":
			out.Actions = append(out.Actions, ownAppActionCheckpointDiscard)
		}
	}
	return out
}

// ownApplicationOperationRequest asks for one read, dry run or backup.
type ownApplicationOperationRequest struct {
	Operation                 string `json:"operation"`
	Action                    string `json:"action,omitempty"`
	ImageTag                  string `json:"image_tag,omitempty"`
	AllowMajor                bool   `json:"allow_major,omitempty"`
	Checkpoint                string `json:"checkpoint,omitempty"`
	OwnerApproved             bool   `json:"owner_approved,omitempty"`
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
}

// ownApplicationExecuteRequest approves exactly one reviewed dry run. Action
// names the change it runs, so the approval says what it approves.
type ownApplicationExecuteRequest struct {
	Action                    string `json:"action"`
	ReviewDigest              string `json:"review_digest"`
	OwnerApproved             bool   `json:"owner_approved"`
	ExpectedInventoryRevision int64  `json:"expected_inventory_revision"`
}

type ownApplicationOperationResponse struct {
	JobID     string         `json:"job_id"`
	ServiceID string         `json:"service_id"`
	Operation string         `json:"operation"`
	Status    string         `json:"status"`
	Result    map[string]any `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
}

type ownApplicationTarget struct {
	tenant, owner string
	service       *controlplane.ServiceRuntime
	stack         *controlplane.Stack
	name          string
}

func ownApplicationRefusal(e *httpx.Event, status int, message, reason string) error {
	code := ksapi.ErrCodeConflict
	if status == http.StatusServiceUnavailable {
		code = ksapi.ErrCodeUnavailable
	}
	// The lookups hand this to their caller, which must stop there.
	return httpx.Reject(e, status, code, message, map[string]any{"reason_code": reason})
}

func (h *serviceRuntimeHandlers) ownApplicationTarget(e *httpx.Event) (ownApplicationTarget, error) {
	var t ownApplicationTarget
	owner, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return t, httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.services.own-application")
	if err != nil {
		return t, err
	}
	service, err := h.loadServiceRuntime(e.Request.Context(), tenant, e.Request.PathValue("serviceId"))
	if err != nil {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Service not found", nil)
	}
	stack, err := h.stacks.GetStack(e.Request.Context(), tenant, service.StackID)
	if err != nil || (!isInstanceOwner && stack.OwnerSubjectID != owner) {
		return t, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Service not found", nil)
	}
	name := h.ownApplicationNameFor(e.Request.Context(), *service)
	if name == "" {
		return t, ownApplicationRefusal(e, http.StatusConflict, "The own application of this service is not known to Homelab", "own_application_not_stacked")
	}
	if h.orch == nil || h.jobs == nil {
		return t, ownApplicationRefusal(e, http.StatusServiceUnavailable, "Managed service control is unavailable", "own_application_unavailable")
	}
	return ownApplicationTarget{tenant: tenant, owner: owner, service: service, stack: stack, name: name}, nil
}

func decodeOwnApplicationBody(e *httpx.Event, into any) (string, error) {
	return decodeBoundedOwnApplicationBody(e, into, 4097)
}

func decodeBoundedOwnApplicationBody(e *httpx.Event, into any, limit int64) (string, error) {
	key := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		return key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "A bounded Idempotency-Key is required", nil)
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, limit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(into) != nil {
		return key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid own application request", nil)
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return key, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "One own application request document is required", nil)
	}
	return key, nil
}

// ownApplicationSteps maps the request operation to the catalog step.
var ownApplicationReadSteps = map[string]string{
	"status": stackkitcommand.OwnApplicationStatus, "logs": stackkitcommand.OwnApplicationLogs, "backup": stackkitcommand.OwnApplicationBackup,
	"review": stackkitcommand.OwnApplicationReview, "update_review": stackkitcommand.OwnApplicationUpdateReview,
	"checkpoint_rollback_review": stackkitcommand.OwnApplicationCheckpointRollbackReview, "checkpoint_discard_review": stackkitcommand.OwnApplicationCheckpointDiscardReview,
}

// startOwnApplicationOperation enqueues status, logs, a backup or the dry run
// of a mutation.
func (h *serviceRuntimeHandlers) startOwnApplicationOperation(e *httpx.Event) error {
	t, err := h.ownApplicationTarget(e)
	if err != nil {
		return err
	}
	var r ownApplicationOperationRequest
	key, err := decodeOwnApplicationBody(e, &r)
	if err != nil {
		return err
	}
	step, known := ownApplicationReadSteps[strings.TrimSpace(r.Operation)]
	r.Action, r.ImageTag, r.Checkpoint = strings.TrimSpace(r.Action), strings.TrimSpace(r.ImageTag), strings.TrimSpace(r.Checkpoint)
	switch {
	case !known:
		return httpx.BadRequest(e, "operation must be status, logs, backup, review, update_review, checkpoint_rollback_review or checkpoint_discard_review", nil)
	case (step == stackkitcommand.OwnApplicationReview) != (r.Action != "") || (r.Action != "" && !slices.Contains([]string{"start", "stop", "restart", "rollback", "remove"}, r.Action)):
		return httpx.BadRequest(e, "review names exactly one of start, stop, restart, rollback or remove", nil)
	case (step == stackkitcommand.OwnApplicationUpdateReview) != (r.ImageTag != "") || (r.ImageTag != "" && !stackkitcommand.ValidOwnApplicationImageTag(r.ImageTag)) || (r.AllowMajor && step != stackkitcommand.OwnApplicationUpdateReview):
		return httpx.BadRequest(e, "update_review names exactly one version tag", nil)
	case (step == stackkitcommand.OwnApplicationCheckpointRollbackReview || step == stackkitcommand.OwnApplicationCheckpointDiscardReview) != (r.Checkpoint != "") || (r.Checkpoint != "" && !stackkitcommand.ValidOwnApplicationOperationID(r.Checkpoint)):
		return httpx.BadRequest(e, "checkpoint reviews name exactly the checkpoint operation ID", nil)
	case (step == stackkitcommand.OwnApplicationBackup) != r.OwnerApproved:
		return httpx.BadRequest(e, "a backup, and only a backup, carries Owner approval here", nil)
	}
	request := jobs.OwnApplicationRequest{Name: t.name, Step: step, ServerID: t.service.ServerID, Action: r.Action, ImageTag: r.ImageTag, AllowMajor: r.AllowMajor, Checkpoint: r.Checkpoint}
	if step == stackkitcommand.OwnApplicationUpdateReview {
		reason := ""
		if request.Service, reason = h.ownApplicationUpdatedPart(e.Request.Context(), *t.service); reason != "" {
			return ownApplicationRefusal(e, http.StatusConflict, "This container of the own application has no version update of its own", reason)
		}
	}
	fingerprint := []string{r.Operation, r.Action, r.ImageTag, strconv.FormatBool(r.AllowMajor), r.Checkpoint, strconv.FormatBool(r.OwnerApproved)}
	return h.enqueueOwnApplication(e, t, key, r.ExpectedInventoryRevision, r.OwnerApproved, request, fingerprint)
}

// executeOwnApplicationOperation approves one completed dry run: the step it
// reviewed runs with exactly its review digest and inputs.
func (h *serviceRuntimeHandlers) executeOwnApplicationOperation(e *httpx.Event) error {
	t, err := h.ownApplicationTarget(e)
	if err != nil {
		return err
	}
	var r ownApplicationExecuteRequest
	_, err = decodeOwnApplicationBody(e, &r)
	if err != nil {
		return err
	}
	if !r.OwnerApproved || r.ReviewDigest == "" || r.Action == "" {
		return httpx.BadRequest(e, "Execution requires the reviewed action, its digest and Owner approval", nil)
	}
	review, answer, err := h.loadOwnApplicationJob(e, t, e.Request.PathValue("jobId"))
	if err != nil {
		return err
	}
	var reviewed jobs.OwnApplicationRequest
	encoded, _ := json.Marshal(review.Payload["own_application"])
	if json.Unmarshal(encoded, &reviewed) != nil || reviewed.Name != t.name {
		return ownApplicationRefusal(e, http.StatusConflict, "The review belongs to another application", "own_application_review_mismatch")
	}
	if err := h.requireRetainedReview(e, review, answer, r.ReviewDigest); err != nil {
		return err
	}
	step := ""
	request := jobs.OwnApplicationRequest{Name: t.name, ServerID: t.service.ServerID, ReviewDigest: answer.ReviewDigest, ReviewJobID: review.ID}
	switch reviewed.Step {
	case stackkitcommand.OwnApplicationReview:
		step = reviewed.Action
	case stackkitcommand.OwnApplicationUpdateReview:
		if answer.Target == nil || answer.Target.ResolvedImage == "" {
			return ownApplicationRefusal(e, http.StatusConflict, "The update review resolved no image", "own_application_review_mismatch")
		}
		step = stackkitcommand.OwnApplicationUpdate
		request.ImageTag, request.Service, request.ResolvedImage = reviewed.ImageTag, reviewed.Service, answer.Target.ResolvedImage
		request.AllowMajor = reviewed.AllowMajor || answer.AllowMajor
		if server, serverErr := h.servers.GetServerRuntime(e.Request.Context(), t.tenant, t.service.ServerID); serverErr == nil {
			request.SecurityUpdate = h.serviceVersionFor(e.Request.Context(), *t.service, server, false).fixesVulnerability(request.ImageTag)
		}
	case stackkitcommand.OwnApplicationCheckpointRollbackReview:
		step, request.Checkpoint = stackkitcommand.OwnApplicationCheckpointRollback, reviewed.Checkpoint
	case stackkitcommand.OwnApplicationCheckpointDiscardReview:
		step, request.Checkpoint = stackkitcommand.OwnApplicationCheckpointDiscard, reviewed.Checkpoint
	}
	if !stackkitcommand.OwnApplicationStepExecutes(step) {
		return ownApplicationRefusal(e, http.StatusConflict, "The job is not a reviewable dry run", "own_application_review_mismatch")
	}
	if r.Action != ownApplicationActionOf(step) {
		return ownApplicationRefusal(e, http.StatusConflict, "The approved action differs from the reviewed one", "own_application_review_mismatch")
	}
	request.Step = step
	// A review is single-use: its execution's durable identity derives from
	// the review job, not the request key, so any later execute of the same
	// review replays that one execution and never runs a second.
	return h.enqueueOwnApplication(e, t, "own-application-execute:"+review.ID, r.ExpectedInventoryRevision, true, request, []string{"execute", review.ID, r.ReviewDigest})
}

// ownApplicationActionOf is the name a step has in a request: the catalog step
// with an underscore, as the operations that review it.
func ownApplicationActionOf(step string) string { return strings.ReplaceAll(step, "-", "_") }

// requireRetainedReview refuses an approval of anything but the completed dry
// run Homelab holds, at most ownApplicationReviewLifetime after it ended.
func (h *serviceRuntimeHandlers) requireRetainedReview(e *httpx.Event, review *controlplane.Job, answer stackkitcommand.OwnApplicationResult, digest string) error {
	if review.State != "completed" || answer.Outcome != "reviewed" || answer.ReviewDigest == "" || answer.ReviewDigest != digest {
		return ownApplicationRefusal(e, http.StatusConflict, "Reviewed digest differs from the retained review", "own_application_review_mismatch")
	}
	reviewedAt := review.UpdatedAt
	if review.CompletedAt != nil {
		reviewedAt = *review.CompletedAt
	}
	if h.now().Sub(reviewedAt) > ownApplicationReviewLifetime {
		return ownApplicationRefusal(e, http.StatusConflict, "The review has expired; review again", "own_application_review_expired")
	}
	return nil
}

func (h *serviceRuntimeHandlers) enqueueOwnApplication(e *httpx.Event, t ownApplicationTarget, key string, revision int64, approved bool, request jobs.OwnApplicationRequest, fingerprint []string) error {
	read := stackkitcommand.OwnApplicationStepRead(request.Step)
	digest := sha256.Sum256([]byte(strings.Join(append([]string{t.tenant, t.service.ID, serviceActionOwnApplication, strconv.FormatInt(revision, 10)}, fingerprint...), "\x00")))
	lifecycle := jobs.StackKitLifecycleRequest{
		StackID: t.stack.ID, StackKitInstanceID: t.stack.StackKitInstanceID, TenantID: t.tenant, OwnerID: t.owner,
		Operation: jobs.StackKitLifecycleOwnApplication, OwnerApproved: approved, ServiceID: t.service.ID,
		DurableJobID: jobs.StackKitServiceActionJobID(t.tenant, t.owner, key), ServiceActionDigest: hex.EncodeToString(digest[:]),
		OwnApplication: &request,
	}
	if replayed, replayErr := h.replayServiceAction(e, t.tenant, t.service, serviceActionOwnApplication, lifecycle); replayed || replayErr != nil {
		return replayErr
	}
	if !read {
		authorize := authorizeOwnerServerOperate
		if request.WithoutPlan() {
			authorize = authorizeOwnerServerWithoutPlan
		}
		if err := authorize(e.Request.Context(), h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.service.ServerID); err != nil {
			return writeInventoryHTTPError(e, err)
		}
		if t.service.MutationLock.Locked() || len(serviceGroupLockSources(*t.service)) != 0 {
			return ownApplicationRefusal(e, http.StatusConflict, "Service is locked", "service_locked")
		}
	}
	target, err := h.validateServiceActionTarget(e, t.tenant, t.service, t.stack, serviceActionRequest{Action: serviceActionOwnApplication, ExpectedInventoryRevision: revision})
	if err != nil {
		return err
	}
	if err := refuseDuringServerMaintenance(e, h.servers, t.tenant, controlplane.ServerMaintenanceScope{ServerID: target.server.ID, AgentID: target.server.WorkerID}); err != nil {
		return err
	}
	dispatchable := h.catalogDispatches(e.Request.Context(), t.tenant, t.stack.ID, "own-application."+request.Step)
	if !dispatchable && request.Step == stackkitcommand.OwnApplicationRemove {
		dispatchable = h.catalogDispatches(e.Request.Context(), t.tenant, t.stack.ID, "own-application."+stackkitcommand.OwnApplicationReview)
	}
	if !dispatchable {
		return ownApplicationRefusal(e, http.StatusServiceUnavailable, "The pinned StackKits release does not run this own application operation", "own_application_release_unavailable")
	}
	lifecycle.AgentID, lifecycle.StackKit = target.server.WorkerID, target.stackKit
	return h.enqueueServiceAction(e, t.tenant, t.stack.ID, t.service, serviceActionOwnApplication, lifecycle)
}

func (h *serviceRuntimeHandlers) loadOwnApplicationJob(e *httpx.Event, t ownApplicationTarget, jobID string) (*controlplane.Job, stackkitcommand.OwnApplicationResult, error) {
	return h.ownApplicationJob(e, t.tenant, t.owner, t.stack.ID, t.service.ID, jobID)
}

// ownApplicationJob reads one own-application job of exactly this caller, stack
// and subject, with its projected node answer.
func (h *serviceRuntimeHandlers) ownApplicationJob(e *httpx.Event, tenant, owner, stackID, subject, jobID string) (*controlplane.Job, stackkitcommand.OwnApplicationResult, error) {
	var answer stackkitcommand.OwnApplicationResult
	job, err := h.jobWithPayload(e.Request.Context(), tenant, strings.TrimSpace(jobID))
	if errors.Is(err, controlplane.ErrNotFound) || (err == nil && (job.StackID != stackID || job.Payload["owner_id"] != owner || job.Payload["service_id"] != subject || job.Payload["operation"] != jobs.StackKitLifecycleOwnApplication)) {
		return nil, answer, httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Own application operation not found", nil)
	}
	if err != nil {
		return nil, answer, httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the own application operation", nil)
	}
	encoded, _ := json.Marshal(job.Result[jobs.OwnApplicationResultField])
	_ = json.Unmarshal(encoded, &answer)
	return job, answer, nil
}

// readOwnApplicationOperation returns one own-application job and its
// projected node answer: outcome, reason code, review digest, checkpoint,
// target and, for logs, the redacted tail.
func (h *serviceRuntimeHandlers) readOwnApplicationOperation(e *httpx.Event) error {
	t, err := h.ownApplicationTarget(e)
	if err != nil {
		return err
	}
	job, _, err := h.loadOwnApplicationJob(e, t, e.Request.PathValue("jobId"))
	if err != nil {
		return err
	}
	result, errorCode := ownApplicationJobAnswer(job)
	return httpx.Success(e, http.StatusOK, ownApplicationOperationResponse{
		JobID: job.ID, ServiceID: t.service.ID, Operation: stringFromAnyMap(result, "operation"), Status: serviceActionJobStatus(job.State), Result: result, Error: errorCode,
	})
}

// ownApplicationJobAnswer is what leaves of one job. Only codes leave: the
// outcome and reason code of the node answer, never the job's free-text error.
func ownApplicationJobAnswer(job *controlplane.Job) (map[string]any, string) {
	result, _ := job.Result[jobs.OwnApplicationResultField].(map[string]any)
	if !strings.EqualFold(job.State, "failed") {
		return result, ""
	}
	return result, firstNonEmptyString(stringFromAnyMap(result, "reason_code"), stringFromAnyMap(result, "outcome"), "own_application_failed")
}

const maxMcpBundleRouteBodyBytes = 131072

type mcpBundleActivationVerifyRequest struct {
	Request            json.RawMessage `json:"request"`
	Plan               json.RawMessage `json:"plan"`
	PrivateEquipmentID string          `json:"private_equipment_id"`
	PreviewDigest      string          `json:"preview_digest"`
	InstallationDomain string          `json:"installation_domain,omitempty"`
	StackID            string          `json:"stack_id,omitempty"`
	DryRun             bool            `json:"dry_run,omitempty"`
}

type mcpBundleActivationVerifyResponse struct {
	Status          string                            `json:"status"`
	DryRun          bool                              `json:"dry_run"`
	BundleID        string                            `json:"bundle_id"`
	ApplicationName string                            `json:"application_name"`
	PlanDigest      string                            `json:"plan_digest"`
	ImageDigest     string                            `json:"image_digest"`
	ImageSource     ownapp.McpImageSource             `json:"image_source"`
	RelayInstanceID string                            `json:"relay_instance_id"`
	OwnApplication  *ownapp.McpOwnApplicationDocument `json:"own_application,omitempty"`
}

type mcpBundleTeardownRouteRequest struct {
	Teardown       json.RawMessage                `json:"teardown"`
	CompletedSteps []ownapp.McpBundleTeardownStep `json:"completed_steps,omitempty"`
	OwnerApproved  bool                           `json:"owner_approved"`
	DryRun         bool                           `json:"dry_run,omitempty"`
	StackID        string                         `json:"stack_id,omitempty"`
}

type mcpBundleTeardownRouteResponse struct {
	Status          string                         `json:"status"`
	DryRun          bool                           `json:"dry_run"`
	BundleID        string                         `json:"bundle_id"`
	ApplicationName string                         `json:"application_name"`
	Teardown        ownapp.McpBundleTeardown       `json:"teardown"`
	Steps           []ownapp.McpBundleTeardownStep `json:"steps"`
	NextStep        ownapp.McpBundleTeardownStep   `json:"next_step,omitempty"`
	Done            bool                           `json:"done"`
	RemoveReady     bool                           `json:"remove_ready"`
	DeleteData      bool                           `json:"delete_data"`
}

func (h *serviceRuntimeHandlers) ownApplicationMcpBundleActor(e *httpx.Event, stackID string) (tenant, owner string, err error) {
	owner, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return "", "", httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenant, err = tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.own-application.mcp-bundle")
	if err != nil {
		return "", "", err
	}
	if stackID = strings.TrimSpace(stackID); stackID != "" {
		if h.stacks == nil {
			return "", "", ownApplicationRefusal(e, http.StatusServiceUnavailable, "Managed stack lookup is unavailable", "own_application_unavailable")
		}
		stack, stackErr := h.stacks.GetStack(e.Request.Context(), tenant, stackID)
		if stackErr != nil || (!isInstanceOwner && stack.OwnerSubjectID != owner) {
			return "", "", httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Stack not found", nil)
		}
	}
	return tenant, owner, nil
}

func decodeMcpBundleRouteBody(e *httpx.Event, into any) error {
	key := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "A bounded Idempotency-Key is required", nil)
	}
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, maxMcpBundleRouteBodyBytes+1))
	decoder.DisallowUnknownFields()
	if decoder.Decode(into) != nil {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid MCP bundle request", nil)
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "One MCP bundle request document is required", nil)
	}
	return nil
}

// verifyMcpBundleActivation re-admits a Tier 4 isolated Homelab MCP container
// bundle activation request + plan against its canonical Gateway digest and
// optionally projects it into a homelab.own-application/v2 document.
func (h *serviceRuntimeHandlers) verifyMcpBundleActivation(e *httpx.Event) error {
	var req mcpBundleActivationVerifyRequest
	if err := decodeMcpBundleRouteBody(e, &req); err != nil {
		return err
	}
	if _, _, err := h.ownApplicationMcpBundleActor(e, req.StackID); err != nil {
		return err
	}
	admitted, err := ownapp.VerifyMcpContainerBundleActivation(
		req.Request,
		req.Plan,
		strings.TrimSpace(req.PrivateEquipmentID),
		strings.TrimSpace(req.PreviewDigest),
	)
	if err != nil {
		return httpx.BadRequest(e, err.Error(), map[string]any{"reason_code": "mcp_bundle_activation_refused"})
	}
	resp := mcpBundleActivationVerifyResponse{
		Status:          "verified",
		DryRun:          req.DryRun,
		BundleID:        admitted.Request.BundleID,
		ApplicationName: admitted.Plan.ApplicationName,
		PlanDigest:      admitted.PlanDigest,
		ImageDigest:     admitted.ImageDigest,
		ImageSource:     admitted.ImageSource,
		RelayInstanceID: admitted.Request.RelayInstanceID,
	}
	if domain := strings.TrimSpace(req.InstallationDomain); domain != "" {
		doc, convErr := admitted.Plan.OwnApplication(domain)
		if convErr != nil {
			return httpx.BadRequest(e, convErr.Error(), map[string]any{"reason_code": "mcp_bundle_conversion_refused"})
		}
		resp.OwnApplication = &doc
	}
	return httpx.Success(e, http.StatusOK, resp)
}

// startMcpBundleTeardown admits and advances the deterministic four-step Tier 4
// MCP container bundle teardown state machine. Non-dry-run calls require
// explicit owner approval; out-of-order steps fail closed with 409 Conflict.
func (h *serviceRuntimeHandlers) startMcpBundleTeardown(e *httpx.Event) error {
	var req mcpBundleTeardownRouteRequest
	if err := decodeMcpBundleRouteBody(e, &req); err != nil {
		return err
	}
	if _, _, err := h.ownApplicationMcpBundleActor(e, req.StackID); err != nil {
		return err
	}
	if !req.DryRun && !req.OwnerApproved {
		return httpx.BadRequest(e, "MCP bundle teardown requires Owner approval or dry_run: true", map[string]any{"reason_code": "mcp_bundle_owner_approval_required"})
	}
	teardown, err := ownapp.StartMcpBundleTeardown(req.Teardown)
	if err != nil {
		return httpx.BadRequest(e, err.Error(), map[string]any{"reason_code": "mcp_bundle_teardown_refused"})
	}
	for _, step := range req.CompletedSteps {
		if stepErr := teardown.Complete(step); stepErr != nil {
			return ownApplicationRefusal(e, http.StatusConflict, stepErr.Error(), "mcp_bundle_teardown_out_of_order")
		}
	}
	nextStep, hasNext := teardown.Next()
	removeReady := false
	deleteData := false
	if hasNext && nextStep == ownapp.TeardownRemoveOwnApplicationContainer {
		if _, del, rmErr := teardown.RemoveApplication(); rmErr == nil {
			removeReady = true
			deleteData = del
		}
	}
	status := "in_progress"
	if req.DryRun {
		status = "reviewed"
	} else if teardown.Done() {
		status = "completed"
	}
	httpStatus := http.StatusAccepted
	if req.DryRun || teardown.Done() {
		httpStatus = http.StatusOK
	}
	return httpx.Success(e, httpStatus, mcpBundleTeardownRouteResponse{
		Status:          status,
		DryRun:          req.DryRun,
		BundleID:        teardown.Request.BundleID,
		ApplicationName: teardown.Request.ApplicationName,
		Teardown:        teardown,
		Steps:           append([]ownapp.McpBundleTeardownStep(nil), ownapp.McpBundleTeardownSteps...),
		NextStep:        nextStep,
		Done:            teardown.Done(),
		RemoveReady:     removeReady,
		DeleteData:      deleteData,
	})
}
