// Package jobs provides async job processing for kombifyHomelab.
// This file holds the job-handler config, the DestroyHandler, default-handler
// registration, and the StackKit runtime-action/identity-handoff helpers.
// The provision and deploy handlers live in focused sibling files:
//   - provision_handler.go: ProvisionHandler + its phase helpers
//   - deploy_handler.go: DeployHandler + rollout phases + artifact generation
//   - payload.go: job-payload parsing + worker requirement checks
//   - managed_runtime.go: managed VM lease target resolution + spec hydration
//   - stackkit_spec.go: StackKits handoff-spec serialization + hydration
//   - ui_converter.go, terraform.go, errors.go: conversion + error helpers
package jobs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// Step IDs that match the frontend task list in tasks.ts
// IMPORTANT: These are UNIFIER steps - they run BEFORE any server exists!
const (
	StepValidate      = "validate"       // Validating configuration
	StepSaveConfig    = "save_config"    // Saving your configuration
	StepFindStackKit  = "find_stackkit"  // Finding the best StackKit
	StepUnifyServices = "unify_services" // Identifying services & best practices
	StepUnifyNetwork  = "unify_network"  // Configuring network settings
	StepUnifySecurity = "unify_security" // Setting up security configuration
	StepUnifyAuth     = "unify_auth"     // Configuring authentication
	StepCreateSpec    = "create_spec"    // Creating deployment spec

	// Rollout (deploy) steps
	StepValidateWorkers    = "validate_workers"                          // Validating worker availability
	StepGenerateUnified    = "generate_unified"                          // Creating final UnifiedSpec
	StepPersistUnified     = "persist_unified"                           // Persisting unified-spec.yaml
	StepGenerateIaC        = "generate_iac"                              // Generating IaC files
	StepCreateLease        = "create_lease"                              // Creating or binding managed VM lease
	StepPrepareRollout     = "prepare_rollout"                           // Preparing rollout from persisted specs
	StepRuntimeConnected   = "runtime_connected"                         // Managed runtime target is reachable enough for orchestration
	StepTelemetryHandshake = "telemetry_handshake"                       // Initial runtime telemetry handshake
	StepSimulationGate     = string(runtimeaction.ActionSimulateUpdate)  // Validating rollout against simulation gate
	StepPortAdmission      = "port_admission"                            // Reserving compiler-declared runtime listeners
	StepStackKitPrepare    = "stackkit_prepare"                          // Running StackKits CLI prepare contract
	StepDockerReady        = "docker_ready"                              // Docker runtime prepared by StackKits CLI
	StepOpenTofuReady      = "opentofu_ready"                            // OpenTofu ready for StackKits CLI
	StepTerramateReady     = "terramate_ready"                           // Terramate ready when the StackKit lifecycle requires it
	StepTelemetryReady     = "telemetry_ready"                           // Runtime telemetry ready for Day-2/RIL operations
	StepRolloutRunner      = string(runtimeaction.ActionStackKitRollout) // Running StackKits-owned rollout operation
	StepServiceInventory   = "service_inventory"                         // Reading service inventory after rollout
	StepVerifyRollout      = string(runtimeaction.ActionVerifyRollout)   // Verifying login-protected services
	StepRestoreDrill       = string(runtimeaction.ActionRestoreDrill)    // Verifying backup restore

	// Legacy steps for DestroyHandler (actual infrastructure operations)
	StepProvision = "provision" // Running OpenTofu operations
	StepFinalize  = "finalize"  // Cleanup and finalization

	leaseIDField                  = "lease_id"
	resourceGenerationDigestField = "resource_generation_digest"
	providerField                 = "provider"
	reasonField                   = "reason"
	resultStatusField             = "status"
	stackIDField                  = "stack_id"
	stepField                     = "step"
	tenantIDField                 = "tenant_id"

	// DestroyWorkspaceStateResultField records the exact terminal condition of
	// a destroy handler. A missing workspace is a valid local outcome, but the
	// control plane still needs to retire its own stack projection.
	DestroyWorkspaceStateResultField = "destroy_workspace_state"
	DestroyWorkspaceStateAbsent      = "absent"
	DestroyWorkspaceStateRemoved     = "removed"
	// DestroyProjectionReconciledResultField is durable evidence that the
	// configured projection reconciler retired the exact requested stack.
	DestroyProjectionReconciledResultField = "destroy_projection_reconciled"
	// PortTeardownSnapshotResultField contains the server-generated immutable
	// release batch captured before a destroy enters process-local execution.
	PortTeardownSnapshotResultField = "port_teardown_snapshot"
	// PortTeardownReleasedResultField binds completed claim release to the exact
	// durable snapshot digest consumed after terminal absence proof.
	PortTeardownReleasedResultField = "port_teardown_released"
)

