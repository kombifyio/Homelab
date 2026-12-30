package stacks

import (
	"context"
	"errors"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/routes/trust"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
	"net/http"
	"strings"
	"time"
)

// synthesizeCreateRequest maps the wizard run onto the legacy create-stack
// wire shape so the create core (runtime fields, entitlement detection, kit
// normalization) applies unchanged.
func (h wizardRunHandlers) synthesizeCreateRequest(run *wizardRunState) createStackRequest {
	request := run.request
	options := map[string]interface{}{}
	for key, value := range request.Owner {
		if !isAllowedWizardOwnerOptionKey(key) {
			continue
		}
		options[key] = value
	}
	options[creationServerProvisionModeField] = wizardRunTransport(request)
	options["stackkit"] = request.Intent.KitAssignment.KitSlug
	if managed := request.Managed; managed != nil {
		if managed.RuntimeOfferingID != "" {
			options["runtime_offering_id"] = managed.RuntimeOfferingID
		}
		if managed.ProviderRegion != "" {
			options["provider_region"] = managed.ProviderRegion
		}
		if managed.IONOSDatacenter != "" {
			options["ionos_datacenter"] = managed.IONOSDatacenter
		}
	}
	if remote := request.Remote; remote != nil {
		if remote.Host != "" {
			options["server_remote_host"] = remote.Host
		}
		if remote.Port != nil && *remote.Port > 0 {
			options["server_remote_port"] = *remote.Port
		}
		if remote.User != "" {
			options["server_remote_user"] = remote.User
		}
		if remote.AuthMethod != "" {
			options["server_remote_auth_method"] = remote.AuthMethod
		}
		if remote.SSHKeyLabel != "" {
			options["server_remote_ssh_key_label"] = remote.SSHKeyLabel
		}
		if remote.UseSudo {
			options["server_remote_use_sudo"] = true
		}
	}
	providerID := ""
	if request.Managed != nil {
		providerID = request.Managed.ProviderID
	}
	return createStackRequest{
		Name:       request.Intent.Name,
		Mode:       stackModeEasy,
		ProviderID: providerID,
		Services:   request.Services,
		Options:    options,
	}
}

// wizardRunTransport resolves the run's provisioning lane; empty defaults to
// the self-host agent one-liner.
func wizardRunTransport(request wizardRunRequest) string {
	transport := strings.TrimSpace(request.Intent.Server.Transport)
	if transport == "" {
		return specv2.TransportInstallCommand
	}
	return transport
}

// dispatchWizardProvision starts the provision job (orchestrator when wired,
// legacy queued job otherwise) and returns its id. A same-key resume whose
// first delivery already dispatched reuses the existing provision job instead
// of double-dispatching. handled == true means an error response was written.
func (h wizardRunHandlers) dispatchWizardProvision(e *httpx.Event, run *wizardRunState, stack *persistedStack, jobSpec map[string]interface{}, ownerSpecAccess ownerSpecBootstrapAccess, preparedLease *jobs.ManagedLeaseRequest) (string, bool, bool) {
	autoDeploy := shouldStartRolloutAfterCreate(jobSpec)
	if stack.IdempotentReplay {
		if jobID := h.existingWizardProvisionJob(e.Request.Context(), run, stack.Id); jobID != "" {
			return jobID, autoDeploy, false
		}
	}
	if h.crud.orch == nil {
		jobID, err := h.crud.createQueuedJob(e, queuedJobParams{
			tenantID:    run.tenantID,
			jobType:     wizardRunProvisionJobType,
			stackID:     stack.Id,
			currentStep: wizardRunQueuedNoOrchStep,
			stackStatus: wizardRunStateProvisioning,
		})
		if err != nil {
			h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, "provision_dispatch_failed")
			_ = httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to create job", nil)
			return "", false, true
		}
		return jobID, false, false
	}
	startCtx, cancel := context.WithTimeout(wikiInstallContext(e, run.ownerID, run.tenantID), 30*time.Second)
	defer cancel()
	jobID, err := h.crud.orch.ProvisionStackWithOptions(stack.Id, jobSpec, orchestrator.ProvisionStackOptions{
		AutoDeploy:           autoDeploy,
		OwnerSpecBootstrap:   ownerSpecRuntimeBootstrap(ownerSpecAccess),
		RequestContext:       startCtx,
		OwnerID:              run.ownerID,
		StackName:            stack.Name,
		TenantID:             run.tenantID,
		PreparedManagedLease: preparedLease,
	})
	if err != nil {
		if errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
			_ = managedWikiInstallRefusal(e)
			return "", false, true
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			_ = httpx.Error(e, refusal.Status, refusal.Code, refusal.Message, refusal.Details)
			return "", false, true
		}
		h.crud.markStackProvisionStartFailed(e.Request.Context(), stack.Id, run.tenantID)
		h.recordWizardRunFailure(e.Request.Context(), run, controlplane.WizardRun{StackID: stack.Id}, "provision_dispatch_failed")
		_ = httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Failed to start provisioning", map[string]any{
			ownerSpecAuditReasonKey: err.Error(),
		})
		return "", false, true
	}
	return jobID, autoDeploy, false
}

