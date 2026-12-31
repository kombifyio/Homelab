package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

var ErrStackKitLifecycleUnavailable = errors.New("typed StackKits lifecycle is unavailable")

// ErrStackKitBackupCustodyManaged refuses an operator backup run, configure or
// restore for a kit whose server backs itself up every night. The backup
// status read and the owner-approved restore drill are not part of it.
var ErrStackKitBackupCustodyManaged = errors.New("the server of this StackKit runs its backups itself")

// ConfigureHomeRestore installs the authority that lets a deploy bring a lost
// home back from its copy. It is set before ConfigureStackKitCommander.
func (o *Orchestrator) ConfigureHomeRestore(authority jobs.HomeRestoreAuthority) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.homeRestore = authority
}

// keyRestoreSetUp gives a plain deploy of a home that is being restored the key
// of its next set-up, so a second request for it finds the first one's job. The
// caller holds o.mu.
func (o *Orchestrator) keyRestoreSetUp(ctx context.Context, stack *orchestratorStack, opts *ProvisionStackOptions) error {
	keys, ok := o.homeRestore.(interface {
		SetUpKey(ctx context.Context, tenantID, stackID string) (string, error)
	})
	if !ok || isEnrollmentResume(*opts) || isRolloutRetry(*opts) || isDeterministicExactRecovery(*opts) ||
		opts.RoutingIdempotencyKey != "" || opts.modernChange != nil {
		return nil
	}
	key, err := keys.SetUpKey(ctx, stack.tenantID, stack.id)
	if err != nil {
		return fmt.Errorf("read the restore of this home: %w", err)
	}
	if key != "" {
		opts.IdempotencyKey = key
	}
	return nil
}

// ConfigureHomeRestoreSweep installs what brings the open restores on. The
// recovery of provider orders calls it on its own tick.
func (o *Orchestrator) ConfigureHomeRestoreSweep(sweep func(context.Context)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.homeRestoreSweep = sweep
}

func (o *Orchestrator) sweepHomeRestores(ctx context.Context) {
	o.mu.RLock()
	sweep := o.homeRestoreSweep
	o.mu.RUnlock()
	if sweep != nil {
		sweep(ctx)
	}
}

