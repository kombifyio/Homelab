package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"strings"
	"time"
)

func (o *DefaultSupportReplacementStepOps) DecommissionCube(ctx context.Context, tenantID, ownerID, stackID, leaseID, generationID string) (string, error) {
	if o == nil || o.Decommissioner == nil {
		return "", fmt.Errorf("managed lease decommissioner is not configured")
	}
	if o.DB == nil {
		return "", fmt.Errorf("support replacement DB is not configured")
	}
	var leaseRaw []byte
	var existingOpID, existingStatus string
	err := o.withProviderTenantTx(ctx, tenantID, true, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `
			SELECT lease_json
			FROM techstack_vm_leases
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, leaseID).Scan(&leaseRaw); err != nil {
			return fmt.Errorf("load lease %q for decommission digest: %w", leaseID, err)
		}
		_ = tx.QueryRowContext(ctx, `
			SELECT operation_id, status
			FROM provider_operations
			WHERE tenant_id = $1
			  AND lease_id = $2
			  AND operation = 'decommission'
			  AND command_json #>> '{command,resource_generation_id}' = $3
			ORDER BY updated_at DESC
			LIMIT 1
		`, tenantID, leaseID, generationID).Scan(&existingOpID, &existingStatus)
		return nil
	})
	if err != nil {
		return "", err
	}
	if existingOpID != "" && (existingStatus == "pending" || existingStatus == "running" || existingStatus == "succeeded") {
		return existingOpID, nil
	}
	var lease vmlease.Lease
	if err := json.Unmarshal(leaseRaw, &lease); err != nil {
		return "", fmt.Errorf("decode lease %q for decommission digest: %w", leaseID, err)
	}
	digest, err := vmleases.ResourceGenerationDigest(tenantID, lease)
	if err != nil {
		return "", fmt.Errorf("compute resource generation digest for lease %q: %w", leaseID, err)
	}
	res, err := o.Decommissioner.DecommissionManagedLeases(ctx, ManagedLeaseDecommissionRequest{
		StackID:                  stackID,
		TenantID:                 tenantID,
		OwnerID:                  ownerID,
		LeaseID:                  leaseID,
		ResourceGenerationDigest: digest,
	})
	if err != nil {
		return "", err
	}
	if res != nil && len(res.Proofs) > 0 && strings.TrimSpace(res.Proofs[0].ReceiptRef) != "" {
		return res.Proofs[0].ReceiptRef, nil
	}
	return "decommission:" + leaseID, nil
}

func (o *DefaultSupportReplacementStepOps) VerifyAbsenceAndRelease(ctx context.Context, tenantID, leaseID, generationID string) error {
	if o == nil || o.DB == nil {
		return fmt.Errorf("support replacement DB is not configured")
	}
	trimmedGenID := strings.TrimSpace(generationID)
	if _, parseErr := uuid.Parse(trimmedGenID); parseErr != nil {
		return fmt.Errorf("verify absence and release evidence: invalid resource_generation_id %q: %w", generationID, parseErr)
	}
	var released, absent bool
	err := o.withProviderTenantTx(ctx, tenantID, true, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT
				EXISTS (
					SELECT 1
					FROM managed_runtime_capacity_release_facts
					WHERE tenant_id = $1
					  AND lease_id = $2
					  AND resource_generation_id = $3::uuid
				),
				(
					EXISTS (
						SELECT 1
						FROM provider_absence_observations AS obs
						JOIN provider_operations AS op
						  ON op.tenant_id = obs.tenant_id
						 AND op.operation_id = obs.operation_id
						WHERE obs.tenant_id = $1
						  AND op.lease_id = $2
						  AND (op.command_json #>> '{command,resource_generation_id}')::uuid = $3::uuid
						  AND obs.observation = 'absent'
						  AND obs.source = 'provider_api'
					)
					OR EXISTS (
						SELECT 1
						FROM managed_runtime_capacity_release_facts AS fact
						WHERE fact.tenant_id = $1
						  AND fact.lease_id = $2
						  AND fact.resource_generation_id = $3::uuid
						  AND fact.release_authority = 'resource_free_teardown'
					)
				)
		`, tenantID, leaseID, trimmedGenID).Scan(&released, &absent)
	})
	if err != nil {
		return fmt.Errorf("verify absence and release evidence: %w", err)
	}
	if !released || !absent {
		return fmt.Errorf("lease %q generation %q awaiting provider absence (%v) and capacity release (%v)", leaseID, generationID, absent, released)
	}
	return nil
}