// ProvisionConfig holds configuration for provisioning operations.
type ProvisionConfig struct {
	// WorkDir is the base directory for OpenTofu workspaces
	WorkDir string
	// SpecBaseDir overrides where persisted specs are written.
	// When empty, defaults to ~/.homelab/stacks/<stack-id>/.
	// Primarily used for tests.
	SpecBaseDir string
	// SpecFiles keeps the managed spec files durable outside the instance's
	// local disk. When nil, the local directory is the only copy.
	SpecFiles SpecFileStore
	// RuntimeActions wires managed VM leases, simulation gates, and rollout verification.
	RuntimeActions RuntimeActions
	// RecordManagedProvider stores the provider that took over a home's order in
	// the home's configuration.
	RecordManagedProvider func(ctx context.Context, tenantID, stackID, provider string) error
	// StackKitCommander dispatches closed lifecycle commands to the enrolled
	// node Agent. When configured, deploy apply uses this product boundary
	// instead of the retired embedded StackKits HTTP action server.
	StackKitCommander StackKitCommandSender
	StackKitLifecycle StackKitLifecycleConfig
	// ManagedStackKitInventory binds managed Cloud rollouts to control-plane
	// custody and the exact node-side Operations process. Cloud-kit apply is
	// unavailable when this authority is absent.
	ManagedStackKitInventory ManagedStackKitInventoryBuilder
	// StackKitNodeAgents resolves the enrolled agent that owns one node of a
	// multi-node kit, with its server and stored Guard capabilities. The
	// managed Modern rollout resolves both nodes through it; without it a
	// Modern rollout stops before init.
	StackKitNodeAgents StackKitNodeAgentResolver
	// StackKitServerPublicIPv4 reads a server's public IPv4 from its runtime
	// record; the Modern preflight refuses a Cloud server without one.
	StackKitServerPublicIPv4 StackKitServerPublicIPv4Resolver
	// FederationBindingIssuer issues the external inter-site link binding.
	// Without it a Modern rollout is refused before its first command
	// (link_issuer_unavailable).
	FederationBindingIssuer FederationBindingIssuer
	// PortInventory is the provider-neutral host-listener authority. It resolves
	// the current RuntimeServer generation internally; jobs never supply one.
	PortInventory portinventory.LifecycleAuthority
	// RequestHostInventory wakes the Guard's observation loop while port
	// admission waits for a verified baseline.
	RequestHostInventory func(context.Context, string, string, string, time.Time) error
	// FirstSetup reads what already runs on a server before its first setup.
	// Without it no rollout changes a server.
	FirstSetup FirstSetupAuthority
	// ManagedRuntimeTargetWaitTimeout bounds the cumulative enrollment wait.
	// Each observation has a smaller bounded attempt timeout; a pending target
	// yields the worker and resumes through the queue instead of polling inside
	// the handler.
	ManagedRuntimeTargetWaitTimeout time.Duration
	// ManagedRuntimeTargetPollInterval controls the delay between queue-backed
	// resolution attempts while enrollment remains pending.
	ManagedRuntimeTargetPollInterval time.Duration
	// RoutingStore supplies a revisioned desired-state overlay. Deploy applies
	// it after loading immutable intent and before deriving rollout artifacts.
	RoutingStore stackrouting.Store
	// SupportReplacement wires the closed free Memory Cube S support-replacement
	// store and step operators.
	SupportReplacement *SupportReplacementConfig
	// BackupNodeResolver addresses the server a stack runs on, at dispatch time
	// rather than at scan time.
	BackupNodeResolver BackupNodeResolver
	// RemoteCopies records the copy a paid plan adds to a home's backup.
	RemoteCopies RemoteCopyLedger
	// BackupDecommissioner revokes the stack's off-site backup token and starts
	// ordinary backup retention. The personal copy window waits for the
	// confirmed home end. Nil when no managed
	// backup provider is configured; such a runtime holds no off-site store.
	BackupDecommissioner BackupDecommissioner
	// OwnHomeAddress reads the address a stored homelab enrolled itself
	// (jobs.OwnHomeAddress of its configuration).
	OwnHomeAddress func(ctx context.Context, tenantID, stackID string) (string, error)
	// PendingHomeAddress inspects and commits the kombify.me address of a
	// newly created Proxmox VE guest before DeployHandler runs (platform-7rni.10.122).
	PendingHomeAddress PendingHomeAddressStore
	// AddressRelease gives a destroyed home's own kombify.me address up.
	AddressRelease AddressRelease
	// AddressKeep records the address a removal leaves to a detached home.
	AddressKeep AddressKeeper
	// OriginCertificates issues the managed kombify.me origin certificate of a
	// rollout (ADR-0047) and revokes it when the stack is destroyed. Nil when
	// custody is not configured; a managed kombify.me rollout then fails closed.
	OriginCertificates *originca.Service
	// AutoDeployAdmission is the canonical control-plane gate used before a
	// provision job may chain into DeployHandler. The hook must prove the exact
	// tenant/owner/stack/lease binding and a fresh Guard runtime. A missing hook
	// fails closed; provider allocation or an approved Worker is never enough.
	AutoDeployAdmission AutoDeployAdmission
	// NoWorkspaceDestroyReconciler retires the exact control-plane stack
	// projection after an explicitly requested destroy proves teardown complete.
	// It is intentionally a narrow callback: the jobs package never selects a
	// provider, deletes a provider resource, or touches legacy projections.
	NoWorkspaceDestroyReconciler NoWorkspaceDestroyReconciler
	// OfflineServerRetirer ends the custody of an owner server whose absence
	// the owner confirmed at destroy admission. Nil fails an offline removal
	// closed: no node-side removal runs and no custody ends.
	OfflineServerRetirer OfflineServerRetirer
	// DestroyReadmission admits a destroy job again at the start of each
	// attempt. Nil keeps the admission recorded at the request.
	DestroyReadmission DestroyReadmission
	// FederationLinks reads a Modern Homelab's link row for its renewal job
	// and to explain a lease failure during a read-only drift check.
	// Nil fails every renewal closed.
	FederationLinks FederationLinkReader
	// DriftServers provides read-only Guard observations after a failed Verify.
	DriftServers DriftServerReader
	// AdvancedIssuer is the installation's Advanced capability issuer. Every
	// managed rollout imports its trust bundle on the host after init; a
	// missing issuer fails the rollout closed instead of rolling out Standard.
	AdvancedIssuer AdvancedIssuer
	// RemoteEnrollment drives the durable connect-remote enrollment job. When
	// nil, the job type fails closed instead of pretending the SSH lane ran.
	RemoteEnrollment RemoteEnrollmentExecutor
}

