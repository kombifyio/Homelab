package stacks

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/routes/trust"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/specv2"
)

type resumeRemoteEnrollmentRequest struct {
	PairingJobID string `json:"pairing_job_id"`
	// Password refreshes the legacy wallet's stored SSH password. A deployment
	// that reads the kombify Wallet refuses it.
	Password string `json:"password"`
	// SSHWalletItemID rebinds the stack to another kombify Wallet node access
	// item before the retry. Legacy deployments refuse it.
	SSHWalletItemID string `json:"ssh_wallet_item_id,omitempty"`
}

// resumeRemoteEnrollment retries connect-remote Guard enrollment using the
// persisted stack connection binding and wallet custody. StackKit rollout is
// intentionally separate: this endpoint only re-runs the SSH connection lane.
func (h wizardRunHandlers) resumeRemoteEnrollment(e *httpx.Event) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.stacks.resume-remote-enrollment")
	if tenantErr != nil {
		return tenantErr
	}
	stackID := strings.TrimSpace(e.Request.PathValue("id"))
	if stackID == "" {
		return httpx.BadRequest(e, "stack id is required", nil)
	}
	if h.crud.stackStore == nil || h.cfg.Trust.Workers == nil || h.cfg.Trust.Jobs == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Remote SSH enrollment recovery is unavailable", wizardRunDetails(
				"remote_enrollment_resume_unavailable", true,
				"Recovery unavailable",
				"Retry when the control plane and pairing store are available.",
			))
	}
	stack, err := h.crud.stackStore.GetStack(e.Request.Context(), tenantID, stackID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "stack not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load stack", nil)
	}
	if strings.TrimSpace(stack.OwnerSubjectID) != ownerID {
		return httpx.NotFound(e, "stack not found")
	}
	mode := strings.ToLower(strings.TrimSpace(runtimeStringFromConfig(stack.Config, "server_provisioning_mode")))
	if mode != specv2.TransportConnectRemote {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"This stack is not configured for connect-remote enrollment", wizardRunDetails(
				"remote_enrollment_resume_wrong_mode", false,
				"Wrong connection mode",
				"Only connect-remote stacks can resume SSH enrollment on the persisted connection.",
			))
	}

	// An agent retries only toward the target the person entered themselves.
	// The stored target alone, or the Node already planned in the inventory,
	// is no proof of that (platform-x21l30).
	if preenrollment.AgentCall(e.Request.Context()) && !preenrollment.PersonEntered(stack.Config) {
		return preenrollment.Refuse(e)
	}

	var req resumeRemoteEnrollmentRequest
	if decodeErr := decodeStrictJSONBody(e.Request.Body, &req); decodeErr != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid remote enrollment resume request", map[string]any{
			detailsKeyReasonCode: "invalid_remote_enrollment_resume_body",
		})
	}

	run := &wizardRunState{
		tenantID: tenantID,
		ownerID:  ownerID,
	}
	// The stack connects over SSH (checked above). Without the transport the
	// run counts as an install command and its enrollment is never started.
	run.request.Intent.Server.Transport = specv2.TransportConnectRemote
	if h.cfg.KombifyWallet != nil {
		if denial := h.rebindRemoteWalletItem(e.Request.Context(), run, stack, req); denial != nil {
			return denial.Write(e)
		}
	} else if strings.TrimSpace(req.SSHWalletItemID) != "" {
		return kombifywallet.ItemUnsupported().Write(e)
	} else if password := strings.TrimSpace(req.Password); password != "" {
		remote := &wizardRunRemoteParams{
			Host:       runtimeStringFromConfig(stack.Config, "server_remote_host"),
			User:       runtimeStringFromConfig(stack.Config, "server_remote_user"),
			AuthMethod: "password",
			Password:   password,
			UseSudo:    remoteUseSudoFromConfig(stack.Config),
		}
		if rawPort := stack.Config["server_remote_port"]; rawPort != nil {
			switch typed := rawPort.(type) {
			case int:
				remote.Port = &typed
			case float64:
				port := int(typed)
				remote.Port = &port
			}
		}
		run.request.Remote = remote
		run.remoteTargetFromStorage = true
		if err := h.persistWizardRemoteConnectionBinding(e.Request.Context(), run, stackID); err != nil {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
				"Could not refresh the persisted SSH password", wizardRunDetails(
					"remote_enrollment_password_persist_failed", true,
					"Password not saved",
					err.Error(),
				))
		}
	}

	if _, credErr := h.resolveWizardRemoteCredentials(e.Request.Context(), run, stackID); credErr != nil {
		if denial := walletDenialOrNil(credErr); denial != nil {
			return denial.Write(e)
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Persisted remote SSH credentials are unavailable", wizardRunDetails(
				"remote_enrollment_credentials_missing", true,
				"Connection credentials missing",
				credErr.Error(),
			))
	}

	nodeRole := remoteEnrollmentNodeRole(stack)
	specNodeID := joinSpecNodeIDFromStack(stack)
	if specNodeID == "" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"The joined Node projection is unavailable for remote enrollment recovery", wizardRunDetails(
				"remote_enrollment_join_projection_missing", true,
				"Joined Node unavailable",
				"Reload the deployment and retry adding the Node before resuming SSH enrollment.",
			))
	}
	plannedServerID, ensureErr := h.crud.persistJoinServerIntent(
		e.Request.Context(),
		run.ownerID,
		run.tenantID,
		stack,
		&specv2.Projection{NodeID: specNodeID},
		specv2.TransportConnectRemote,
		runtimeStringFromConfig(stack.Config, "server_remote_host"),
	)
	if ensureErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"Failed to reserve the Node inventory for remote enrollment", wizardRunDetails(
				"remote_enrollment_server_intent_failed", true,
				"Node inventory unavailable",
				"Retry when the canonical server inventory is available.",
			))
	}
	// One connection at a time: a retry of an unfinished one takes that job up
	// again instead of installing on the same server twice.
	minted := h.unfinishedRemoteEnrollment(e.Request.Context(), tenantID, stackID)
	if minted.JobID == "" {
		var handled bool
		if minted, handled = h.mintRemoteEnrollmentPairing(e, run, stack, nodeRole, specNodeID); handled {
			return nil
		}
	}
	h.startWizardRemoteEnrollment(e, run, stackID, minted, plannedServerID)

	return httpx.Success(e, http.StatusAccepted, map[string]any{
		recoveryResponseSuccessKey:         true,
		specResponseMessageKey:             "Remote SSH enrollment retry accepted",
		recoveryResponseKitDeploymentIDKey: stackID,
		"pairing_job_id":                   minted.JobID,
		wizardRunPlannedServerID:           plannedServerID,
		"server_remote_host":               runtimeStringFromConfig(stack.Config, "server_remote_host"),
		"server_remote_user":               runtimeStringFromConfig(stack.Config, "server_remote_user"),
		"server_remote_port":               stack.Config["server_remote_port"],
		"server_remote_auth_method":        runtimeStringFromConfig(stack.Config, "server_remote_auth_method"),
		"server_remote_credential_item_id": runtimeStringFromConfig(stack.Config, stackConfigKeyRemoteCredentialItemID),
		"server_remote_credential_ref": firstNonEmpty(
			runtimeStringFromConfig(stack.Config, "server_remote_credential_ref"),
			runtimeStringFromConfig(stack.Config, "server_remote_ssh_key_label"),
		),
	})
}

