package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitLifecycleOwnApplication runs one own-application lifecycle step
// (StackKits own-application.*) for an application StackKits runs as an own
// application, for example one rebuilt by "Stack it". A read (status, logs or
// the dry run of a mutation) changes nothing; an execution carries the review
// digest of its dry run and the own-application.lifecycle capability Homelab
// issues for exactly that application, action, operation and review.
const StackKitLifecycleOwnApplication = "own_application"

// Result fields of an own-application job.
const (
	// OwnApplicationResultField holds the projected node answer.
	OwnApplicationResultField = "own_application"
	// OwnApplicationStatusKey holds the last projected status on the row.
	OwnApplicationStatusKey = "own_application_status"
)

// OwnApplicationRequest is one own-application step. Step is the catalog
// operation after "own-application."; ReviewJobID names the read job whose
// dry run an execution carries out.
type OwnApplicationRequest struct {
	Name     string `json:"name"`
	Step     string `json:"step"`
	ServerID string `json:"server_id"`
	Action   string `json:"action,omitempty"`
	ImageTag string `json:"image_tag,omitempty"`
	// Service is the container of a project a tag update replaces.
	Service       string `json:"service,omitempty"`
	AllowMajor    bool   `json:"allow_major,omitempty"`
	ResolvedImage string `json:"resolved_image,omitempty"`
	Checkpoint    string `json:"checkpoint,omitempty"`
	ReviewDigest  string `json:"review_digest,omitempty"`
	ReviewJobID   string `json:"review_job_id,omitempty"`
	// Document is the desired document of an application to try or create, exactly
	// as Homelab admitted it; ResolvedImages are the images the review of a project
	// resolved.
	Document       string            `json:"document,omitempty"`
	ResolvedImages map[string]string `json:"resolved_images,omitempty"`
	// Profile is what the owner says about the application to create, and
	// NodeRef the node it runs on. Neither is sent to the server.
	Profile *OwnApplicationProfile `json:"profile,omitempty"`
	NodeRef string                 `json:"node_ref,omitempty"`
	// SecurityUpdate is set by the control plane, never by a client: the
	// update installs the version that fixes a known vulnerability.
	SecurityUpdate bool `json:"security_update,omitempty"`
}

// WithoutPlan reports the steps every owner may run on their own server: the
// backup (workspace D-2026-12-21-17), a security update, and undoing or closing
// an update.
func (o OwnApplicationRequest) WithoutPlan() bool {
	switch o.Step {
	case stackkitcommand.OwnApplicationBackup, stackkitcommand.OwnApplicationRollback,
		stackkitcommand.OwnApplicationCheckpointRollback, stackkitcommand.OwnApplicationCheckpointDiscard:
		return true
	case stackkitcommand.OwnApplicationUpdate:
		return o.SecurityUpdate
	}
	return false
}

func validateOwnApplicationRequest(req *StackKitLifecycleRequest) error {
	o := req.OwnApplication
	if o == nil || !stackkitcommand.ValidOwnApplicationName(o.Name) || o.ServerID == "" || req.ServiceID == "" || req.ServiceKey != "" || req.DurableJobID == "" || req.Application != nil {
		return fmt.Errorf("own application lifecycle requires its application name, server and durable service action identity")
	}
	if !stackkitcommand.ValidOwnApplicationOperationID(req.DurableJobID) {
		return fmt.Errorf("own application lifecycle durable identity is not an operation ID")
	}
	backup := o.Step == stackkitcommand.OwnApplicationBackup
	unapproved := stackkitcommand.OwnApplicationStepKeepsNothing(o.Step)
	if !backup && !unapproved && !stackkitcommand.OwnApplicationStepExecutes(o.Step) {
		return fmt.Errorf("own application step %q is not dispatched", o.Step)
	}
	if unapproved == req.OwnerApproved || req.DryRun || req.Offline {
		return fmt.Errorf("own application executions, and only they, carry Owner approval")
	}
	if stackkitcommand.OwnApplicationStepExecutes(o.Step) && (o.ReviewJobID == "" || o.ReviewDigest == "") {
		return fmt.Errorf("own application execution requires its reviewed dry run")
	}
	creates := stackkitcommand.OwnApplicationStepTakesDocument(o.Step)
	if creates != (o.Document != "") || (!creates && (len(o.ResolvedImages) != 0 || o.Profile != nil || o.NodeRef != "")) {
		return fmt.Errorf("own application creation and trial, and only they, carry the desired document")
	}
	if creates && req.ServiceID != o.DocumentSubject() {
		return fmt.Errorf("own application creation and trial require their own subject")
	}
	return nil
}

