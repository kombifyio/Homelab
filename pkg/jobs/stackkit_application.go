package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
	"maps"
	"time"
)

const (
	StackKitLifecycleApplicationInspect = "application_inspect"
	StackKitLifecycleApplicationAdopt   = "application_adopt"
	StackKitLifecycleApplicationVerify  = "application_verify"
	StackKitLifecycleApplicationRelease = "application_release"
	StackKitLifecycleApplicationControl = "application_control"
)

type ApplicationLifecycleBinding struct {
	ReleasePin               *agentpb.StackKitReleasePin          `json:"release_pin"`
	ContainerID              string                               `json:"container_id"`
	ServerID                 string                               `json:"server_id"`
	ExpectedServiceRevision  int64                                `json:"expected_service_revision"`
	ExpectedMaterialRevision int64                                `json:"expected_material_revision,omitempty"`
	ExpectedIntentRevision   int64                                `json:"expected_intent_revision"`
	ExpectedManagementState  string                               `json:"expected_management_state"`
	ExpectedDesiredState     string                               `json:"expected_desired_state"`
	ExpectedAdoptionJobID    string                               `json:"expected_adoption_job_id,omitempty"`
	ExpectedAdoptionGrant    string                               `json:"expected_adoption_grant,omitempty"`
	ExpectedPlanDigest       string                               `json:"expected_plan_digest,omitempty"`
	ExpectedConsentDigest    string                               `json:"expected_consent_digest,omitempty"`
	PlanJobID                string                               `json:"plan_job_id,omitempty"`
	ReviewedPlan             *stackkitcommand.ApplicationEvidence `json:"reviewed_plan,omitempty"`
	// DraftDigest and DraftDecisions retain what the person decided on the
	// reviewed in-place draft.
	DraftDigest    string            `json:"draft_digest,omitempty"`
	DraftDecisions map[string]string `json:"draft_decisions,omitempty"`
	// Consent is the household owner's approval of exactly this adoption.
	Consent *ApplicationConsent `json:"consent,omitempty"`
	Action  string              `json:"action,omitempty"`
	// Profile selects the adoption profile: empty for the Home Assistant
	// in-place profile, own-application-adopted/v1 for Stack it.
	Profile               string                                  `json:"profile,omitempty"`
	OwnApplicationName    string                                  `json:"own_application_name,omitempty"`
	HTTPPort              int                                     `json:"http_port,omitempty"`
	NoOutbound            bool                                    `json:"no_outbound,omitempty"`
	MemoryMiB             int                                     `json:"memory_mib,omitempty"`
	CPUs                  string                                  `json:"cpus,omitempty"`
	AdoptComposeProject   bool                                    `json:"adopt_compose_project,omitempty"`
	HTTPService           string                                  `json:"http_service,omitempty"`
	SecurityObservability bool                                    `json:"security_observability,omitempty"`
	MonitoringIntegration bool                                    `json:"monitoring_integration,omitempty"`
	ReviewedStack         *stackkitcommand.ApplicationStackResult `json:"reviewed_stack,omitempty"`
}