type ManagedStackKitInventoryRequest struct {
	TenantID     string
	StackID      string
	ResolvedPlan []byte
	// Nodes is set for a multi-node kit and selects one channel per node.
	Nodes []ManagedStackKitNodeChannel
}

// ManagedStackKitNodeChannel is the Site, node and channel one node owns,
// plus optional Guard-observed host inventory facts for remote Fleet members.
type ManagedStackKitNodeChannel struct {
	ChannelRef    string
	SiteRef       string
	NodeRef       string
	ObservedFacts map[string]any
}

type ManagedStackKitInventoryBuilder interface {
	Build(context.Context, ManagedStackKitInventoryRequest) ([]byte, error)
}

// AutoDeployAdmissionRequest is the immutable identity envelope checked before
// a provision job can invoke rollout side effects.
type AutoDeployAdmissionRequest struct {
	ExistingServerID string
	StackID          string
	TenantID         string
	OwnerID          string
	LeaseID          string
	OperationID      string
}

// AutoDeployAdmission proves that a prepared managed runtime is currently safe
// to hand to DeployHandler. Implementations must be read-only.
type AutoDeployAdmission func(context.Context, AutoDeployAdmissionRequest) error

// BackupDecommissioner must be idempotent: a retried destroy calls it again.
type BackupDecommissioner func(ctx context.Context, tenantID, stackID, ownerID string) error

// NoWorkspaceDestroyReconcileRequest is the immutable ownership envelope for
// retiring a completed destroy projection. The handler derives every field
// from the durable job; callers cannot substitute a different stack.
type NoWorkspaceDestroyReconcileRequest struct {
	JobID         string
	CopiesWarning CopiesWarning
	StackID       string
	TenantID      string
	OwnerID       string
}

// NoWorkspaceDestroyReconciler reconciles the control-plane projection of an
// already requested, completed destroy. It must be idempotent and may return
// JobWaitError when its own durable authority is temporarily unavailable.
type NoWorkspaceDestroyReconciler func(context.Context, NoWorkspaceDestroyReconcileRequest) error

// DefaultProvisionConfig returns a default configuration.
func DefaultProvisionConfig() *ProvisionConfig {
	return &ProvisionConfig{
		WorkDir:     filepath.Join(os.TempDir(), "homelab-provision"),
		SpecBaseDir: defaultSpecBaseDir(),
	}
}

func normalizeProvisionConfig(cfg *ProvisionConfig) *ProvisionConfig {
	if cfg == nil {
		return DefaultProvisionConfig()
	}

	normalized := *cfg
	if normalized.WorkDir == "" {
		normalized.WorkDir = filepath.Join(os.TempDir(), "homelab-provision")
	}
	if normalized.SpecBaseDir == "" {
		normalized.SpecBaseDir = defaultSpecBaseDir()
	}
	return &normalized
}