// DocumentSubject is the subject of a step that acts on a document. A trial has
// one per server whatever it tries, so a server never runs two of them.
func (o OwnApplicationRequest) DocumentSubject() string {
	if o.Step == stackkitcommand.OwnApplicationTrial {
		return OwnApplicationTrialSubject(o.ServerID)
	}
	return OwnApplicationSubject(o.ServerID, o.Name)
}

// OwnApplicationTrialSubject stands in for the service ID of a trial.
func OwnApplicationTrialSubject(serverID string) string {
	return "own-application-trial:" + serverID
}

// OwnApplicationSubject stands in for the service ID of an application that
// does not exist yet. It keeps two creations of one name on one server apart
// the way a service ID does for every other service job; no service row ever
// has it.
func OwnApplicationSubject(serverID, name string) string {
	return "own-application:" + serverID + ":" + name
}

func ownApplicationCommand(req StackKitLifecycleRequest, release stackkitrelease.Release, capability []byte) (*agentpb.StackKitCommand, error) {
	c, err := stackKitLifecycleCommand(req.DurableJobID, req, release)
	if err != nil {
		return nil, err
	}
	o := req.OwnApplication
	c.OwnApplicationName = o.Name
	c.DryRun, c.ServiceKey = false, ""
	if o.Step == stackkitcommand.OwnApplicationBackup {
		c.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_OWN_APPLICATION_BACKUP
		c.ApplicationOperationId = req.DurableJobID
		c.TimeoutSeconds = int32(stackKitWriteCommandTimeout / time.Second)
		return c, stackkitcommand.ValidateCommand(c)
	}
	c.OwnApplicationOperation = "own-application." + o.Step
	c.OwnApplicationImageTag, c.OwnApplicationService = o.ImageTag, o.Service
	c.OwnApplicationAllowMajor, c.OwnApplicationCheckpoint = o.AllowMajor, o.Checkpoint
	switch o.Step {
	case stackkitcommand.OwnApplicationReview:
		c.OwnApplicationAction = o.Action
	case stackkitcommand.OwnApplicationUpdate:
		c.OwnApplicationResolvedImage = o.ResolvedImage
	case stackkitcommand.OwnApplicationCreateReview, stackkitcommand.OwnApplicationCreate, stackkitcommand.OwnApplicationTrial:
		c.OwnApplicationDocumentJson = []byte(o.Document)
		c.OwnApplicationResolvedImage = o.ResolvedImage
		if len(o.ResolvedImages) != 0 {
			if c.OwnApplicationResolvedImagesJson, err = json.Marshal(o.ResolvedImages); err != nil {
				return nil, err
			}
		}
	}
	if stackkitcommand.OwnApplicationStepExecutes(o.Step) {
		c.ApplicationOperationId = req.DurableJobID
		c.OwnApplicationReviewDigest = o.ReviewDigest
		if stackkitcommand.OwnApplicationStepRequiresCapability(o.Step) {
			c.AdvancedCapability = append([]byte(nil), capability...)
		}
		// A tag update stops, checkpoints, recreates, holds a stability
		// window and may roll image and data back: the write budget.
		c.TimeoutSeconds = int32(stackKitWriteCommandTimeout / time.Second)
	} else {
		c.TimeoutSeconds = int32(stackKitReadCommandTimeout / time.Second)
	}
	if o.Step == stackkitcommand.OwnApplicationTrial {
		c.TimeoutSeconds = int32(stackKitTrialCommandTimeout / time.Second)
	}
	return c, stackkitcommand.ValidateCommand(c)
}