// ConfigureStackKitCommander installs the sole lifecycle Adapter used by
// operator requests. Startup binds this seam to the authenticated transport the
// deployment's enrolled runtimes actually poll (HTTPS Guard in SaaS, mTLS gRPC
// when available in self-hosted mode).
func (o *Orchestrator) ConfigureStackKitCommander(sender jobs.StackKitCommandSender) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stackKitCommander = sender
	o.cfg.StackKitCommander = sender
	config := jobs.StackKitLifecycleConfig{Sender: sender, AdvancedIssuer: o.cfg.AdvancedIssuer, OriginCertificates: o.cfg.OriginCertificates, ManagedStackKitInventory: o.managedStackKitInventory, ManagedAddressAuthority: o.managedChangeSetAddressAuthority, ApplicationAuthorize: o.authorizeApplicationOperation, ServiceRuntimeAuthorize: o.authorizeDeclaredServiceRuntime, ConnectorAuthorize: o.authorizeApplicationConnector, TransferRelay: o.cfg.TransferRelay}
	if o.cfg.AutomaticUpdates != nil {
		config.AppUpdateAuthority = o.cfg.AutomaticUpdates
	}
	config.RestoreChecks = o.cfg.RestoreChecks
	config.AfterUpdateReadWanted = o.afterUpdateReadWanted
	config.HomeGraph = o.homeGraphStore()
	config.KeepOwnApplicationRecipe = o.keepOwnApplicationRecipe
	config.HomeRestore = o.homeRestore
	config.WalletHostDelivery = walletHostDelivery(o.cfg.KombifyWallet, o.cfg.WalletHostAuthority)
	config.CustomerRegistryRenew = customerRegistryRenewal(o.cfg.CustomerRegistryIssuer, o.cfg.KombifyWallet)
	config.CustomerRegistrySpec = o.customerRegistrySpec
	config.MeRegistration = o.meRegistration
	config.CommitRollbackTarget = o.commitRollbackTarget
	config.RestoreRolledBackSetup = o.restoreRolledBackSetup
	config.CommitSpecCanonical = o.commitSpecCanonical
	config.BindLocalJoinSpec = o.bindLocalJoinSpec
	config.SavedSpec = o.savedSpec
	config.SavedSetupAtAddress = o.savedSetupAtAddress
	config.PrivilegedRouteSettlements = o
	config.RelocatedPlacements = o
	config.AdmitHomeTakeover = o.admitHomeTakeover
	config.AdmitChangeUndo = o.admitChangeUndo
	config.AdmitServerRestore = o.admitServerRestore
	config.CommitTakenOverSpec = o.commitTakenOverSpec
	config.HomeReachSetup, config.HomeReachEnded = o.homeReachSetup, o.endHomeReach
	config.IdentityJoinWallet = identityJoinWallet(o.cfg.KombifyWallet, o.cfg.WalletHostAuthority)
	config.JoinedAppSignIn = o.joinedAppSignInTarget
	config.ModernMember = func() *jobs.ProvisionConfig { return o.provisionConfig(o.cfg.RuntimeActions) }
	config.Services, _ = o.cfg.StackStore.(interface {
		controlplane.ServiceRuntimeStore
		controlplane.ServiceEventWriter
		controlplane.ServiceEventReader
	})
	// A deployed node keeps its installed StackKits CLI until the owner-approved
	// governed upgrade succeeded; commands address that release until then.
	jobs.SetNodeStackKitReleaseReader(o.nodeStackKitRelease)
	jobs.SetNodeUpdateSettingReader(o.nodeUpdateSetting)
	// A stack that never applied anything has no such plan: its first rollout
	// serves the node the release that authored the INIT candidate.
	jobs.SetFirstRolloutStackKitsAdmission(o.admitFirstRolloutStackKitsRelease)
	// A node whose older withheld CLI refuses its own stored StackSpec on INIT
	// or service actions receives the published CLI through refused_home so
	// settlement and retained-Apply service control can run.
	jobs.SetRefusedHomeStackKitsAdmission(o.admitRefusedHomeStackKitsRelease)
	config.StackKitsTargets, _ = o.workerStore.(controlplane.WorkerStackKitsTargetRecorder)
	config.InstallUpgradeTargetCLI = o.installUpgradeTargetCLI
	// The decision receipt path (flag stackkit_decision_receipt) reads the
	// server an agent runs from the server registry; the ledger client is
	// installed process-wide (jobs.SetStackKitDecisionLedger).
	config.DecisionServers, _ = o.cfg.StackStore.(jobs.StackKitDecisionServers)
	o.stackKitLifecycleConfig = config
	jobs.RegisterStackKitLifecycleHandler(o.queue, config)
	jobs.RegisterWorkloadRelocationHandler(o.queue, config)
	jobs.RegisterWorkloadRelocationUnwindHandler(o.queue, config, o.relocationUnwindMoveStore())
	jobs.RegisterHomelabIdentityJoinHandler(o.queue, config)
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(o.cfg.RuntimeActions))
}

// RILLifecycleEffects returns the managed lifecycle job's aggregate capture
// and projection over the configuration the job handler runs with, for the
// RIL executor-bound service primitives (one write path). Before the
// commander is configured it has no aggregate authority and refuses.
func (o *Orchestrator) RILLifecycleEffects() jobs.RILLifecycleEffects {
	if o == nil {
		return jobs.NewRILLifecycleEffects(jobs.StackKitLifecycleConfig{})
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return jobs.NewRILLifecycleEffects(o.stackKitLifecycleConfig)
}

// StackKitCommander returns the lifecycle Adapter installed by
// ConfigureStackKitCommander, or nil before it is configured.
func (o *Orchestrator) StackKitCommander() jobs.StackKitCommandSender {
	if o == nil {
		return nil
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.stackKitCommander
}

// ConfigureManagedStackKitInventory installs the control-plane authority that
// projects fresh managed backup custody into cloud-kit Inventory.
func (o *Orchestrator) ConfigureManagedStackKitInventory(builder jobs.ManagedStackKitInventoryBuilder) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.managedStackKitInventory = builder
	o.cfg.ManagedStackKitInventory = builder
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(o.cfg.RuntimeActions))
}

// ConfigureFederationBindingIssuer installs the issuer of the inter-site link
// binding of a managed Modern deployment.
func (o *Orchestrator) ConfigureFederationBindingIssuer(issuer jobs.FederationBindingIssuer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg.FederationBindingIssuer = issuer
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(o.cfg.RuntimeActions))
}

// ConfigureTransferRelay installs the HTTPS ciphertext relay authority used for
// NAT-traversed native application relocations.
func (o *Orchestrator) ConfigureTransferRelay(relay jobs.TransferRelay) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg.TransferRelay = relay
	if o.stackKitCommander != nil {
		o.stackKitLifecycleConfig.TransferRelay = relay
		jobs.RegisterWorkloadRelocationHandler(o.queue, o.stackKitLifecycleConfig)
		jobs.RegisterWorkloadRelocationUnwindHandler(o.queue, o.stackKitLifecycleConfig, o.relocationUnwindMoveStore())
	}
}

