package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"strings"
	"time"
)

func (o *DefaultSupportReplacementStepOps) EnsureDestinationGuardEnrolled(ctx context.Context, state SupportReplacementState) (string, error) {
	if o == nil || o.DB == nil {
		return "", fmt.Errorf("support replacement DB is not configured")
	}
	var workerID sql.NullString
	var connState, lifecycle string
	var createdAt, seenAt time.Time
	var opStatus, opPhase, opErrCode, opErrMsg string
	err := o.withProviderTenantTx(ctx, state.TenantID, true, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `
			SELECT worker_id, connection_state, lifecycle_state, created_at, COALESCE(last_heartbeat_at, created_at)
			FROM servers
			WHERE tenant_id = $1 AND id = $2
		`, state.TenantID, state.DestinationServerID).Scan(&workerID, &connState, &lifecycle, &createdAt, &seenAt); err != nil {
			return fmt.Errorf("inspect destination server Guard enrollment: %w", err)
		}
		if strings.TrimSpace(state.DestinationOperationID) != "" {
			if opErr := tx.QueryRowContext(ctx, `
				SELECT
					op.status,
					op.phase,
					COALESCE(head.receipt_json #>> '{reason,code}', ''),
					COALESCE(head.receipt_json #>> '{reason,message}', '')
				FROM provider_operations AS op
				LEFT JOIN provider_operation_receipts AS head
				  ON head.tenant_id = op.tenant_id
				 AND head.operation_id = op.operation_id
				 AND head.sequence = op.head_sequence
				WHERE op.tenant_id = $1 AND op.operation_id = $2
			`, state.TenantID, state.DestinationOperationID).Scan(&opStatus, &opPhase, &opErrCode, &opErrMsg); opErr != nil && !errors.Is(opErr, sql.ErrNoRows) {
				return fmt.Errorf("inspect destination provision operation: %w", opErr)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if opStatus == "failed" || opStatus == "denied" || opPhase == "failed" || opPhase == "denied" {
		return "", fmt.Errorf("destination provision operation %q terminated (%s/%s %s: %s)", state.DestinationOperationID, opStatus, opPhase, opErrCode, opErrMsg)
	}
	switch lifecycle {
	case "failed", "decommissioning", "decommissioned":
		return "", fmt.Errorf("destination server %q entered terminal lifecycle_state %q", state.DestinationServerID, lifecycle)
	}
	if !workerID.Valid || strings.TrimSpace(workerID.String) == "" || connState != "connected" {
		timeout := o.EnrollmentTimeout
		if timeout <= 0 {
			timeout = 15 * time.Minute
		}
		// A server that was there before counts from its last sign.
		if seenAt.After(createdAt) {
			createdAt = seenAt
		}
		if !createdAt.IsZero() && time.Since(createdAt) > timeout {
			return "", fmt.Errorf("destination server %q timed out awaiting Guard enrollment (state=%q, op_status=%q)", state.DestinationServerID, connState, opStatus)
		}
		return "", &JobWaitError{
			Reason:      WaitReasonManagedRuntimeEnrollment,
			Message:     fmt.Sprintf("destination server %q is awaiting Guard enrollment (state=%q, op_status=%q)", state.DestinationServerID, connState, opStatus),
			ResumeAfter: 15 * time.Second,
			Cause:       fmt.Errorf("destination server %q is not yet enrolled/connected on Guard (state=%q)", state.DestinationServerID, connState),
		}
	}
	return strings.TrimSpace(workerID.String), nil
}

// InspectSource reads the plan of the source, and from it the inventory the
// kit needs on the destination.
func (o *DefaultSupportReplacementStepOps) InspectSource(ctx context.Context, state SupportReplacementState) error {
	if state.DestinationLeaseID == "" || state.DestinationServerID == "" || state.DestinationResourceGeneration == "" {
		return fmt.Errorf("support replacement %q requires a complete destination identity", state.ReplacementID)
	}
	execCtx, cp, err := o.loadExecContext(ctx, state, true)
	if err != nil {
		return err
	}
	if cp.SourcePlanHash != "" {
		return nil
	}
	command := execCtx.command(freshCommandID(state.ReplacementID+"-source-plan"), agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN, execCtx.SpecPath, stackKitReadCommandTimeout)
	command.OutputDirectory = "deploy"
	result, err := o.validateAndSend(ctx, state.TenantID, execCtx.SourceAgentID, command)
	if err != nil {
		return fmt.Errorf("inspect source plan: %w", err)
	}
	if cp.SourcePlanHash, err = typedStackKitPlanHash(result); err != nil {
		return fmt.Errorf("parse source plan hash: %w", err)
	}
	plan, _, err := stackkitcommand.ManagedBackupPlan(result, execCtx.StackKitInstanceID)
	if err != nil {
		return fmt.Errorf("read the source plan: %w", err)
	}
	if cp.DestinationInventory, err = o.Inventory.Build(ctx, ManagedStackKitInventoryRequest{TenantID: state.TenantID, StackID: state.StackID, ResolvedPlan: plan}); err != nil {
		return fmt.Errorf("build destination StackKits Inventory: %w", err)
	}
	cp.StackKit, cp.StackName, cp.StackKitInstanceID = execCtx.StackKit, execCtx.StackName, execCtx.StackKitInstanceID
	cp.SpecPath, cp.BoundSpecPath = execCtx.SpecPath, execCtx.BoundSpecPath
	cp.LocalSiteRef, cp.LocalNodeRef, cp.LocalExecutionChannelRef = execCtx.LocalBinding.SiteRef, execCtx.LocalBinding.NodeRef, execCtx.LocalBinding.ExecutionChannelRef
	cp.StoppableServices = execCtx.StoppableServices
	if len(execCtx.RouteHosts) > 0 {
		cp.RouteHosts = append([]string(nil), execCtx.RouteHosts...)
	}
	return o.persistCheckpoint(ctx, state, cp)
}

// ApplyIsolatedDestination starts the restored home. Its addresses still lead
// to the source.
func (o *DefaultSupportReplacementStepOps) ApplyIsolatedDestination(ctx context.Context, state SupportReplacementState, destAgentID string) error {
	execCtx, cp, err := o.loadExecContext(ctx, state, false)
	if err != nil {
		return err
	}
	if cp.DestinationApplied {
		return nil
	}
	if !cp.HomeRestored || cp.DestinationPlanHash == "" {
		return errors.New("the destination has no restored home to start")
	}
	request, err := o.destinationRequest(state, execCtx, cp, destAgentID)
	if err != nil {
		return err
	}
	request.InventoryJSON = nil
	if err = o.stageOriginCertificate(ctx, state, execCtx, &cp, request); err != nil {
		return err
	}
	request.Operation = StackKitLifecycleApply
	if request, err = NormalizeStackKitLifecycleRequest(request); err != nil {
		return fmt.Errorf("normalize isolated destination apply request: %w", err)
	}
	if err = renewCustomerRegistryPull(ctx, o.StackKitLifecycle, state.ReplacementID+"-dest-apply", request, execCtx.Release, map[string]interface{}{}); err != nil {
		return fmt.Errorf("renew customer registry pull for destination apply: %w", err)
	}
	result, _, err := dispatchTypedStackKitOperation(ctx, o.Sender, state.ReplacementID+"-dest-apply", request, execCtx.Release, func(command *agentpb.StackKitCommand) {
		command.ExpectedPlanHash = cp.DestinationPlanHash
	})
	if err != nil {
		return fmt.Errorf("isolated destination apply failed: %w", err)
	}
	normalized, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return fmt.Errorf("normalize isolated destination apply result: %w", err)
	}
	if status := strings.TrimSpace(stringFromInterface(normalized["status"])); status == string(runtimeaction.StatusCompletedDegraded) || status == string(runtimeaction.StatusFailed) {
		return fmt.Errorf("isolated destination apply returned status %q", status)
	}
	if degraded := appendApplyDegradedComponents(nil, normalized, execCtx.RouteHosts); len(degraded) > 0 {
		return fmt.Errorf("isolated destination apply completed degraded (%d incomplete units)", len(degraded))
	}
	cp.DestinationApplied = true
	return o.persistCheckpoint(ctx, state, cp)
}

// destinationRequest addresses the lifecycle commands of the destination.
func (o *DefaultSupportReplacementStepOps) destinationRequest(state SupportReplacementState, execCtx supportReplacementExecContext, cp SupportReplacementCheckpoint, destAgentID string) (StackKitLifecycleRequest, error) {
	if o.AdvancedIssuer == nil {
		return StackKitLifecycleRequest{}, fmt.Errorf("advanced capability issuer is not configured: %w", advancedissuer.ErrUnavailable)
	}
	trust := o.AdvancedIssuer.TrustBundle()
	if len(trust) == 0 {
		return StackKitLifecycleRequest{}, fmt.Errorf("advanced capability issuer returned an empty trust bundle: %w", advancedissuer.ErrUnavailable)
	}
	return StackKitLifecycleRequest{
		TenantID: state.TenantID, OwnerID: state.OwnerSubjectID, StackID: state.StackID, StackKitInstanceID: execCtx.StackKitInstanceID,
		AgentID: destAgentID, NodeRef: execCtx.LocalBinding.NodeRef, OwnerApproved: true,
		WorkingDirectory: defaultStackKitNodeWorkspace, SpecPath: execCtx.DestinationSpecPath,
		StackKit: execCtx.StackKit, StackName: execCtx.StackName,
		AdvancedTrustBundle: trust, InventoryJSON: cp.DestinationInventory,
	}, nil
}

// stageOriginCertificate gives the destination a certificate of its own. The
// source keeps the one in use until the switch: this one is neither tracked nor
// completed before FinalizeCutoverCustody.
func (o *DefaultSupportReplacementStepOps) stageOriginCertificate(ctx context.Context, state SupportReplacementState, execCtx supportReplacementExecContext, cp *SupportReplacementCheckpoint, request StackKitLifecycleRequest) error {
	if len(execCtx.RouteHosts) == 0 || !releaseRendersOriginCertificateRouter(execCtx.Release) || cp.DestOriginCertSHA256 != "" {
		return nil
	}
	if o.OriginCertificates == nil {
		return &OriginCertificateError{Stage: originStageConfiguration, Err: originca.ErrUnavailable}
	}
	hosts, err := managedOriginCertificateHosts(execCtx.RouteHosts, execCtx.DestPublicIP)
	if err != nil {
		return &OriginCertificateError{Stage: originStageHostnames, Err: err}
	}
	if cp.DestOriginCertID != "" {
		// An interrupted run issued it and never saw it installed.
		if err = o.OriginCertificates.RevokeCertificate(ctx, cp.DestOriginCertID); err != nil {
			return &OriginCertificateError{Stage: "custody", Err: err}
		}
	}
	request.Operation = StackKitLifecycleGenerate
	if request, err = NormalizeStackKitLifecycleRequest(request); err != nil {
		return &OriginCertificateError{Stage: "request", Err: err}
	}
	dispatcher, err := newAdvancedDispatcher(ctx, o.Sender, o.AdvancedIssuer, execCtx.Release, request)
	if err != nil {
		return &OriginCertificateError{Stage: originStageCapability, Err: err}
	}
	operations, err := dispatcher.require(stackKitStepOriginCertificateRequest, stackKitStepOriginCertificateInstall)
	if err != nil {
		return err
	}
	capability, err := dispatcher.issue(ctx, operations)
	if err != nil {
		return err
	}
	return o.issueOriginCertificate(ctx, state, cp, dispatcher, capability, hosts)
}

// issueOriginCertificate has the destination ask for its certificate and
// install it. The certificate belongs to the request of this run.
func (o *DefaultSupportReplacementStepOps) issueOriginCertificate(ctx context.Context, state SupportReplacementState, cp *SupportReplacementCheckpoint, dispatcher *advancedDispatcher, capability advancedissuer.Capability, hosts []string) error {
	requested, _, err := dispatcher.dispatch(ctx, freshCommandID(state.ReplacementID+"-dest-oca-request"), stackKitStepOriginCertificateRequest, capability, func(command *agentpb.StackKitCommand) {
		command.OriginHosts = append([]string(nil), hosts...)
	})
	if err != nil {
		return err
	}
	if requested.OriginRequest == nil {
		return &OriginCertificateError{Stage: "request", Err: fmt.Errorf("the destination node returned no CSR")}
	}
	cert, err := o.OriginCertificates.Issue(ctx, hosts, requested.OriginRequest.CSRPEM)
	if err != nil {
		return &OriginCertificateError{Stage: "issue", Err: err}
	}
	// Recorded before it is installed, so that a rollback always finds it.
	cp.DestOriginCertID = cert.ID
	cp.DestOriginCertHosts = append([]string(nil), cert.Hosts...)
	cp.DestOriginCertNotAfter = cert.ExpiresOn.UTC().Format(time.RFC3339)
	if err = o.persistCheckpoint(ctx, state, *cp); err != nil {
		return errors.Join(fmt.Errorf("persist staged destination origin certificate id: %w", err), o.OriginCertificates.RevokeCertificate(context.WithoutCancel(ctx), cert.ID))
	}
	installed, _, err := dispatcher.dispatch(ctx, freshCommandID(state.ReplacementID+"-dest-oca-install"), stackKitStepOriginCertificateInstall, capability, func(command *agentpb.StackKitCommand) {
		command.OriginCertificatePem = []byte(cert.PEM)
	})
	if err != nil {
		return err
	}
	evidence := installed.OriginInstall
	if evidence == nil || !originca.SameHosts(evidence.Hosts, hosts) || !evidence.NotAfter.Equal(cert.ExpiresOn) {
		return &OriginCertificateError{Stage: "install", Err: fmt.Errorf("the destination node did not confirm the issued certificate")}
	}
	cp.DestOriginCertSHA256 = evidence.CertificateSHA256
	return o.persistCheckpoint(ctx, state, *cp)
}

func (o *DefaultSupportReplacementStepOps) VerifyIsolatedDestination(ctx context.Context, state SupportReplacementState, destAgentID string) error {
	execCtx, cp, err := o.loadExecContext(ctx, state, false)
	if err != nil {
		return err
	}
	if cp.DestinationPlanHash == "" {
		return fmt.Errorf("isolated destination verify requires destination plan hash")
	}
	verifyCmd := execCtx.command(freshCommandID(state.ReplacementID+"-verify-isolated"), agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY, execCtx.DestinationSpecPath, stackKitReadCommandTimeout)
	verifyCmd.Offline, verifyCmd.ExpectedPlanHash = true, cp.DestinationPlanHash
	res, err := o.validateAndSend(ctx, state.TenantID, destAgentID, verifyCmd)
	if err != nil {
		return err
	}
	if _, err := stackkitcommand.ParseVerifyPlanEvidence(verifyCmd, res); err != nil {
		return fmt.Errorf("admit isolated verify plan evidence: %w", err)
	}
	return nil
}