// issueOwnApplicationCapability mints the one own-application.lifecycle
// capability of an execution: this application, action, operation ID (the
// durable job) and review digest, for at most 15 minutes.
func issueOwnApplicationCapability(ctx context.Context, issuer AdvancedIssuer, req StackKitLifecycleRequest) (advancedissuer.Capability, error) {
	if issuer == nil {
		return advancedissuer.Capability{}, advancedissuer.ErrUnavailable
	}
	binding, err := issuer.TrustBindingFor(ctx, req.TenantID, req.StackID)
	if err != nil {
		return advancedissuer.Capability{}, fmt.Errorf("managed deployment has no Advanced trust binding; run advanced_trust_import: %w", err)
	}
	stackID := firstNonEmpty(binding.StackID, req.StackKitInstanceID)
	if stackID == "" {
		return advancedissuer.Capability{}, fmt.Errorf("managed deployment has no StackKit stack id for its own application capability")
	}
	o := req.OwnApplication
	return issuer.Issue(ctx, advancedissuer.Request{
		TenantID: req.TenantID, DeploymentID: req.StackID, StackID: stackID, OwnerRef: binding.OwnerRef,
		Operations: []string{advancedissuer.OperationOwnApplicationLifecycle}, TTL: advancedissuer.DefaultTTL,
		OwnApplicationLifecycle: &wire.OwnApplicationLifecycle{
			Action: stackkitcommand.OwnApplicationCapabilityAction(o.Step), Name: o.Name, OperationID: req.DurableJobID, ReviewDigest: o.ReviewDigest,
		},
	})
}

// OwnApplicationFailedError is a node answer that changed nothing or did not
// finish: the job fails with its structured outcome and reason code.
type OwnApplicationFailedError struct {
	Step       string
	Outcome    string
	ReasonCode string
}

func (e *OwnApplicationFailedError) Error() string {
	return fmt.Sprintf("own application %s %s: %s", e.Step, e.Outcome, firstNonEmpty(e.ReasonCode, "no_reason_code"))
}

func ownApplicationFailure(result map[string]interface{}, step, outcome, reason string) map[string]interface{} {
	if result == nil {
		result = map[string]interface{}{}
	}
	result["success"] = false
	result[OwnApplicationResultField] = map[string]interface{}{"operation": "own-application." + step, "outcome": outcome, "reason_code": reason}
	return result
}

// ownApplicationRowLocked confirms that the job's row still is the application
// it was made for and reports its owner lock. A creation or trial has no row.
func ownApplicationRowLocked(ctx context.Context, cfg StackKitLifecycleConfig, req StackKitLifecycleRequest) (bool, error) {
	if stackkitcommand.OwnApplicationStepTakesDocument(req.OwnApplication.Step) {
		return false, nil
	}
	head, err := cfg.Services.ReadServiceEventHead(ctx, req.TenantID, req.ServiceID)
	if err != nil {
		return false, err
	}
	if head.Service.StackID != req.StackID || head.Service.ServerID != req.OwnApplication.ServerID {
		return false, fmt.Errorf("own application source identity changed")
	}
	return head.Service.MutationLock.Locked(), nil
}

func runOwnApplicationJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	if cfg.Services == nil {
		return NewConfigError(fmt.Errorf("application aggregate authority is unavailable"))
	}
	o := req.OwnApplication
	locked, err := ownApplicationRowLocked(ctx, cfg, req)
	if err != nil {
		return NewPermanentError(err)
	}
	base := map[string]interface{}{
		"schema_version": "homelab.stackkit-lifecycle-result/v1", "kit_deployment_id": req.StackID, "operation": req.Operation,
		"agent_id": req.AgentID, "service_action_receipt": StackKitServiceActionReceipt(req),
	}
	read := stackkitcommand.OwnApplicationStepRead(o.Step)
	if !read && locked {
		job.replaceResult(ownApplicationFailure(base, o.Step, "refused", "service_locked"))
		return NewPermanentError(&OwnApplicationFailedError{Step: o.Step, Outcome: "refused", ReasonCode: "service_locked"})
	}
	catalog, err := release.AdvancedOperations()
	if err == nil {
		err = catalog.Dispatchable("own-application." + o.Step)
		if err != nil && o.Step == stackkitcommand.OwnApplicationRemove {
			// Older releases without the own-application.remove catalog entry
			// still run `stackkit app own --action remove` when review is available.
			err = catalog.Dispatchable("own-application." + stackkitcommand.OwnApplicationReview)
		}
	}
	if err != nil {
		job.replaceResult(ownApplicationFailure(base, o.Step, "refused", "own_application_unavailable"))
		return NewPermanentError(fmt.Errorf("the pinned StackKits release does not dispatch own-application.%s: %w", o.Step, err))
	}
	var capability []byte
	if !read {
		if cfg.ApplicationAuthorize == nil {
			return NewConfigError(fmt.Errorf("application operate authority is unavailable"))
		}
		authorized := contextWithJobAuthorization(ctx, job)
		if o.WithoutPlan() {
			authorized = contextWithoutPlan(ctx, job)
		}
		if err = cfg.ApplicationAuthorize(authorized, req.TenantID, req.OwnerID, o.ServerID); err != nil {
			job.replaceResult(ownApplicationFailure(base, o.Step, "denied", "application_operate_denied"))
			return NewPermanentError(fmt.Errorf("application operate authority denied: %w", err))
		}
		if stackkitcommand.OwnApplicationStepRequiresCapability(o.Step) {
			issued, issueErr := issueOwnApplicationCapability(ctx, cfg.AdvancedIssuer, req)
			if issueErr != nil {
				job.replaceResult(ownApplicationFailure(base, o.Step, "refused", "own_application_capability_unavailable"))
				return NewConfigError(fmt.Errorf("issue the own-application.lifecycle capability: %w", issueErr))
			}
			capability = issued.Raw
			base["capability_id"] = issued.ID
		}
	}
	command, err := ownApplicationCommand(req, release, capability)
	if err != nil {
		return NewPermanentError(err)
	}
	job.setStep("stackkit_dispatch")
	q.UpdateProgress(job.ID, 10, "Dispatching own-application."+o.Step)
	result, sendErr := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, req.TenantID, req.AgentID, command)
	if sendErr != nil {
		if read {
			return NewResourceError(sendErr)
		}
		if o.Step == stackkitcommand.OwnApplicationTrial {
			outcome, reason := trialUnanswered(sendErr)
			job.replaceResult(ownApplicationFailure(base, o.Step, outcome, reason))
			return NewPermanentError(fmt.Errorf("the own application trial has no answer: %w", sendErr))
		}
		// The node may have started or finished the step: never retried, never
		// inferred; status tells the owner what the node holds.
		job.replaceResult(ownApplicationFailure(base, o.Step, "unresolved", "node_outcome_unknown"))
		return NewPermanentError(fmt.Errorf("the own application %s outcome on the node is unknown: %w", o.Step, sendErr))
	}
	if err = stackkitcommand.ValidateResult(result, command); err != nil {
		return NewPermanentError(err)
	}
	normalized, err := normalizeStackKitLifecycleResult(req, result)
	if err != nil {
		return NewPermanentError(err)
	}
	for key, value := range base {
		if _, set := normalized[key]; !set {
			normalized[key] = value
		}
	}
	answer, parseErr := stackkitcommand.ParseOwnApplicationResult(command, result)
	if parseErr != nil {
		normalized = ownApplicationFailure(normalized, o.Step, "unresolved", "node_result_invalid")
		job.replaceResult(normalized)
		return NewPermanentError(parseErr)
	}
	normalized[OwnApplicationResultField] = stackkitcommand.OwnApplicationResultMap(answer)
	// The raw node output (logs included) is kept only as its bounded,
	// cleaned projection above, never verbatim.
	if commandResult, ok := normalized["command_result"].(map[string]interface{}); ok {
		normalized["command_result"] = map[string]interface{}{
			"schemaVersion": commandResult["schemaVersion"], "command": commandResult["command"], "status": commandResult["status"],
		}
	}
	// Logs are returned to the owner once; they are never stored on the row.
	if o.Step != stackkitcommand.OwnApplicationLogs && o.Step != stackkitcommand.OwnApplicationBackup && !stackkitcommand.OwnApplicationStepTakesDocument(o.Step) {
		if err := projectOwnApplicationStatus(ctx, cfg, job.ID, req, answer); err != nil {
			// The answer stands; only the row projection is behind.
			normalized["status_projection"] = "own_application_status_not_projected"
		}
	}
	failed := !result.Success || answer.Outcome == "refused" || answer.Outcome == "pending" || answer.Outcome == "denied" || answer.Outcome == "rollback_failed" ||
		(answer.Outcome == "rolled_back" && o.Step == stackkitcommand.OwnApplicationUpdate)
	if failed {
		normalized["success"] = false
		job.replaceResult(normalized)
		return NewPermanentError(&OwnApplicationFailedError{Step: o.Step, Outcome: answer.Outcome, ReasonCode: answer.ReasonCode})
	}
	if o.Step == stackkitcommand.OwnApplicationCreate && answer.Outcome == "created" && cfg.KeepOwnApplicationRecipe != nil {
		if err := cfg.KeepOwnApplicationRecipe(ctx, req, result.Release.GetVersion()); err != nil {
			// The application runs; only the next one starts without its recipe.
			normalized["recipe"] = "own_application_recipe_not_kept"
		}
	}
	if o.Step == stackkitcommand.OwnApplicationCreate {
		// A created application usually has no row yet: the server's next
		// inventory adds it and reads the same facts from this job.
		if err := projectOwnApplicationCreated(ctx, cfg, job.ID, req, answer); err != nil {
			normalized["status_projection"] = "own_application_status_not_projected"
		}
	}
	job.replaceResult(normalized)
	q.UpdateProgress(job.ID, 100, "own-application."+o.Step+" "+answer.Outcome)
	return nil
}