func remoteEnrollmentNodeRole(stack *controlplane.Stack) string {
	if stack == nil {
		return "foundation"
	}
	spec, ok := stack.Config[stackConfigKeySpecV2].(map[string]any)
	if !ok {
		return "foundation"
	}
	nodes, ok := spec["nodes"].([]any)
	if !ok || len(nodes) == 0 {
		return "foundation"
	}
	last, ok := nodes[len(nodes)-1].(map[string]any)
	if !ok {
		return "foundation"
	}
	roles, ok := last["roles"].([]any)
	if !ok || len(roles) == 0 {
		return "foundation"
	}
	return specv2.NormalizeRole(strings.TrimSpace(stringFromAny(roles[0])))
}

func (h wizardRunHandlers) unfinishedRemoteEnrollment(ctx context.Context, tenantID, stackID string) trust.MintedStackPairing {
	recent, err := h.cfg.Trust.Jobs.ListJobsByStack(ctx, tenantID, stackID, 50)
	if err != nil {
		return trust.MintedStackPairing{}
	}
	for _, job := range recent {
		if job.Type != string(jobs.JobTypeRemoteEnrollment) {
			continue
		}
		switch jobs.JobState(job.State) {
		case jobs.JobStatePending, jobs.JobStateWaiting, jobs.JobStateRunning:
			return trust.MintedStackPairing{JobID: job.ID, Reused: true}
		}
	}
	return trust.MintedStackPairing{}
}

