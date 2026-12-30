package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The household setup of one application (catalog operations application.tailor
// and application.tailor.preview). The preview names the settings the setup
// would change and writes nothing; the setup needs Owner approval.
const (
	StackKitLifecycleApplicationSetup        = "application_setup"
	StackKitLifecycleApplicationSetupPreview = "application_setup_preview"
)

// ApplicationSetupPreviewResultField is the ApplicationSetup a preview
// answered. It never becomes the record of the deployment.
const ApplicationSetupPreviewResultField = "application_setup_preview"

// Reasons Homelab itself gives for a household setup that did not happen.
// StackKits' own reasons (tailoring_*) stand beside them unchanged.
const (
	ApplicationSetupReleaseUnavailable = "application_setup_release_unavailable"
	applicationSetupServiceLocked      = "service_locked"
	applicationSetupDenied             = "application_operate_denied"
	applicationSetupNoAnswer           = "application_setup_no_answer"
	applicationSetupGuardUpdate        = "guard_update_required"
	applicationSetupResultInvalid      = "application_setup_result_invalid"
)

// ApplicationSetupCatalogOperations are the operations the pinned release must
// dispatch before Homelab offers the household setup of an application.
func ApplicationSetupCatalogOperations() []string {
	return []string{stackkitcommand.ApplicationTailorPreviewOperation, stackkitcommand.ApplicationTailorOperation}
}

// IsApplicationSetupOperation reports a household setup or its preview.
func IsApplicationSetupOperation(operation string) bool {
	return operation == StackKitLifecycleApplicationSetup || operation == StackKitLifecycleApplicationSetupPreview
}

// validateApplicationSetupRequest: the setup needs Owner approval and its
// preview takes none. Both name one service and its workload, nothing else.
func validateApplicationSetupRequest(req *StackKitLifecycleRequest) error {
	if approved := req.Operation == StackKitLifecycleApplicationSetup; req.OwnerApproved != approved {
		return fmt.Errorf("%s requires explicit Owner approval and %s takes none", StackKitLifecycleApplicationSetup, StackKitLifecycleApplicationSetupPreview)
	}
	if !stackkitcommand.ValidTailoringWorkload(req.WorkloadRef) || req.ServiceID == "" {
		return fmt.Errorf("%s requires one service and its canonical workload ref", req.Operation)
	}
	if req.DryRun || req.Offline || req.ServiceKey != "" || len(req.CandidateSpecJSON) != 0 {
		return fmt.Errorf("%s takes no other input", req.Operation)
	}
	return nil
}

func runApplicationSetupJob(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req StackKitLifecycleRequest, release stackkitrelease.Release) error {
	run := applicationSetupRun{cfg: cfg, job: job, req: req, preview: req.Operation == StackKitLifecycleApplicationSetupPreview}
	if err := run.admit(ctx, release); err != nil {
		return err
	}
	command, err := applicationSetupCommand(req, release)
	if err != nil {
		return NewPermanentError(err)
	}
	job.setStep("stackkit_dispatch")
	q.UpdateProgress(job.ID, 10, "Dispatching "+req.Operation)
	result, err := sendStackKitCommandBoundedForTenant(ctx, cfg.Sender, req.TenantID, req.AgentID, command)
	var outdated *agentcontrol.MissingCapabilityError
	if errors.As(err, &outdated) {
		return NewPermanentError(errors.Join(run.refuse(applicationSetupGuardUpdate), err))
	}
	if err != nil {
		// The setup reads the application before it writes, so the owner may
		// ask for it again.
		return NewResourceError(errors.Join(run.refuse(applicationSetupNoAnswer), err))
	}
	return run.finish(q, command, result)
}

type applicationSetupRun struct {
	cfg     StackKitLifecycleConfig
	job     *Job
	req     StackKitLifecycleRequest
	preview bool
}

// admit checks the service, the pinned release and, for the setup, the lock
// and the right to operate the server, all as they are now.
func (run applicationSetupRun) admit(ctx context.Context, release stackkitrelease.Release) error {
	if run.cfg.Services == nil {
		return NewConfigError(errors.New("application aggregate authority is unavailable"))
	}
	head, err := run.cfg.Services.ReadServiceEventHead(ctx, run.req.TenantID, run.req.ServiceID)
	if err != nil {
		return NewPermanentError(err)
	}
	if head.Service.StackID != run.req.StackID {
		return NewPermanentError(errors.New("application setup source identity changed"))
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return NewPermanentError(errors.Join(run.refuse(ApplicationSetupReleaseUnavailable), err))
	}
	for _, operation := range ApplicationSetupCatalogOperations() {
		if err := catalog.Dispatchable(operation); err != nil {
			return NewPermanentError(errors.Join(run.refuse(ApplicationSetupReleaseUnavailable), err))
		}
	}
	if run.preview {
		return nil
	}
	if head.Service.MutationLock.Locked() {
		return NewPermanentError(run.refuse(applicationSetupServiceLocked))
	}
	if run.cfg.ApplicationAuthorize == nil {
		return NewConfigError(errors.New("application operate authority is unavailable"))
	}
	if err := run.cfg.ApplicationAuthorize(contextWithJobAuthorization(ctx, run.job), run.req.TenantID, run.req.OwnerID, head.Service.ServerID); err != nil {
		return NewPermanentError(errors.Join(run.refuse(applicationSetupDenied), err))
	}
	return nil
}

func applicationSetupCommand(req StackKitLifecycleRequest, release stackkitrelease.Release) (*agentpb.StackKitCommand, error) {
	command, err := stackKitLifecycleCommand(req.DurableJobID, req, release)
	if err != nil {
		return nil, err
	}
	// The node knows its kit and home; the command names the workload alone.
	command.Stackkit, command.StackName, command.Domain, command.ExpectedSpecHash = "", "", "", ""
	return command, stackkitcommand.ValidateCommand(command)
}

// finish keeps the ids and states of the answer. Its titles, facts and every
// text of a refusal stay behind.
func (run applicationSetupRun) finish(q *Queue, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if err := stackkitcommand.ValidateResult(result, command); err != nil {
		return NewPermanentError(errors.Join(run.refuse(applicationSetupResultInvalid), err))
	}
	if !result.Success {
		if failure := typedStackKitFailureFromResult(result); failure.ReasonCode != "" {
			return NewPermanentError(run.refuse(failure.ReasonCode))
		}
		return NewPermanentError(run.refuse(applicationSetupResultInvalid))
	}
	answer, err := stackkitcommand.ParseApplicationTailoring(command, result)
	if err != nil {
		return NewPermanentError(errors.Join(run.refuse(applicationSetupResultInvalid), err))
	}
	settings, complete := make([]interface{}, 0, len(answer.Settings)), true
	for _, setting := range answer.Settings {
		complete = complete && setting.State != stackkitcommand.TailoredSettingPlanned
		settings = append(settings, map[string]interface{}{"id": setting.ID, "state": setting.State})
	}
	setup := map[string]interface{}{"complete": complete, "settings": settings, "reported_at": time.Now().UTC().Format(time.RFC3339)}
	base := run.result(true)
	if run.preview {
		base[ApplicationSetupPreviewResultField] = setup
	} else {
		base[ApplicationSetupResultField] = map[string]interface{}{run.req.WorkloadRef: setup}
	}
	run.job.replaceResult(base)
	q.UpdateProgress(run.job.ID, 100, run.req.Operation+" answered")
	return nil
}

func (run applicationSetupRun) result(success bool) map[string]interface{} {
	return map[string]interface{}{
		schemaVersionField: lifecycleResultSchema, kitDeploymentIDField: run.req.StackID, operationField: run.req.Operation,
		"agent_id": run.req.AgentID, "service_action_receipt": StackKitServiceActionReceipt(run.req), "success": success,
	}
}

// refuse records a setup that did not happen and returns its reason as the
// job's typed failure.
func (run applicationSetupRun) refuse(reason string) error {
	run.job.replaceResult(run.result(false))
	return &StackKitLifecycleFailedError{Operation: run.req.Operation, Failure: typedStackKitFailure{ReasonCode: reason}}
}

// ApplicationSetupAnswer is what a setup or preview job found, nil while it
// runs or when it did not finish.
func ApplicationSetupAnswer(workloadRef string, result map[string]interface{}) *ApplicationSetup {
	record := mapFromInterface(result[ApplicationSetupResultField])
	if preview := result[ApplicationSetupPreviewResultField]; preview != nil {
		record = map[string]interface{}{workloadRef: preview}
	}
	if setup, reported := RecordedApplicationSetups(map[string]interface{}{ApplicationSetupResultField: record})[workloadRef]; reported {
		return &setup
	}
	return nil
}