// trialUnanswered says why a trial has no answer. A lost one is over all the
// same: StackKits removes what is left of it before the next trial or change of
// an own application.
func trialUnanswered(cause error) (outcome, reason string) {
	var missing *agentcontrol.MissingCapabilityError
	switch {
	case errors.As(cause, &missing):
		return "refused", "guard_update_required"
	case errors.Is(cause, agentcontrol.ErrCommandWithheldByMutatingFence):
		return "refused", "server_busy"
	case errors.Is(cause, agentcontrol.ErrCommandCancelledBeforeDispatch) && !errors.Is(cause, agentcontrol.ErrAgentObserveOnly):
		return "refused", "service_server_offline"
	}
	return "unresolved", "node_outcome_unknown"
}

// OwnApplicationKeepsNothing reports the job of a step that leaves the server as
// it was, by the request the job was made with.
func OwnApplicationKeepsNothing(operation string, payload map[string]any) bool {
	if operation != StackKitLifecycleOwnApplication {
		return false
	}
	var request OwnApplicationRequest
	encoded, err := json.Marshal(payload["own_application"])
	return err == nil && json.Unmarshal(encoded, &request) == nil && stackkitcommand.OwnApplicationStepKeepsNothing(request.Step)
}

// OwnApplicationStatus is the projection of the last signed node answer on
// the own application's row: its recorded state, image, the observed
// containers and the retained data checkpoint.
type OwnApplicationStatus struct {
	Name               string                                    `json:"name"`
	State              string                                    `json:"state,omitempty"`
	DocumentVersion    string                                    `json:"document_version,omitempty"`
	Image              string                                    `json:"image,omitempty"`
	SourceImage        string                                    `json:"source_image,omitempty"`
	SourceImages       map[string]string                         `json:"source_images,omitempty"`
	EntryService       string                                    `json:"entry_service,omitempty"`
	IntegrationOptions *StackItIntegrationOptions                `json:"integration_options,omitempty"`
	Containers         []stackkitcommand.OwnApplicationContainer `json:"containers,omitempty"`
	Observed           bool                                      `json:"observed"`
	Checkpoint         *stackkitcommand.OwnApplicationCheckpoint `json:"checkpoint,omitempty"`
	JobID              string                                    `json:"job_id"`
	At                 time.Time                                 `json:"at,omitzero"`
}