func applicationAgentOperation(op string) (agentpb.StackKitOperation, bool) {
	m := map[string]agentpb.StackKitOperation{StackKitLifecycleApplicationInspect: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_INSPECT, StackKitLifecycleApplicationAdopt: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_ADOPT, StackKitLifecycleApplicationVerify: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_VERIFY, StackKitLifecycleApplicationRelease: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_RELEASE, StackKitLifecycleApplicationControl: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL}
	if v, ok := applicationStackAgentOperations[op]; ok {
		return v, true
	}
	v, ok := m[op]
	return v, ok
}
func IsApplicationLifecycleOperation(op string) bool {
	_, ok := applicationAgentOperation(op)
	return ok
}
func validateApplicationLifecycleRequest(req *StackKitLifecycleRequest) error {
	if IsApplicationStackLifecycleOperation(req.Operation) {
		return validateApplicationStackRequest(req)
	}
	if req.Application != nil && (req.Application.Profile != "" || req.Application.OwnApplicationName != "" || req.Application.ReviewedStack != nil || req.Application.HTTPPort != 0 || req.Application.NoOutbound || req.Application.MemoryMiB != 0 || req.Application.CPUs != "" || req.Application.AdoptComposeProject || req.Application.HTTPService != "" || req.Application.SecurityObservability || req.Application.MonitoringIntegration) {
		return fmt.Errorf("the in-place application profile carries no Stack it binding")
	}
	if req.Application == nil || req.Application.ServerID == "" || req.Application.ExpectedServiceRevision <= 0 || req.ServiceID == "" || req.ServiceKey != "smart-home" {
		return fmt.Errorf("application lifecycle requires a retained exact service/source binding")
	}
	if req.Operation == StackKitLifecycleApplicationAdopt && (req.Application.ReviewedPlan == nil || req.Application.PlanJobID == "") {
		return fmt.Errorf("application adopt requires the retained reviewed plan")
	}
	if req.Operation == StackKitLifecycleApplicationAdopt {
		if err := validateAdoptConsent(req); err != nil {
			return err
		}
	}
	if req.Operation == StackKitLifecycleApplicationRelease {
		if !stackkitcommand.ValidApplicationAdoptionID(req.Application.ExpectedAdoptionGrant) || req.Application.ExpectedPlanDigest == "" {
			return fmt.Errorf("application release requires the exact node adoption identity and plan digest")
		}
	}
	if req.Operation != StackKitLifecycleApplicationInspect && req.Operation != StackKitLifecycleApplicationVerify && !req.OwnerApproved {
		return fmt.Errorf("application mutation requires Owner approval")
	}
	return nil
}
func applicationCommand(req StackKitLifecycleRequest, release stackkitrelease.Release) (*agentpb.StackKitCommand, error) {
	c, err := stackKitLifecycleCommand(req.DurableJobID, req, release)
	if err != nil {
		return nil, err
	}
	c.ApplicationContainerId = req.Application.ContainerID
	if req.Operation != StackKitLifecycleApplicationInspect && req.Operation != StackKitLifecycleApplicationVerify {
		c.ApplicationOperationId = req.DurableJobID
	}
	if req.Operation == StackKitLifecycleApplicationAdopt {
		c.ApplicationPlanDigest = req.Application.ReviewedPlan.PlanDigest
	}
	if req.Operation == StackKitLifecycleApplicationRelease {
		c.ApplicationAdoptionId = req.Application.ExpectedAdoptionGrant
	}
	c.ApplicationAction = req.Application.Action
	if req.Application.ReleasePin == nil || !proto.Equal(c.Release, req.Application.ReleasePin) {
		return nil, fmt.Errorf("reviewed application release pin changed")
	}
	return c, stackkitcommand.ValidateCommand(c)
}
func runApplicationLifecycleJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	if cfg.Services == nil {
		return NewConfigError(fmt.Errorf("application aggregate authority is unavailable"))
	}
	if IsApplicationStackLifecycleOperation(req.Operation) {
		return runApplicationStackJob(ctx, cfg, job, q, req, release)
	}
	if req.Operation == StackKitLifecycleApplicationControl {
		return NewPermanentError(fmt.Errorf("an adopted application is started, stopped and restarted by a governed action only"))
	}
	head, err := cfg.Services.ReadServiceEventHead(ctx, req.TenantID, req.ServiceID)
	if err != nil {
		return NewPermanentError(err)
	}
	if head.Service.StackID != req.StackID || head.Service.ServerID != req.Application.ServerID || ApplicationContainerIdentity(head.Service) != req.Application.ContainerID {
		return NewPermanentError(fmt.Errorf("application source identity changed"))
	}
	if head.Service.Metadata["application_adoption_job_id"] == job.ID {
		return nil
	}
	if req.Operation == StackKitLifecycleApplicationRelease &&
		applicationReleaseAlreadyProjected(head.Service, req.Application.ContainerID, req.Application.ExpectedAdoptionGrant, req.Application.ExpectedPlanDigest) {
		return nil
	}
	if head.Service.MutationLock.Locked() && req.Operation != StackKitLifecycleApplicationInspect && req.Operation != StackKitLifecycleApplicationVerify {
		return NewPermanentError(fmt.Errorf("application is locked"))
	}
	command, err := applicationCommand(req, release)
	if err != nil {
		return NewPermanentError(err)
	}
	if req.Operation != StackKitLifecycleApplicationInspect && req.Operation != StackKitLifecycleApplicationVerify {
		if cfg.ApplicationAuthorize == nil {
			return NewConfigError(fmt.Errorf("application operate authority is unavailable"))
		}
		if err := cfg.ApplicationAuthorize(contextWithJobAuthorization(ctx, job), req.TenantID, req.OwnerID, req.Application.ServerID); err != nil {
			return NewPermanentError(fmt.Errorf("application operate authority denied: %w", err))
		}
	}
	// If a receipt was durably stored before projection failed, reconcile it
	// without repeating the host mutation. Otherwise the CLI journals operation ID.
	var evidence stackkitcommand.ApplicationEvidence
	if raw := job.Snapshot().Result["application_result_proof"]; raw != nil {
		encoded, _ := json.Marshal(raw)
		var result agentpb.StackKitResult
		if err = json.Unmarshal(encoded, &result); err != nil {
			return NewPermanentError(err)
		}
		if err = stackkitcommand.ValidateResult(&result, command); err != nil {
			return NewPermanentError(err)
		}
		evidence, err = stackkitcommand.ParseApplicationEvidence(command, &result)
		if err != nil {
			return NewPermanentError(err)
		}
	} else {
		sent, _, err := commandSentBefore(ctx, cfg.Sender, req.TenantID, command.CommandId, command.Operation)
		if err != nil {
			return NewResourceError(err)
		}
		// What the server got before a restart counts, also when its own report
		// moved the revision since. A release always requires the exact node
		// adoption grant, plan digest and projection fence (tolerating only
		// routine Guard heartbeats and consent narrowing) and fails closed if
		// the grant is absent, superseded by re-adoption, or altered.
		if req.Operation == StackKitLifecycleApplicationRelease {
			if !applicationReleaseMatchesGrant(head, req.Application) {
				return NewPermanentError(fmt.Errorf("application review revision is stale"))
			}
		} else if sent == nil && head.Revision != req.Application.ExpectedServiceRevision {
			return NewPermanentError(fmt.Errorf("application review revision is stale"))
		}
		if sent == nil && req.Operation == StackKitLifecycleApplicationAdopt {
			if err = useApplicationConsent(ctx, job, q, req.Application.Consent, time.Now()); err != nil {
				return err
			}
		}
		result, sendErr := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, req.TenantID, req.AgentID, command)
		if sendErr != nil {
			return NewResourceError(sendErr)
		}
		if err = stackkitcommand.ValidateResult(result, command); err != nil {
			return NewPermanentError(err)
		}
		if !result.Success {
			normalized, normalizeErr := normalizeStackKitLifecycleResult(req, result)
			if normalizeErr != nil {
				return NewPermanentError(normalizeErr)
			}
			job.replaceResult(keepApplicationConsentMarks(job, normalized))
			var refusal struct {
				Data struct {
					SchemaVersion string   `json:"schemaVersion"`
					ReasonCode    string   `json:"reasonCode"`
					Message       string   `json:"message"`
					UserGuidance  []string `json:"userGuidance"`
				} `json:"data"`
			}
			_ = json.Unmarshal(result.CommandResultJson, &refusal)
			if message := refusal.Data.Message; refusal.Data.SchemaVersion == "stackkit.actionable-error/v1" && message != "" && len(message) <= 2048 {
				for _, guidance := range refusal.Data.UserGuidance {
					if len(message)+len(guidance) > 4096 {
						break
					}
					message += " " + guidance
				}
				return NewPermanentError(fmt.Errorf("application lifecycle refused (%s): %s", refusal.Data.ReasonCode, message))
			}
			return NewPermanentError(fmt.Errorf("application lifecycle refused; review the operation evidence and authorize this exact container through its local StackKits Owner before preparing a new assessment"))
		}
		evidence, err = stackkitcommand.ParseApplicationEvidence(command, result)
		if err != nil {
			return NewPermanentError(err)
		}
		if req.Application.ReviewedPlan != nil && req.Operation == StackKitLifecycleApplicationAdopt && !stackkitcommand.SameApplicationSource(*req.Application.ReviewedPlan, evidence) {
			return NewPermanentError(fmt.Errorf("application result changed approved source or preservation contract"))
		}
		normalized, err := normalizeStackKitLifecycleResult(req, result)
		if err != nil {
			return NewPermanentError(err)
		}
		normalized["application_evidence"] = stackkitcommand.ApplicationEvidenceMap(evidence)
		normalized["application_binding"] = req.Application
		// Preserve exact attested bytes rather than regenerating JSON from the
		// read projection. Reconciliation validates this same authenticated proof.
		normalized["application_result_proof"] = result
		job.replaceResult(keepApplicationConsentMarks(job, normalized))
		syncer := q.executionSnapshotSyncer()
		if syncer == nil {
			return NewConfigError(fmt.Errorf("durable application receipt persistence is unavailable"))
		}
		if err = syncer(ctx, job.Snapshot()); err != nil {
			return NewResourceError(err)
		}
	}
	if req.Application.ReviewedPlan != nil && req.Operation == StackKitLifecycleApplicationAdopt && !stackkitcommand.SameApplicationSource(*req.Application.ReviewedPlan, evidence) {
		return NewPermanentError(fmt.Errorf("application durable receipt differs from approved source"))
	}
	if req.Operation == StackKitLifecycleApplicationInspect {
		return nil
	}
	if err := projectApplicationReceipt(ctx, cfg, job.ID, req, evidence); err != nil {
		return err
	}
	q.UpdateProgress(job.ID, 100, "Application lifecycle receipt verified and projected")
	return nil
}