// existingWizardProvisionJob returns the newest provision job for the stack,
// or "" when none exists (dispatch is still needed).
func (h wizardRunHandlers) existingWizardProvisionJob(ctx context.Context, run *wizardRunState, stackID string) string {
	if h.crud.jobStore == nil {
		return ""
	}
	jobs, err := h.crud.jobStore.ListJobsByStack(ctx, run.tenantID, stackID, 50)
	if err != nil {
		return ""
	}
	newestID := ""
	var newestAt time.Time
	for _, job := range jobs {
		if job.Type != wizardRunProvisionJobType && job.Type != wizardRunDeployJobType {
			continue
		}
		if newestID == "" || job.CreatedAt.After(newestAt) {
			newestID = job.ID
			newestAt = job.CreatedAt
		}
	}
	return newestID
}

// mintWizardPairing mints the store pairing token + registration job for the
// run's server. The wizard UI polls the pairing job for the registration
// token, so a mint failure is a hard error (the stack itself already exists;
// retrying with the same Idempotency-Key resumes and mints a fresh token).
func (h wizardRunHandlers) mintWizardPairing(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, stackName string, projection *specv2.Projection) (trust.MintedStackPairing, bool) {
	if h.cfg.Trust.Workers == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Pairing store unavailable", wizardRunDetails(
				"wizard_pairing_unavailable", true,
				"Pairing unavailable",
				"The worker pairing store is not configured; the server registration token cannot be minted.",
			))
		return trust.MintedStackPairing{}, true
	}
	nodeRole := ""
	if roles := run.request.Intent.Server.Roles; len(roles) > 0 {
		nodeRole = specv2.NormalizeRole(roles[0])
	}
	params := trust.PairingTokenParams{
		Name:                   strings.TrimSpace(stackName + " " + projection.NodeID),
		StackID:                stack.ID,
		SpecNodeID:             projection.NodeID,
		ServerProvisioningMode: wizardRunTransport(run.request),
		EnvironmentClass:       run.request.Intent.Server.EnvironmentClass,
		NodeRole:               nodeRole,
		StackKit:               wizardRunKitSlug(run.request, projection),
		Services:               run.request.Services,
	}
	if remote := run.request.Remote; remote != nil {
		params.ServerRemoteHost = remote.Host
		params.ServerRemotePort = remote.Port
		params.ServerRemoteUser = remote.User
		params.ServerRemoteAuthMethod = remote.AuthMethod
		params.ServerRemoteSSHKeyLabel = remote.SSHKeyLabel
		params.ServerRemoteUseSudo = remote.UseSudo
	}
	var minted trust.MintedStackPairing
	var err error
	if run.key != "" {
		minted, err = h.prepareKeyedWizardPairing(e.Request.Context(), run, stack, params)
	} else {
		minted, err = trust.MintStackPairingToken(e.Request.Context(), h.cfg.Trust, run.tenantID, run.ownerID, stack, params)
	}
	if err != nil || minted.JobID == "" {
		// The answer stays generic; the log and the 5xx report name the cause.
		cause := err
		if cause == nil {
			cause = errors.New("pairing preparation returned no job")
		}
		httpx.RecordDependencyFailure(e, "wizard_runs.pairing", cause)
		details := wizardRunDetails(
			"wizard_pairing_failed", true,
			"Server registration not prepared",
			"The run's persisted state is kept. Retry with the same Idempotency-Key to mint a fresh registration token.",
		)
		details[creationStackIDField] = stack.ID
		details[creationOperationsURLField] = homelabDashboardURL()
		_ = httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"Failed to prepare server registration", details)
		return minted, true
	}
	return minted, false
}

// wizardRunKitSlug resolves the kit slug for pairing metadata: the found kit
// on found runs, the joined spec's kit on joins.
func wizardRunKitSlug(request wizardRunRequest, projection *specv2.Projection) string {
	if slug := strings.TrimSpace(request.Intent.KitAssignment.KitSlug); slug != "" {
		return slug
	}
	if kit, ok := projection.Spec["kit"].(map[string]any); ok {
		if slug, ok := kit["slug"].(string); ok {
			return slug
		}
	}
	return ""
}