func defaultSpecBaseDir() string {
	if dir := strings.TrimSpace(os.Getenv("HOMELAB_SPEC_BASE_DIR")); dir != "" {
		return filepath.Clean(dir)
	}
	if dataDir := strings.TrimSpace(os.Getenv("HOMELAB_DATA_DIR")); dataDir != "" {
		return filepath.Join(filepath.Clean(dataDir), "stacks")
	}
	return ""
}

func newSpecPersister(cfg *ProvisionConfig, job *Job) (*unifier.SpecPersister, error) {
	if job == nil {
		return nil, fmt.Errorf("spec persistence requires a job")
	}
	stackID := job.TargetID
	var p *unifier.SpecPersister
	if cfg != nil && cfg.SpecBaseDir != "" {
		var err error
		p, err = unifier.NewSpecPersisterWithPath(filepath.Join(cfg.SpecBaseDir, stackID))
		if err != nil {
			return nil, err
		}
		// Ensure tofu dir exists for later phases.
		if err := os.MkdirAll(filepath.Join(p.BaseDir, "tofu"), 0755); err != nil {
			return nil, fmt.Errorf("create tofu directory: %w", err)
		}
	} else {
		var err error
		p, err = unifier.NewSpecPersister(stackID)
		if err != nil {
			return nil, err
		}
	}
	if cfg == nil || cfg.SpecFiles == nil {
		return p, nil
	}
	// The local directory is a working copy; the stack's spec files live in
	// the control-plane database so a fresh instance (no persistent disk)
	// continues a stack prepared by an earlier one.
	snapshot := job.Snapshot()
	tenantID := firstJobString(snapshot.Payload, snapshot.Result, "tenant_id")
	if tenantID == "" {
		return nil, fmt.Errorf("durable spec persistence requires the job's tenant identity")
	}
	if err := p.AttachMirror(cfg.SpecFiles.SpecFiles(tenantID, stackID)); err != nil {
		return nil, err
	}
	return p, nil
}

// SpecFileStore is the durable custody of every stack's managed spec files.
type SpecFileStore interface {
	SpecFiles(tenantID, stackID string) unifier.SpecFileMirror
}

// ReconcileLeaseHandler decommissions the single managed runtime lease named in
// the job payload (lease_id/tenant_id/owner_id) via the provider control plane,
// WITHOUT running the stack's OpenTofu destroy. It is enqueued after a forced
// decommission of an unreachable runtime so the provider VM is freed out-of-band
// and does not keep billing. Reaching DecommissionManagedLeases is the
// leak-closing step; if no lease matches it is a safe no-op.
func ReconcileLeaseHandler(cfg *ProvisionConfig) JobHandler {
	cfg = normalizeProvisionConfig(cfg)
	return func(ctx context.Context, job *Job, q *Queue) error {
		job.setStep(StepCreateLease)
		result, err := destroyManagedRuntimeLeases(ctx, cfg, job, q)
		if err != nil {
			if isJobWaitError(err) {
				return err
			}
			return wrapProvisionCause(StepCreateLease, fmt.Errorf("managed runtime lease reconciliation failed: %w", err), managedServerDeletionDetails(err,
				"Could not decommission the managed runtime VPS. Provider resources were not marked destroyed; a retry will re-attempt cleanup."))
		}
		if result == nil || result.Decommissioned == 0 {
			q.UpdateProgress(job.ID, 100, "No managed runtime lease to reconcile")
			return nil
		}
		q.UpdateProgress(job.ID, 100, "Managed runtime lease reconciled")
		return nil
	}
}

// RegisterDefaultHandlers registers the default job handlers on a queue.
// This includes provision, destroy, and drift detection handlers.
func RegisterDefaultHandlers(q *Queue, cfg *ProvisionConfig) {
	cfg = normalizeProvisionConfig(cfg)

	// Core provisioning handlers
	q.RegisterHandler(JobTypeProvision, ProvisionHandler(cfg))
	q.RegisterHandler(JobTypeDeploy, DeployHandler(cfg))
	q.RegisterHandler(JobTypeDestroy, DestroyHandler(cfg))
	q.RegisterHandler(JobTypeReconcileLease, ReconcileLeaseHandler(cfg))
	q.RegisterHandler(JobTypeRemoteEnrollment, RemoteEnrollmentHandler(cfg))
	q.RegisterHandler(JobTypeBackup, BackupHandler(cfg))
	q.RegisterHandler(JobTypeSupportIONOSMemoryReplacement, SupportIONOSMemoryReplacementHandler(cfg))
	RegisterModernLinkRenewHandler(q, cfg)

	// Drift detection handlers
	driftCfg := &DriftCheckConfig{
		Sender:          cfg.StackKitCommander,
		AdvancedIssuer:  cfg.AdvancedIssuer,
		lifecycle:       cfg.StackKitLifecycle,
		federationLinks: cfg.FederationLinks,
		servers:         cfg.DriftServers,
	}
	RegisterDriftHandlers(q, driftCfg)
}