// projectApplicationReceipt projects one verified application lifecycle
// receipt onto the service aggregate under the retained binding's fence. The
// managed job and the RIL executor-bound service primitives share it; the
// operation id (job or RIL execution) marks the receipt as projected.
func projectApplicationReceipt(ctx context.Context, cfg StackKitLifecycleConfig, operationID string, req StackKitLifecycleRequest, evidence stackkitcommand.ApplicationEvidence) error {
	head, err := cfg.Services.ReadServiceEventHead(ctx, req.TenantID, req.ServiceID)
	if err != nil {
		return NewPermanentError(err)
	}
	if head.Service.StackID != req.StackID || head.Service.ServerID != req.Application.ServerID || ApplicationContainerIdentity(head.Service) != req.Application.ContainerID {
		return NewPermanentError(fmt.Errorf("application source changed before receipt projection"))
	}
	if head.Service.Metadata["application_adoption_job_id"] == operationID {
		return nil
	}
	if req.Operation == StackKitLifecycleApplicationRelease &&
		applicationReleaseAlreadyProjected(head.Service, evidence.Source.ContainerID, req.Application.ExpectedAdoptionGrant, req.Application.ExpectedPlanDigest) {
		return nil
	}
	if !applicationProjectionFence(head, req.Application) {
		return NewPermanentError(fmt.Errorf("application receipt retained but newer service intent requires review before projection"))
	}
	if req.Operation == StackKitLifecycleApplicationRelease {
		if !applicationReleaseMatchesGrant(head, req.Application) ||
			evidence.PlanDigest != req.Application.ExpectedPlanDigest {
			return NewPermanentError(fmt.Errorf("application receipt retained but newer service intent requires review before projection"))
		}
	}
	metadata := maps.Clone(head.Service.Metadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["application_adoption"] = stackkitcommand.ApplicationEvidenceMap(evidence)
	metadata["application_adoption_job_id"] = operationID
	switch req.Operation {
	case StackKitLifecycleApplicationAdopt:
		if evidence.OperationID != operationID || !stackkitcommand.ValidApplicationAdoptionID(evidence.OperationID) {
			return NewPermanentError(fmt.Errorf("application adopt receipt lacks exact node adoption identity"))
		}
		metadata["application_adoption_id"] = evidence.OperationID
		metadata[controlplane.ServiceApplicationConsentKey] = ApplicationConsentMap(req.Application.Consent)
	case StackKitLifecycleApplicationRelease:
		metadata["application_adoption_id"] = req.Application.ExpectedAdoptionGrant
		// The rights end here; a later adoption asks again.
		delete(metadata, controlplane.ServiceApplicationConsentKey)
		delete(metadata, controlplane.ServiceExpectedEffectKey)
	}
	management := "managed"
	var capabilities []string
	if req.Operation == StackKitLifecycleApplicationRelease {
		management = "observed"
		capabilities = []string{}
	} else {
		for _, op := range evidence.AdmittedOperations {
			if op == "start" || op == "stop" || op == "restart" {
				capabilities = append(capabilities, op)
			}
		}
	}
	patch := controlplane.ServiceRuntime{ManagementState: management, Metadata: metadata, Capabilities: capabilities}
	if req.Operation == StackKitLifecycleApplicationAdopt {
		patch.DesiredState = head.Service.ObservedState
	}
	if req.Operation == StackKitLifecycleApplicationControl {
		patch.DesiredState = evidence.PowerState
	}
	// Preserve measured runtime dimensions: adoption and release assert ownership,
	// not health. The next Guard observation supplies current measured state.
	_, err = cfg.Services.ApplyServiceEvent(ctx, controlplane.ServiceEvent{TenantID: req.TenantID, ServiceID: req.ServiceID, ExpectedRevision: &head.Revision, Authority: controlplane.ServiceEventAuthorityControlPlane, Source: "stackkit-application-adoption", ReasonCode: req.Operation, EnforceIdentityBinding: true, Runtime: patch, Evidence: map[string]any{"job_id": operationID, "plan_digest": evidence.PlanDigest, "receipt": stackkitcommand.ApplicationEvidenceMap(evidence)}})
	if err != nil {
		return NewResourceError(err)
	}
	return nil
}

// ApplicationIntentRevision is stamped by the existing aggregate writer for
// control-plane changes. Guard samples retain it only for the same exact source.
func ApplicationIntentRevision(service *controlplane.ServiceRuntime) int64 {
	if service == nil {
		return 0
	}
	data, _ := json.Marshal(service.Metadata["application_intent_revision"])
	var revision int64
	_ = json.Unmarshal(data, &revision)
	return revision
}

// ApplicationSourceRevisionMatches reports whether head still represents the
// exact reviewed service row bound by binding, allowing only mechanical Guard
// inventory_revision restamps when binding carries ExpectedMaterialRevision.
// Only draft review may use this comparison. Dispatch always requires the
// exact revision that the current inventory and the owner's approval admitted.
func ApplicationSourceRevisionMatches(head *controlplane.ServiceEventResult, binding *ApplicationLifecycleBinding) bool {
	if head == nil || binding == nil || binding.ExpectedServiceRevision <= 0 {
		return false
	}
	if binding.ExpectedMaterialRevision < 0 || binding.ExpectedMaterialRevision > binding.ExpectedServiceRevision {
		return false
	}
	if binding.ExpectedMaterialRevision == 0 {
		return head.Revision == binding.ExpectedServiceRevision
	}
	return head.Revision >= binding.ExpectedServiceRevision &&
		controlplane.ServiceMaterialRevision(head) == binding.ExpectedMaterialRevision
}

func applicationProjectionFence(head *controlplane.ServiceEventResult, binding *ApplicationLifecycleBinding) bool {
	if head.Service.MutationLock.Locked() || head.Revision < binding.ExpectedServiceRevision {
		return false
	}
	// Older retained requests cannot infer a semantic baseline.
	if binding.ExpectedManagementState == "" {
		return head.Revision == binding.ExpectedServiceRevision
	}
	jobID, _ := head.Service.Metadata["application_adoption_job_id"].(string)
	return ApplicationIntentRevision(head.Service) == binding.ExpectedIntentRevision &&
		head.Service.ManagementState == binding.ExpectedManagementState &&
		head.Service.DesiredState == binding.ExpectedDesiredState && jobID == binding.ExpectedAdoptionJobID
}

// ApplicationAdoptionGrant returns the exact node adoption operation ID
// recorded on service when it was adopted. No guessed or fallback binding
// is derived when that identity is absent or invalid.
func ApplicationAdoptionGrant(service *controlplane.ServiceRuntime) string {
	if service == nil || service.Metadata["application_adoption"] == nil {
		return ""
	}
	id, _ := service.Metadata["application_adoption_id"].(string)
	if !stackkitcommand.ValidApplicationAdoptionID(id) {
		return ""
	}
	return id
}

// ApplicationPlanDigest returns the signed adoption plan digest retained on
// service, or "" when absent.
func ApplicationPlanDigest(service *controlplane.ServiceRuntime) string {
	evidence, ok := serviceApplicationEvidence(service)
	if !ok {
		return ""
	}
	return evidence.PlanDigest
}

// ApplicationConsentDigest returns the sealed consent digest retained on
// service, or "" when no consent document is stored.
func ApplicationConsentDigest(service *controlplane.ServiceRuntime) string {
	consent := ServiceApplicationConsent(service)
	if consent == nil {
		return ""
	}
	return consent.Digest
}

func serviceApplicationEvidence(service *controlplane.ServiceRuntime) (stackkitcommand.ApplicationEvidence, bool) {
	if service == nil || service.Metadata["application_adoption"] == nil {
		return stackkitcommand.ApplicationEvidence{}, false
	}
	raw, err := json.Marshal(service.Metadata["application_adoption"])
	if err != nil {
		return stackkitcommand.ApplicationEvidence{}, false
	}
	var evidence stackkitcommand.ApplicationEvidence
	if json.Unmarshal(raw, &evidence) != nil {
		return stackkitcommand.ApplicationEvidence{}, false
	}
	return evidence, true
}

func applicationReleaseAlreadyProjected(service *controlplane.ServiceRuntime, containerID, grant, planDigest string) bool {
	if service == nil || service.ManagementState != "observed" || containerID == "" || grant == "" || planDigest == "" {
		return false
	}
	if ApplicationAdoptionGrant(service) != grant {
		return false
	}
	evidence, ok := serviceApplicationEvidence(service)
	return ok &&
		evidence.ProfileRef == stackkitcommand.HomeAssistantAdoptionProfile &&
		evidence.Status == "released" &&
		evidence.Source.ContainerID == containerID &&
		evidence.PlanDigest == planDigest
}

func applicationReleaseMatchesGrant(head *controlplane.ServiceEventResult, binding *ApplicationLifecycleBinding) bool {
	if head == nil || head.Service == nil || binding == nil ||
		binding.ExpectedAdoptionGrant == "" || binding.ExpectedPlanDigest == "" {
		return false
	}
	if !applicationProjectionFence(head, binding) {
		return false
	}
	if ApplicationAdoptionGrant(head.Service) != binding.ExpectedAdoptionGrant {
		return false
	}
	if ApplicationConsentDigest(head.Service) != binding.ExpectedConsentDigest {
		return false
	}
	current, ok := serviceApplicationEvidence(head.Service)
	return ok &&
		head.Service.ManagementState == "managed" &&
		current.ProfileRef == stackkitcommand.HomeAssistantAdoptionProfile &&
		current.Status == "verified" &&
		current.Source.ContainerID == binding.ContainerID &&
		current.PlanDigest == binding.ExpectedPlanDigest
}

// ApplicationContainerIdentity consumes the exact collector identity. Names,
// images, ports and project labels never stand in for a full container ID.
func ApplicationContainerIdentity(service *controlplane.ServiceRuntime) string {
	if service == nil {
		return ""
	}
	return controlplane.ServiceContainerIdentity(*service)
}

// ApplicationAdoptionRelease admits only the exact producer release catalog.
// A pre-adoption release cannot advertise executable adoption.
func ApplicationAdoptionRelease() (*agentpb.StackKitReleasePin, error) {
	return applicationAdoptionPin(configuredTargetStackKitRelease)
}

// CachedApplicationAdoptionRelease answers the same question for read
// projections from CachedTargetStackKitRelease; execution admits afresh.
func CachedApplicationAdoptionRelease() (*agentpb.StackKitReleasePin, error) {
	return applicationAdoptionPin(CachedTargetStackKitRelease)
}

func applicationAdoptionPin(resolve func() (*stackkitrelease.Release, error)) (*agentpb.StackKitReleasePin, error) {
	release, err := resolve()
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("published StackKits application release is unavailable")
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, err
	}
	for _, op := range []string{"application.inspect", "application.adopt", "application.verify", "application.release", "application.control"} {
		if err = catalog.Dispatchable(op); err != nil {
			return nil, err
		}
	}
	if err = stackkitcommand.RequireApplicationAdoptionRelease(catalog); err != nil {
		return nil, err
	}
	return grpcserver.StackKitReleasePinFor(*release), nil
}