func (o *DefaultSupportReplacementStepOps) RevokeStagedOriginCertificate(ctx context.Context, state SupportReplacementState) error {
	if o == nil {
		return nil
	}
	cp, err := o.loadCheckpoint(ctx, state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if strings.TrimSpace(cp.DestOriginCertID) == "" {
		return nil
	}
	if o.OriginCertificates == nil {
		return originca.ErrUnavailable
	}
	if err := o.OriginCertificates.RevokeCertificate(ctx, cp.DestOriginCertID); err != nil {
		return err
	}
	if o.DB != nil {
		return o.withProviderTenantTx(ctx, state.TenantID, false, func(tx *sql.Tx) error {
			_, execErr := tx.ExecContext(ctx, `
				UPDATE managed_runtime_support_replacements
				SET checkpoint_json = COALESCE(checkpoint_json, '{}'::jsonb)
				    - 'dest_origin_cert_id'
				    - 'dest_origin_cert_hosts'
				    - 'dest_origin_cert_sha256'
				    - 'dest_origin_cert_not_after'
				WHERE tenant_id = $1 AND replacement_id = $2
			`, state.TenantID, state.ReplacementID)
			return execErr
		})
	}
	return nil
}

func (o *DefaultSupportReplacementStepOps) FenceBothCubes(ctx context.Context, state SupportReplacementState, reason string) error {
	if o == nil || o.Sender == nil {
		return fmt.Errorf("fence both cubes: StackKitCommandSender is not configured")
	}
	fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	execCtx, _, err := o.loadExecContext(fenceCtx, state, false)
	if err != nil {
		return fmt.Errorf("fence both cubes: %w", err)
	}
	services := filterStoppableServiceKeys(execCtx.StoppableServices)
	if len(services) == 0 {
		return fmt.Errorf("fence both cubes: no stoppable services resolved for stack %q", state.StackID)
	}
	type target struct {
		role     string
		serverID string
		specPath string
	}
	targets := []target{{role: unwindSideSource, serverID: strings.TrimSpace(state.SourceServerID), specPath: execCtx.SpecPath}}
	if dst := strings.TrimSpace(state.DestinationServerID); dst != "" {
		targets = append(targets, target{role: unwindSideDestination, serverID: dst, specPath: execCtx.DestinationSpecPath})
	}
	var errs []error
	for _, tgt := range targets {
		if tgt.serverID == "" {
			errs = append(errs, fmt.Errorf("fence %s: server id is missing", tgt.role))
			continue
		}
		agentID, resolveErr := o.resolveServerAgentID(fenceCtx, state.TenantID, tgt.serverID)
		if resolveErr != nil {
			errs = append(errs, fmt.Errorf("fence %s (%s): %w", tgt.role, tgt.serverID, resolveErr))
			continue
		}
		for _, svc := range services {
			cmd := execCtx.command(freshCommandID(state.ReplacementID+"-fence-conflict-"+tgt.serverID+"-"+svc), agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP, tgt.specPath, stackKitWriteCommandTimeout)
			cmd.OwnerApproved, cmd.ServiceKey = true, svc
			if _, sendErr := o.validateAndSend(fenceCtx, state.TenantID, agentID, cmd); sendErr != nil {
				errs = append(errs, fmt.Errorf("fence %s (%s) service %q: %w", tgt.role, tgt.serverID, svc, sendErr))
			}
		}
	}
	return errors.Join(errs...)
}

func (o *DefaultSupportReplacementStepOps) resolveServerAgentID(ctx context.Context, tenantID, serverID string) (string, error) {
	if o == nil || o.DB == nil {
		return "", fmt.Errorf("support replacement DB is not configured")
	}
	var workerID sql.NullString
	err := o.withProviderTenantTx(ctx, tenantID, true, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT worker_id FROM servers WHERE tenant_id = $1 AND id = $2
		`, tenantID, serverID).Scan(&workerID)
	})
	if err != nil {
		return "", fmt.Errorf("resolve server worker_id: %w", err)
	}
	if !workerID.Valid || strings.TrimSpace(workerID.String) == "" {
		return "", fmt.Errorf("server %q has no enrolled worker_id", serverID)
	}
	return strings.TrimSpace(workerID.String), nil
}

type preDispatchValidationError struct {
	Operation agentpb.StackKitOperation
	Err       error
}

func (e *preDispatchValidationError) Error() string {
	return fmt.Sprintf("validate StackKit command %v: %v", e.Operation, e.Err)
}

func (e *preDispatchValidationError) Unwrap() error {
	return e.Err
}

type definiteStepCommandError struct {
	Operation agentpb.StackKitOperation
	ExitCode  int32
	Stderr    string
}

func (e *definiteStepCommandError) Error() string {
	return fmt.Sprintf("command %v failed (exit %d): %s", e.Operation, e.ExitCode, e.Stderr)
}

func (o *DefaultSupportReplacementStepOps) validateAndSend(ctx context.Context, tenantID, agentID string, cmd *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if o == nil || o.Sender == nil {
		return nil, &preDispatchValidationError{Err: fmt.Errorf("StackKitCommandSender is not configured")}
	}
	if cmd == nil {
		return nil, &preDispatchValidationError{Err: fmt.Errorf("command is required")}
	}
	if err := stackkitcommand.ValidateCommand(cmd); err != nil {
		return nil, &preDispatchValidationError{Operation: cmd.Operation, Err: err}
	}
	res, err := sendStackKitCommandBoundedForTenant(ctx, o.Sender, tenantID, agentID, cmd)
	if err != nil {
		return nil, err
	}
	if res != nil && !res.Success {
		return res, &definiteStepCommandError{
			Operation: cmd.Operation,
			ExitCode:  res.ExitCode,
			Stderr:    strings.TrimSpace(res.Stderr),
		}
	}
	return res, nil
}