// ReadOwnApplicationStatus returns the projected status of a row.
func ReadOwnApplicationStatus(service *controlplane.ServiceRuntime) (OwnApplicationStatus, bool) {
	var status OwnApplicationStatus
	if service == nil || service.Metadata[OwnApplicationStatusKey] == nil {
		return status, false
	}
	raw, _ := json.Marshal(service.Metadata[OwnApplicationStatusKey])
	if json.Unmarshal(raw, &status) != nil || status.Name == "" {
		return status, false
	}
	return status, true
}

// MergeOwnApplicationStatus folds one node answer into the status a row
// shows. A result with the signed record states the application's state and
// its choices (an omitted choice is off) and takes a new time; a tag update or
// checkpoint result changes only the image and the checkpoint and keeps time
// and job.
func MergeOwnApplicationStatus(status OwnApplicationStatus, name, step, jobID string, answer stackkitcommand.OwnApplicationResult, now time.Time) OwnApplicationStatus {
	status.Name = name
	// A tag update or checkpoint result carries no signed record: it changes
	// only the image and the checkpoint and is not a newer statement of the
	// application's state or choices, so it keeps the time and job of the last
	// record.
	updateResult := answer.APIVersion == stackkitcommand.OwnApplicationUpdateResultVersion
	if !updateResult || status.JobID == "" {
		status.JobID = jobID
	}
	if !updateResult {
		status = mergeOwnApplicationRecord(status, answer, now)
	} else if answer.Target != nil && answer.Target.Image != "" && ((step == stackkitcommand.OwnApplicationUpdate && answer.Outcome == "updated") ||
		(step == stackkitcommand.OwnApplicationCheckpointRollback && answer.Outcome == "rolled_back")) {
		// Both name the image that runs from now on as their target.
		if answer.Service == "" {
			status.Image = answer.Target.Image
		} else {
			images := maps.Clone(status.SourceImages)
			if images == nil {
				images = map[string]string{}
			}
			images[answer.Service] = answer.Target.Image
			status.SourceImages = images
		}
	}
	if answer.Checkpoint != nil || answer.State != "" {
		// The signed record names the checkpoint; no checkpoint means none. A
		// tag update result names no time: keep the time already known for
		// the same checkpoint, else the time Homelab learned of it.
		previous := status.Checkpoint
		status.Checkpoint = answer.Checkpoint
		if checkpoint := status.Checkpoint; checkpoint != nil && checkpoint.At == nil {
			at := now
			if previous != nil && previous.OperationID == checkpoint.OperationID && previous.At != nil {
				at = *previous.At
			}
			checkpoint.At = &at
		}
	}
	if step == stackkitcommand.OwnApplicationStatus {
		status.Containers, status.Observed = answer.Containers, answer.Outcome == "observed"
	}
	return status
}

// mergeOwnApplicationRecord takes what a result with the signed record states.
func mergeOwnApplicationRecord(status OwnApplicationStatus, answer stackkitcommand.OwnApplicationResult, now time.Time) OwnApplicationStatus {
	status.At = now
	if answer.State != "" {
		status.State, status.DocumentVersion = answer.State, answer.DocumentVersion
		// The signed record states the choices; an omitted choice is off.
		status.IntegrationOptions = &StackItIntegrationOptions{}
		if answer.IntegrationOptions != nil {
			status.IntegrationOptions.SecurityObservability = answer.IntegrationOptions.SecurityObservability
			status.IntegrationOptions.MonitoringIntegration = answer.IntegrationOptions.MonitoringIntegration
		}
	}
	if answer.Image != "" {
		status.Image = answer.Image
	}
	if answer.SourceImage != "" {
		status.SourceImage = answer.SourceImage
	}
	if len(answer.SourceImages) != 0 {
		status.SourceImages, status.EntryService = answer.SourceImages, answer.EntryService
	}
	return status
}