func (h wizardRunHandlers) mintRemoteEnrollmentPairing(e *httpx.Event, run *wizardRunState, stack *controlplane.Stack, nodeRole, specNodeID string) (trust.MintedStackPairing, bool) {
	params := trust.PairingTokenParams{
		Name:                   strings.TrimSpace(stack.Name + " remote-ssh"),
		StackID:                stack.ID,
		SpecNodeID:             specNodeID,
		ServerProvisioningMode: specv2.TransportConnectRemote,
		NodeRole:               nodeRole,
		ServerRemoteHost:       runtimeStringFromConfig(stack.Config, "server_remote_host"),
		ServerRemoteUser:       runtimeStringFromConfig(stack.Config, "server_remote_user"),
		ServerRemoteAuthMethod: runtimeStringFromConfig(stack.Config, "server_remote_auth_method"),
		ServerRemoteSSHKeyLabel: firstNonEmpty(
			runtimeStringFromConfig(stack.Config, "server_remote_credential_ref"),
			runtimeStringFromConfig(stack.Config, "server_remote_ssh_key_label"),
		),
		ServerRemoteUseSudo: remoteUseSudoFromConfig(stack.Config),
	}
	if rawPort := stack.Config["server_remote_port"]; rawPort != nil {
		switch typed := rawPort.(type) {
		case int:
			params.ServerRemotePort = &typed
		case float64:
			port := int(typed)
			params.ServerRemotePort = &port
		}
	}
	minted, err := trust.MintStackPairingToken(e.Request.Context(), h.cfg.Trust, run.tenantID, run.ownerID, stack, params)
	if err != nil || minted.JobID == "" {
		_ = httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"Failed to prepare remote SSH enrollment", wizardRunDetails(
				"remote_enrollment_pairing_failed", true,
				"Enrollment not prepared",
				"Retry when the pairing store is available.",
			))
		return minted, true
	}
	return minted, false
}

// rebindRemoteWalletItem handles the resume request of a deployment that reads
// the kombify Wallet. A plaintext password is refused; an item id rebinds the
// stack's persisted connection to that node access item before the retry.
func (h wizardRunHandlers) rebindRemoteWalletItem(ctx context.Context, run *wizardRunState, stack *controlplane.Stack, req resumeRemoteEnrollmentRequest) *kombifywallet.Denial {
	if strings.TrimSpace(req.Password) != "" {
		return kombifywallet.ItemRequired()
	}
	itemID := strings.TrimSpace(req.SSHWalletItemID)
	if itemID == "" {
		return nil
	}
	if !kombifywallet.IsItemID(itemID) {
		return kombifywallet.ItemInvalid()
	}
	remote := &wizardRunRemoteParams{
		Host:            runtimeStringFromConfig(stack.Config, "server_remote_host"),
		User:            runtimeStringFromConfig(stack.Config, "server_remote_user"),
		AuthMethod:      runtimeStringFromConfig(stack.Config, "server_remote_auth_method"),
		SSHWalletItemID: itemID,
		UseSudo:         remoteUseSudoFromConfig(stack.Config),
	}
	switch typed := stack.Config["server_remote_port"].(type) {
	case int:
		remote.Port = &typed
	case float64:
		port := int(typed)
		remote.Port = &port
	}
	run.request.Remote = remote
	run.request.Intent.Server.Transport = specv2.TransportConnectRemote
	run.remoteTargetFromStorage = true
	defer func() { run.request.Remote = nil }()
	if err := h.persistWizardRemoteConnectionBinding(ctx, run, stack.ID); err != nil {
		if denial := walletDenialOrNil(err); denial != nil {
			return denial
		}
		return kombifywallet.ItemInvalid()
	}
	return nil
}