// stackKitRolloutBinding returns what the stack's last managed rollout applied.
// The stack config copy is durable; the runtime summary copy is the deploy
// result itself and is replaced by later job results.
func stackKitRolloutBinding(stack *orchestratorStack) jobs.StackKitRolloutBinding {
	if stack == nil {
		return jobs.StackKitRolloutBinding{}
	}
	for _, values := range []map[string]any{stack.config, stack.runtimeSummary} {
		if binding, ok := jobs.DecodeStackKitRolloutBinding(values[jobs.StackKitRolloutBindingResultField]); ok {
			return binding
		}
	}
	return jobs.StackKitRolloutBinding{}
}

// stackKitCatalogRef is the kit the stack record was created for, used only
// when no rollout has recorded the kit it applied.
func stackKitCatalogRef(stack *orchestratorStack) string {
	if stack == nil {
		return ""
	}
	for _, values := range []map[string]any{stack.runtimeSummary, stack.config} {
		for _, key := range []string{runtimeFieldStackKitRef, "stackkit"} {
			if value := strings.TrimSpace(stringFromAny(values[key])); value != "" {
				return value
			}
		}
	}
	return ""
}

// persistStackKitRolloutBinding copies a completed rollout or typed Apply binding into the
// stack config. The runtime summary is replaced by every later job result, so
// it cannot be the authority later operator operations read their StackSpec
// path and kit from.
func (o *Orchestrator) persistStackKitRolloutBinding(tenantID string, job jobs.JobSnapshot) {
	if job.State != jobs.JobStateCompleted {
		return
	}
	binding, ok := jobs.DecodeStackKitRolloutBinding(job.Result[jobs.StackKitRolloutBindingResultField])
	if job.Type != jobs.JobTypeDeploy {
		if job.Type != jobs.JobTypeStackKitLifecycle ||
			stringFromAny(job.Payload["operation"]) != jobs.StackKitLifecycleApply ||
			stringFromAny(job.Result["operation"]) != jobs.StackKitLifecycleApply ||
			job.Result["success"] != true ||
			binding.SpecPath != stringFromAny(job.Payload["spec_path"]) ||
			binding.StackKit != stringFromAny(job.Payload["stackkit"]) {
			return
		}
	}
	store := o.effectiveStackStore()
	if !ok || store == nil {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		stack, err := store.GetStack(o.ctx, tenantID, job.TargetID)
		if err != nil {
			o.log.Warn("stackkit_rollout_binding_not_persisted", "stack_id", job.TargetID, "error", err)
			return
		}
		current, exists := jobs.DecodeStackKitRolloutBinding(stack.Config[jobs.StackKitRolloutBindingResultField])
		if exists && binding.InstanceID == "" && current.WorkingDirectory == binding.WorkingDirectory {
			binding.InstanceID = current.InstanceID
		}
		if exists && current == binding &&
			stringFromAny(stack.Config[jobs.StackKitModeField]) == jobs.StackKitModeAdvanced {
			return
		}
		_, err = store.CompareAndSwapStackConfig(o.ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: job.TargetID, ExpectedUpdatedAt: stack.UpdatedAt, Config: stackConfigWithRolloutBinding(stack.Config, binding),
		})
		if err == nil {
			return
		}
		if !errors.Is(err, controlplane.ErrConflict) {
			o.log.Warn("stackkit_rollout_binding_not_persisted", "stack_id", job.TargetID, "error", err)
			return
		}
	}
	o.log.Warn("stackkit_rollout_binding_not_persisted", "stack_id", job.TargetID, "error", "stack config kept changing")
}

// stackConfigWithRolloutBinding returns the config with the binding of an
// applied rollout. A binding without an instance keeps the recorded one of the
// same workspace.
func stackConfigWithRolloutBinding(current map[string]any, binding jobs.StackKitRolloutBinding) map[string]any {
	recorded, exists := jobs.DecodeStackKitRolloutBinding(current[jobs.StackKitRolloutBindingResultField])
	if exists && binding.InstanceID == "" && recorded.WorkingDirectory == binding.WorkingDirectory {
		binding.InstanceID = recorded.InstanceID
	}
	config := make(map[string]any, len(current)+2)
	for key, value := range current {
		config[key] = value
	}
	config[jobs.StackKitRolloutBindingResultField] = binding.Map()
	// Every Homelab-managed deployment runs Advanced Mode.
	config[jobs.StackKitModeField] = jobs.StackKitModeAdvanced
	return config
}