// projectOwnApplicationCreated writes a creation onto the rows its containers
// already have: an inventory can arrive before the server's answer, and a name
// used before has the row of the application removed under it.
func projectOwnApplicationCreated(ctx context.Context, cfg StackKitLifecycleConfig, jobID string, req StackKitLifecycleRequest, answer stackkitcommand.OwnApplicationResult) error {
	o := req.OwnApplication
	if o.NodeRef == "" {
		return nil
	}
	rows, err := cfg.Services.ListServiceRuntimes(ctx, req.TenantID, req.StackID, "")
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, row := range OwnApplicationProjectRows(rows, o.ServerID, ownApplicationProjectPrefix+o.Name+"-"+o.NodeRef) {
		if err := ProjectOwnApplicationCreation(ctx, cfg.Services, req.TenantID, row.ID, jobID, *o, answer, now); err != nil {
			return err
		}
	}
	return nil
}

func projectOwnApplicationStatus(ctx context.Context, cfg StackKitLifecycleConfig, jobID string, req StackKitLifecycleRequest, answer stackkitcommand.OwnApplicationResult) error {
	// The dry run of an update states what it would do, not what is.
	planned := answer.Outcome == "reviewed" && answer.State == ""
	if planned || (answer.State == "" && answer.Checkpoint == nil && len(answer.Containers) == 0 && answer.Outcome != "updated") {
		return nil
	}
	head, err := cfg.Services.ReadServiceEventHead(ctx, req.TenantID, req.ServiceID)
	if err != nil {
		return err
	}
	prior, _ := ReadOwnApplicationStatus(head.Service)
	status := MergeOwnApplicationStatus(prior, req.OwnApplication.Name, req.OwnApplication.Step, jobID, answer, time.Now().UTC())
	metadata := map[string]any{}
	for key, value := range head.Service.Metadata {
		metadata[key] = value
	}
	metadata[OwnApplicationStatusKey] = storedProjection(status)
	if status.State == ownApplicationStateRemoved {
		// A removed application keeps no package assessment and no profile.
		delete(metadata, controlplane.ServicePackageAssessmentKey)
		delete(metadata, controlplane.ServiceOwnApplicationProfileKey)
	}
	patch := controlplane.ServiceRuntime{ManagementState: head.Service.ManagementState, Metadata: metadata}
	_, err = cfg.Services.ApplyServiceEvent(ctx, controlplane.ServiceEvent{
		TenantID: req.TenantID, ServiceID: req.ServiceID, ExpectedRevision: &head.Revision, Authority: controlplane.ServiceEventAuthorityControlPlane,
		Source: "stackkit-own-application", ReasonCode: "own_application_" + strings.ReplaceAll(req.OwnApplication.Step, ".", "_"), EnforceIdentityBinding: true,
		Runtime: patch, Evidence: map[string]any{"job_id": jobID, "outcome": answer.Outcome},
	})
	if err != nil {
		return err
	}
	return projectOwnApplicationSiblings(ctx, cfg, jobID, req, *head.Service, status)
}

// projectOwnApplicationSiblings gives the other containers of the application
// the same status: the answer speaks for all of them, whichever one was asked.
func projectOwnApplicationSiblings(ctx context.Context, cfg StackKitLifecycleConfig, jobID string, req StackKitLifecycleRequest, asked controlplane.ServiceRuntime, status OwnApplicationStatus) error {
	rows, err := cfg.Services.ListServiceRuntimes(ctx, req.TenantID, req.StackID, "")
	if err != nil {
		return err
	}
	projections := map[string]any{OwnApplicationStatusKey: storedProjection(status)}
	if status.State == ownApplicationStateRemoved {
		projections[controlplane.ServicePackageAssessmentKey] = nil
		projections[controlplane.ServiceOwnApplicationProfileKey] = nil
	}
	for _, row := range OwnApplicationProjectRows(rows, asked.ServerID, OwnApplicationProject(asked)) {
		if row.ID == asked.ID {
			continue
		}
		if err := writeServiceProjections(ctx, cfg.Services, req.TenantID, row.ID, projections, "own_application_status", jobID); err != nil {
			return err
		}
	}
	return nil
}
