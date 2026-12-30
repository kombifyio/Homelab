package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/homeassistant"
	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/internal/routes"
	stackroutes "github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/trust"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/diskcustody"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/releasechannel"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/activities"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/journal"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/servermaintenance"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"strconv"
	"strings"
	"time"
)

// applicationNotices returns untyped nil without the product notification
// outbox, so the worker routes send no application.vulnerability notice.
func applicationNotices(deps routeDeps) productnotifications.ProductEventEnqueuer {
	if deps.monitor == nil || deps.monitor.notifyOutbox == nil {
		return nil
	}
	return deps.monitor.notifyOutbox
}

// workerRuntimeLogs returns untyped nil when no runtime log store is available.
func workerRuntimeLogs(deps routeDeps) routes.WorkerRuntimeLogWriter {
	if deps.grpc.runtimeLogs == nil {
		return nil
	}
	return deps.grpc.runtimeLogs
}

// workerReach and serverReachReader return untyped nil unless reach is
// enabled, so a disabled edition never holds a non-nil interface around a nil
// service.
func workerReach(deps routeDeps) routes.WorkerReach {
	if deps.guardReach == nil {
		return nil
	}
	return deps.guardReach
}

// workerPosture and serverPosture return untyped nil when posture is off.
func workerPosture(deps routeDeps) routes.WorkerPosture {
	if deps.guardPosture == nil {
		return nil
	}
	return deps.guardPosture
}

func serverPosture(deps routeDeps) routes.ServerPosture {
	if deps.guardPosture == nil {
		return nil
	}
	return deps.guardPosture
}

// monitorAlertEngine, monitorDomains and monitorDriveHealth hand the
// monitoring sources to the private Cloud reads; nil keeps a read fail-closed.
func monitorAlertEngine(deps routeDeps) *monitoring.AlertEngine {
	if deps.monitor == nil {
		return nil
	}
	return deps.monitor.alertEngine
}

func monitorDomains(deps routeDeps) *stackrouting.DomainMonitor {
	if deps.monitor == nil {
		return nil
	}
	return deps.monitor.domainMonitor
}

func monitorDriveHealth(deps routeDeps) *monitoring.DriveHealthService {
	if deps.monitor == nil {
		return nil
	}
	return deps.monitor.driveHealth
}

func serverReachReader(deps routeDeps) routes.ServerReachReader {
	if deps.guardReach == nil {
		return nil
	}
	return deps.guardReach
}

// serverRoundTripReader serves the persisted Guard command/result round trips
// the Connected readiness fact requires; without a typed hub there are none.
func serverRoundTripReader(hub *agentcontrol.Hub) routes.ServerRoundTripReader {
	if hub == nil {
		return nil
	}
	return hub
}

func workerAgentIdentityIssuer(deps routeDeps) routes.WorkerAgentIdentityIssuer {
	if deps.grpc == nil {
		return nil
	}
	return deps.grpc.identityIssuer
}

func registerVMLeaseRoutes(router *httpx.Router, deps routeDeps) (runtimeRouteState, error) {
	leaseStore, storeBackend := vmLeaseStore(deps.v2)
	// Simulate is not a managed-provider execution lane. Historical
	// legacy_simulate bindings are inventory-only quarantine records; no
	// enrollment or legacy provider client is wired here.
	// Native mutation stays fail-closed until provider-control admission can
	// atomically bind homelab_provider_control.
	deps.log.Info("vm_lease_legacy_simulate_execution_disabled")

	allowedProviders := map[string]bool{}
	providerSource := "blocked:no_active_catalog"
	if deps.startup.cfg.ProviderCatalog.Mode == config.ProviderCatalogSelfHostedStatic {
		allowedProviders = map[string]bool{}
		for _, providerID := range providercatalog.ManagedProviderIDs() {
			allowedProviders[providerID] = true
		}
		providerSource = string(config.ProviderCatalogSelfHostedStatic)
	} else if deps.v2 != nil && deps.v2.db != nil && deps.v2.db.DB != nil {
		catalogProviders, catalogErr := vmleases.LoadHomelabLeasingProviderSet(context.Background(), deps.v2.db.DB)
		if catalogErr != nil {
			deps.log.Warn("vm_lease_provider_catalog_unavailable", "error", catalogErr)
		} else if len(catalogProviders) == 0 {
			deps.log.Warn("vm_lease_provider_catalog_empty")
		} else {
			allowedProviders = catalogProviders
			providerSource = "provider_catalog"
		}
	}

	leaseSvc := vmleases.NewService(leaseStore, vmleases.ServiceConfig{
		AllowedProviders: allowedProviders,
	})
	deps.orch.ConfigureManagedRuntimeLeases(leaseSvc)

	// Provider-control admission is staged directly through the canonical manager.
	// The composed native actions remain fail-closed at their immutable
	// activation gate until contracts, runtime-role separation, and adapter
	// certification are complete.
	baseActions := deps.providerActions
	// Host-key pins live in the runtime database so every instance (and the
	// next one after a deploy without a data disk) verifies the same pins.
	baseActions.HostKeyPins = diskcustody.HostKeyPins{DB: deps.v2.db.DB}
	runtimeActions, diagnostics := jobs.RuntimeActionsFromEnv(baseActions)
	for _, runner := range diagnostics.Configured {
		deps.log.Info("runtime_action_configured", "runner", runner)
	}
	for _, warning := range diagnostics.Warnings {
		deps.log.Warn("runtime_action_config_warning", "warning", warning)
	}
	deps.orch.ConfigureRuntimeActions(runtimeActions)
	routes.RegisterVMLeaseRoutes(router, vmleases.NewHandler(leaseSvc, vmleases.HandlerConfig{}))
	deps.log.Info("vm_lease_routes_registered", "store", storeBackend, "provider_source", providerSource)
	return runtimeRouteState{leaseSvc: leaseSvc, runtimeActions: runtimeActions, terminalRelay: deps.terminalRelay, terminalFacts: &routes.ServerTerminalFacts{}}, nil
}

func vmLeaseStore(boot *v2Boot) (vmleases.Store, string) {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		panic("vmLeaseStore: DATABASE_URL required — PocketBase fallback removed (PB retirement)")
	}
	return vmleases.NewPostgresStore(boot.db.DB), "postgres"
}

// registerRILRoutes wires the governed action-card path and returns it as the
// entry the managed service actions restart and update use.
func registerRILRoutes(router *httpx.Router, deps routeDeps, inventoryPolicy routes.InventoryPolicy) *routes.ServiceActionCards {
	if deps.workflowEngine == nil {
		panic("registerRILRoutes: workflow engine required")
	}
	authority := actions.NewPostgresAuthority(deps.v2.db.DB)
	deps.typedControl.AdmitHandOut(authority.AdmitHandOut)
	if deps.wiki != nil {
		authority.ConfigureTerminalObserver(deps.wiki.enqueueOwner)
	}
	// Journey D's correlated server read: the product keeps its own typed step
	// receipt of the fresh person's terminal card, so a reader run after Cloud
	// deleted that customer still signs only what Homelab observed itself. The
	// snapshot is taken at the terminal run, never at the card's own completion:
	// the run row the audit projection reads is only terminal afterwards.
	journeyJournal := journal.New(deps.v2.db.DB, authority, journal.Options{Revision: deps.revision})
	deps.workflowEngine.ConfigureTerminalObserver(func(run workflow.Run) {
		if run.CardID == "" || run.TenantID == "" || run.OwnerID == "" {
			return
		}
		if err := journeyJournal.Observe(deps.v2.systemContext(context.Background()), run.TenantID, run.OwnerID, run.CardID); err != nil {
			deps.log.Warn("journey_d_observation_failed", "error", err.Error())
		}
	})
	rilGateway := bootMaintenanceOriginGateway(deps.log)
	authority.ConfigureRILDecisionGateway(rilGateway)
	ownerDecides := ownerDecidesServiceActions(deps.startup.cfg, deps.log)
	if ownerDecides {
		authority.ConfigureOwnerDecision()
	}
	hosted := deps.startup != nil && deps.startup.cfg != nil && deps.startup.cfg.DeploymentMode.IsSaaS()
	var (
		adoptedRouteEligibility      routes.AdoptedRestartEligibilityChecker
		adoptedRouteEscalator        routes.AdoptedHAEscalator
		adoptedDispatcherEligibility rilactionexecution.AdoptedRestartEligibilityChecker
		adoptedDispatcherEscalator   rilactionexecution.AdoptedHAEscalator
	)
	if !ownerDecides && rilGateway != nil {
		adoptedRouteEligibility = rilGateway
		adoptedRouteEscalator = rilGateway
		adoptedDispatcherEligibility = rilGateway
		adoptedDispatcherEscalator = rilGateway
	}
	// The StackKits decision receipt path files with the same Gateway client,
	// service identity and key; without that custody it stays refused.
	if rilGateway != nil {
		jobs.SetStackKitDecisionLedger(rilGateway)
	}
	ledger := controlPlanePostgresStore(deps.v2)
	if deps.grpc.server != nil {
		deps.grpc.server.SetRILHealStore(ledger)
	}
	targets, ok := workerControlPlaneStore(deps.v2).(controlplane.WorkerStackKitsTargetRecorder)
	if !ok {
		panic("registerRILRoutes: canonical worker store cannot record StackKits targets")
	}
	authorizeRecovery := managedRecoveryAuthorization(deps, inventoryPolicy)
	inventory := controlPlanePostgresStore(deps.v2)
	incidentStore := incidents.NewPostgresStore(deps.v2.db.DB)
	enrollments := deps.homeAssistantEnrollments
	if enrollments == nil {
		enrollments = bootHomeAssistantEnrollments(deps.startup.cfg, deps)
	}
	haFunctionalChecker := adoptedHomeAssistantFunctionalChecker{
		enrollments: enrollments,
		inventory:   inventory,
		incidents:   incidentStore,
	}
	dispatcher, err := rilactionexecution.NewStackKitDispatcher(rilactionexecution.StackKitDispatcherConfig{
		Sender: deps.orch.StackKitCommander(), Authority: rilactionexecution.PostgresDispatchAuthority{DB: deps.v2.db.DB, AuthorizeRecovery: authorizeRecovery, ReadmitCard: authority.ReadmitRestart, RequireConsent: authority.RequireConsent, OwnerDecides: ownerDecides},
		ProofGateway: rilGateway, Lifecycle: deps.orch, StackKitsTargets: targets, OwnerDecides: ownerDecides,
		FunctionalChecker:                haFunctionalChecker,
		Incidents:                        incidentStore,
		AdoptedRestartEligibility:        adoptedDispatcherEligibility,
		RequireGatewayAdoptedEligibility: hosted,
		AdoptedEscalator:                 adoptedDispatcherEscalator,
	})
	if err != nil {
		panic(fmt.Sprintf("registerRILRoutes: %v", err))
	}
	executor, err := rilactionexecution.New(rilactionexecution.Config{Ledger: ledger, Dispatcher: dispatcher})
	if err != nil {
		panic(fmt.Sprintf("registerRILRoutes: %v", err))
	}
	if err := (activities.GovernedActionActivities{Authority: authority, Executor: executor}).Register(deps.workflowEngine); err != nil {
		panic(fmt.Sprintf("registerRILRoutes: %v", err))
	}
	operational := &stackroutes.GovernedOperationBackend{Authority: authority, Store: ledger, Orch: deps.orch}
	if err := (activities.GovernedOperationActivities{Backend: operational}).Register(deps.workflowEngine); err != nil {
		panic(fmt.Sprintf("registerRILRoutes: %v", err))
	}
	launcher := &activities.RemediationLauncher{Engine: deps.workflowEngine, Authority: authority}
	cards := &routes.ServiceActionCards{Authority: authority, Launcher: launcher, Lifecycle: deps.orch, Background: deps.v2.systemContext, OwnerDecides: ownerDecides,
		ChannelUnsupported: !rilactionexecution.GovernedCommandsSupported(deps.orch.StackKitCommander())}
	if cards.ChannelUnsupported {
		authority.RefuseExecutorBoundCards()
	}
	// An executor-bound card is admitted against the exact release capability
	// of its primitive and against fresh inventory, on both entries.
	serviceRuntimeCfg := routes.ServiceRuntimeRouteConfig{
		Store: inventory, Stacks: inventory, Servers: inventory, Jobs: inventory, ActionCards: cards,
		HostEligibility: &routes.HostOperationEligibility{
			Workers: workerControlPlaneStore(deps.v2), ControlPlaneMachineIDDigest: servermaintenance.LocalMachineIDDigest(""),
			Entitlements: routes.EntitlementGateForDeployment(deps.startup.cfg.DeploymentMode.IsSaaS()),
		},
		AdoptedRestartEligibility:        adoptedRouteEligibility,
		RequireGatewayAdoptedEligibility: hosted,
		AdoptedEscalator:                 adoptedRouteEscalator,
		Incidents:                        incidentStore,
	}
	deriveTarget, admitTarget, consentInForce := routes.NewRILExecutorBoundInventory(serviceRuntimeCfg)
	authority.ConfigureExecutorBoundAdmission(actions.ExecutorBoundAdmission{
		Decidable: routes.NewObsoleteRestartRefusal(routes.GovernedActionRouteConfig{Incidents: incidentStore, AdoptedTargetResolver: routes.NewAdoptedTargetResolver(inventory)}),
		ContractHash: func(ctx context.Context, target actions.ExecutorBoundTarget) (string, error) {
			primitiveID := target.Profile.ID
			release, err := jobs.TargetStackKitReleaseForStack(ctx, target.TenantID, target.Template.StackID)
			if errors.Is(err, controlplane.ErrNotFound) || errors.Is(err, releasechannel.ErrTenantNotOwned) {
				return "", fmt.Errorf("%w: %w", actions.ErrExecutionAdmission, err)
			}
			if err != nil {
				return "", err
			}
			if release == nil || !release.RILPrimitiveSupported(primitiveID) {
				return "", fmt.Errorf("%w: exact StackKits release lacks the authenticated %s primitive capability", actions.ErrExecutionAdmission, primitiveID)
			}
			// Creation has no CardID yet. The authority derives ManagedRestart
			// from the reserved card identity on both creation and execution.
			if target.ManagedRestart && !release.ManagedRestartSupported() {
				return "", fmt.Errorf("%w: automatic restart requires a StackKits release that honors local stops", actions.ErrExecutionAdmission)
			}
			if profile, _ := primitives.Lookup(primitiveID); profile.GuardOperation == agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY && !release.VerifyExpectedPlanSupported() {
				return "", fmt.Errorf("%w: exact StackKits release lacks the qualified plan verifier", actions.ErrExecutionAdmission)
			}
			return release.RILPrimitiveHash(primitiveID), nil
		},
		Derive: deriveTarget, Consent: consentInForce,
		Target: func(ctx context.Context, target actions.ExecutorBoundTarget) error {
			if actions.IsManagedRestart(target.CardID) {
				err := authorizeRecovery(ctx, target.TenantID, target.OwnerSubjectID, target.ServerID)
				if err != nil && !errors.Is(err, routes.ErrInventoryAccessDenied) {
					return fmt.Errorf("%w: %w", actions.ErrAdmissionUnavailable, err)
				}
				if err != nil {
					return err
				}
			}
			return admitTarget(ctx, target)
		},
	})
	if w := deps.rilSignalWorker; w != nil {
		w.Recover = routes.ManagedServiceRecovery{Store: inventory, Cards: cards, Outbox: w.Outbox, Authorize: authorizeRecovery}.Recover
	}
	outbox := deps.rilSignalOutbox
	if outbox == nil && deps.rilSignalWorker != nil {
		outbox = deps.rilSignalWorker.Outbox
	}
	if outbox != nil {
		outbox.RegisterRemediation(signals.AlertRuleAdoptedHAIncident, cards.Remediation(routes.NewAdoptedHARemediationTemplate(serviceRuntimeCfg)))
	}
	routes.RegisterGovernedActionRoutes(router, routes.GovernedActionRouteConfig{
		Authority: authority, Workflow: launcher, Policy: inventoryPolicy, Servers: ledger, HomeUpdates: deps.orch,
		DecisionAuthority: rilGateway, Background: deps.v2.systemContext, ChannelUnsupported: cards.ChannelUnsupported,
		Incidents: incidentStore, FunctionalChecker: haFunctionalChecker,
		AdoptedRestartEligibility:        adoptedRouteEligibility,
		RequireGatewayAdoptedEligibility: hosted,
		AdoptedEscalator:                 adoptedRouteEscalator,
		AdoptedTargetResolver:            routes.NewAdoptedTargetResolver(inventory),
	})
	routes.RegisterRILGatewayCardRoute(router, authority)
	routes.RegisterRILHostIdentityRoute(router, deps.v2.db.DB)
	routes.RegisterWorkflowAuditRoutes(router, deps.workflowEngine, authority)
	routes.RegisterJourneyDReceiptRoute(router, routes.JourneyDReceiptConfig{Journal: journeyJournal})
	// The Guard the same reader signs: the paid journey executes each new tenant
	// on that tenant's own managed runtime admission, and Homelab answers the
	// product's own registered workflow with the executor it recorded and the
	// release it observed.
	routes.RegisterJourneyDGuardRoute(router, routes.JourneyDGuardConfig{Journal: journeyJournal})
	routes.RegisterRILHealRoutes(router, ledger)
	return cards
}

func registerNetworkRoutes(router *httpx.Router, deps routeDeps) {
	stores := stackControlPlaneStores(deps.v2)
	routes.RegisterTunnelRoutes(router, deps.tunnel, trust.RouteStores{
		Stacks: stores.Stacks, Workers: workerControlPlaneStore(deps.v2), Jobs: stores.Jobs,
	})
	routes.RegisterKombifyMeRoutes(router)
	routes.RegisterAutoInstallRoutes(router, deps.log, deps.startup.cfg.Edition)
}

type adoptedHomeAssistantFunctionalChecker struct {
	enrollments *homeassistant.EnrollmentStore
	inventory   *controlplane.PostgresStore
	incidents   incidents.Store
}

func adoptedTargetFromAction(target rilactionexecution.AdoptedApplicationTarget) homeassistant.AdoptedTarget {
	return homeassistant.AdoptedTarget{
		TenantID:    target.TenantID,
		OwnerID:     target.OwnerID,
		StackID:     target.StackID,
		ServerID:    target.ServerID,
		ServiceID:   target.ServiceID,
		ServiceKey:  target.ServiceKey,
		ContainerID: target.ContainerID,
		WorkerID:    target.WorkerID,
		BindingRef:  target.BindingRef,
		Endpoint:    target.Endpoint,
	}
}

func (c adoptedHomeAssistantFunctionalChecker) CheckAdoptedApplication(ctx context.Context, target rilactionexecution.AdoptedApplicationTarget) rilactionexecution.FunctionalCheckVerdict {
	haTarget := adoptedTargetFromAction(target)
	service, ok, reason := c.enrichTargetFromInventory(ctx, &haTarget)
	if !ok {
		return rilactionexecution.FunctionalCheckVerdict{
			Status:         string(homeassistant.FunctionalCheckNotRun),
			Classification: homeassistant.FunctionalCheckClassNotConfigured,
			ReasonCode:     reason,
			SummaryCodes:   []string{"functional-check-not-run", "ha-functional-not-configured"},
			CheckedAt:      time.Now().UTC(),
		}
	}
	effect := c.effectUnderCheck(ctx, service, haTarget)
	// Where the owner allowed only the one question, no broader access answers it.
	res, asked := c.enrollments.CheckLocalRead(ctx, haTarget, effect.want, effect.incident+"\x00"+effect.subject)
	if !asked {
		res = c.enrollments.CheckAdoptedTargetFunctional(ctx, haTarget, homeassistant.FunctionalCheckOptions{ExpectedEffect: effect.want})
	}
	if effect.start == nil && res.Trace != nil {
		// Nothing was read for this failure yet: this is where it starts.
		start := incidents.EffectStart{Case: effect.incident, Subject: effect.subject, Trigger: res.Trace.Trigger, Automation: res.Trace.Automation, Device: res.Trace.Device, At: res.Trace.At}
		if _, err := c.incidents.RecordEffectStart(ctx, target.TenantID, effect.incidentKey, start); err != nil {
			res.ReasonCode = incidents.ReasonProofLapsed
		}
	}
	if effect.unreadable && res.ReasonCode == "home_assistant_no_expected_effect" {
		res.ReasonCode = incidents.ReasonProofLapsed
	}
	verdict := rilactionexecution.FunctionalCheckVerdict{
		Status:         string(res.Status),
		Classification: res.Classification,
		ReasonCode:     res.ReasonCode,
		SummaryCodes:   res.SummaryCodes(),
		CheckedAt:      res.CheckedAt,
	}
	if res.Passed() && effect.start != nil {
		verdict.Proof = effect.start.Proof(func(ctx context.Context, tx *sql.Tx) (string, error) {
			subject, _, err := c.effectSubjectTx(ctx, tx, haTarget)
			return subject, err
		})
	}
	return verdict
}

// effectUnderCheck is the effect to look for and the starting point it is held
// against. Without want no check passes; without start this one records it.
type effectUnderCheck struct {
	want                           *homeassistant.ExpectedEffect
	start                          *incidents.EffectStart
	incidentKey, incident, subject string
	// unreadable: a target is confirmed, but what it rests on is changing now.
	unreadable bool
}

func (c adoptedHomeAssistantFunctionalChecker) effectUnderCheck(ctx context.Context, service *controlplane.ServiceRuntime, target homeassistant.AdoptedTarget) effectUnderCheck {
	adopted, err := signals.ExtractAdoptedHAIdentity(service, target.TenantID, target.OwnerID)
	if err != nil {
		return effectUnderCheck{}
	}
	named := jobs.ServiceExpectedEffect(service, target.TenantID, target.OwnerID)
	if named == nil || c.incidents == nil || c.enrollments == nil || c.enrollments.DB == nil {
		return effectUnderCheck{}
	}
	if named.ContainerID != adopted.ContainerID || named.SourceRevision != adopted.SourceRevision {
		return effectUnderCheck{}
	}
	key := incidents.AdoptedHAIncidentKey(service.ServerID, service.ID, adopted.ContainerID)
	incident, err := c.incidents.Get(ctx, target.TenantID, key)
	if err != nil || !incident.Active() || incident.ObservedAt.IsZero() ||
		incident.TenantID != target.TenantID || incident.OwnerSubjectID != target.OwnerID ||
		incident.ServerID != service.ServerID || incident.ServiceID != service.ID ||
		incident.ContainerID != adopted.ContainerID || incident.SourceRevision != adopted.SourceRevision || incident.AdoptionID != adopted.AdoptionID {
		return effectUnderCheck{}
	}
	subject, effect, err := c.effectSubject(ctx, target)
	if err != nil {
		return effectUnderCheck{unreadable: true}
	}
	want := &homeassistant.ExpectedEffect{
		TriggerEntityID: effect.Target.Trigger.EntityID, AutomationEntityID: effect.Target.Automation.EntityID, DeviceEntityID: effect.Target.Device.EntityID,
		State: effect.Target.State,
	}
	if value := effect.Target.Value; value != nil {
		want.Attributes = map[string]any{value.Kind: value.Amount}
	}
	check := effectUnderCheck{want: want, incidentKey: key, incident: incidents.CaseMark(incident), subject: subject}
	if start := incident.EffectStart; start.Covers(incident, subject) {
		check.start = start
		want.Start = &homeassistant.EffectTrace{Trigger: start.Trigger, Automation: start.Automation, Device: start.Device, At: start.At}
	}
	return check
}

func (c adoptedHomeAssistantFunctionalChecker) effectSubject(ctx context.Context, target homeassistant.AdoptedTarget) (string, *jobs.ApplicationExpectedEffect, error) {
	tx, err := tenantcontext.Database(ctx, c.enrollments.DB).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tenantcontext.ApplyTenant(ctx, tx, target.TenantID); err != nil {
		return "", nil, err
	}
	return c.effectSubjectTx(ctx, tx, target)
}

// effectSubjectTx names everything outside the case that a proof rests on: the
// adopted installation, the consent and the target the owner confirmed for it,
// and the connection it is read over. All of it stays as it is until tx ends.
func (c adoptedHomeAssistantFunctionalChecker) effectSubjectTx(ctx context.Context, tx *sql.Tx, target homeassistant.AdoptedTarget) (string, *jobs.ApplicationExpectedEffect, error) {
	server, service, err := controlplane.ReadServiceForDecisionTx(ctx, tx, target.TenantID, target.ServerID, target.ServiceID)
	if err != nil {
		return "", nil, err
	}
	adopted, err := signals.ExtractAdoptedHAIdentity(service, target.TenantID, target.OwnerID)
	if err != nil {
		return "", nil, incidents.ErrInstallationMismatch
	}
	effect := jobs.ServiceExpectedEffect(service, target.TenantID, target.OwnerID)
	if effect == nil || controlplane.ServerHiddenFromCurrentInventory(*server) ||
		server.TenantID != target.TenantID || service.TenantID != target.TenantID ||
		server.OwnerSubjectID != target.OwnerID || strings.TrimSpace(server.WorkerID) != target.WorkerID ||
		service.ServerID != server.ID ||
		(target.StackID != "" && (server.StackID != target.StackID || service.StackID != target.StackID)) ||
		!serviceMatchesCurrentServerInventory(server, service) || !matchesAdoptedInventoryService(service, &target) ||
		adopted.ContainerID != effect.ContainerID || adopted.SourceRevision != effect.SourceRevision {
		return "", nil, incidents.ErrInstallationMismatch
	}
	consent := jobs.ServiceApplicationConsent(service)
	if consent == nil {
		return "", nil, incidents.ErrInstallationMismatch
	}
	consentInstallation := strings.TrimSpace(consent.InstallationIdentity)
	if consentInstallation == "" {
		return "", nil, incidents.ErrInstallationMismatch
	}
	if wantInstallation := strings.TrimSpace(target.InstallationIdentity); wantInstallation != "" && wantInstallation != consentInstallation {
		return "", nil, incidents.ErrInstallationMismatch
	}
	target.InstallationIdentity = consentInstallation
	connection, err := c.enrollments.LocalReadConnectionTx(ctx, tx, target)
	if err == nil && connection == "" {
		connection, err = c.enrollments.ObservedConnectionTx(ctx, tx, target)
	}
	if err != nil {
		return "", nil, err
	}
	return strings.Join([]string{server.TenantID, server.ID, service.ID, server.WorkerID, adopted.ContainerID, adopted.SourceRevision, adopted.AdoptionID, consentInstallation, effect.Digest, connection}, "|"), effect, nil
}

// ReadAdoptedEffects reads what the installation shows, over the same exact
// connection as the check.
func (c adoptedHomeAssistantFunctionalChecker) ReadAdoptedEffects(ctx context.Context, target rilactionexecution.AdoptedApplicationTarget) (homeassistant.EffectInventory, string) {
	haTarget := adoptedTargetFromAction(target)
	if _, ok, reason := c.enrichTargetFromInventory(ctx, &haTarget); !ok {
		return homeassistant.EffectInventory{}, reason
	}
	inventory, res := c.enrollments.ReadAdoptedTargetEffects(ctx, haTarget, homeassistant.FunctionalCheckOptions{Timeout: 5 * time.Second})
	if !res.Passed() {
		return homeassistant.EffectInventory{}, res.ReasonCode
	}
	return inventory, ""
}

const adoptedHAReadOnlyUnavailableReason = "read_only_connection_unavailable"

func (c adoptedHomeAssistantFunctionalChecker) enrichTargetFromInventory(ctx context.Context, target *homeassistant.AdoptedTarget) (*controlplane.ServiceRuntime, bool, string) {
	if target == nil || strings.TrimSpace(target.TenantID) == "" || strings.TrimSpace(target.OwnerID) == "" || strings.TrimSpace(target.ServerID) == "" {
		return nil, false, adoptedHAReadOnlyUnavailableReason
	}
	if c.inventory == nil {
		return nil, true, ""
	}
	srv, err := c.inventory.GetServerRuntime(ctx, target.TenantID, target.ServerID)
	if err != nil || srv == nil || controlplane.ServerHiddenFromCurrentInventory(*srv) || strings.TrimSpace(srv.WorkerID) == "" ||
		srv.TenantID != strings.TrimSpace(target.TenantID) || srv.OwnerSubjectID != strings.TrimSpace(target.OwnerID) {
		return nil, false, adoptedHAReadOnlyUnavailableReason
	}
	if wantStack := strings.TrimSpace(target.StackID); wantStack != "" && srv.StackID != wantStack {
		return nil, false, adoptedHAReadOnlyUnavailableReason
	}
	if wantWorker := strings.TrimSpace(target.WorkerID); wantWorker != "" && wantWorker != strings.TrimSpace(srv.WorkerID) {
		return nil, false, adoptedHAReadOnlyUnavailableReason
	}
	target.WorkerID = strings.TrimSpace(srv.WorkerID)

	rows, err := c.inventory.ListServiceRuntimes(ctx, target.TenantID, target.StackID, target.ServerID)
	if err != nil {
		return nil, false, adoptedHAReadOnlyUnavailableReason
	}
	var matched *controlplane.ServiceRuntime
	for i := range rows {
		if rows[i].TenantID != srv.TenantID || (srv.StackID != "" && rows[i].StackID != srv.StackID) ||
			!serviceMatchesCurrentServerInventory(srv, &rows[i]) || !matchesAdoptedInventoryService(&rows[i], target) {
			continue
		}
		if matched != nil {
			return nil, false, adoptedHAReadOnlyUnavailableReason
		}
		matched = &rows[i]
	}
	if matched != nil {
		applyAdoptedInventoryService(matched, target)
		return matched, true, ""
	}
	// Fail closed when the target container/service is missing, stale, ambiguous or replaced in live inventory.
	return nil, false, adoptedHAReadOnlyUnavailableReason
}

func serviceMatchesCurrentServerInventory(srv *controlplane.ServerRuntime, svc *controlplane.ServiceRuntime) bool {
	if srv == nil || svc == nil {
		return false
	}
	if srv.InventoryRevision <= 0 {
		return true
	}
	raw, ok := svc.Metadata["inventory_revision"]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case int64:
		return v == srv.InventoryRevision
	case int:
		return int64(v) == srv.InventoryRevision
	case float64:
		return v == float64(int64(v)) && int64(v) == srv.InventoryRevision
	case json.Number:
		parsed, err := v.Int64()
		return err == nil && parsed == srv.InventoryRevision
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return err == nil && parsed == srv.InventoryRevision
	default:
		return false
	}
}

func applyAdoptedInventoryService(svc *controlplane.ServiceRuntime, target *homeassistant.AdoptedTarget) {
	target.ServiceID = svc.ID
	target.ServiceKey = svc.ServiceKey
	if cid := strings.TrimSpace(jobs.ApplicationContainerIdentity(svc)); cid != "" {
		target.ContainerID = cid
	}
	if consent := jobs.ServiceApplicationConsent(svc); consent != nil {
		target.InstallationIdentity = strings.TrimSpace(consent.InstallationIdentity)
	} else {
		target.InstallationIdentity = ""
	}
	if target.BindingRef == "" {
		target.BindingRef = stringMetadataValue(svc.Metadata, "home_assistant_binding_ref", "binding_ref")
	}
	if target.Endpoint == "" {
		target.Endpoint = stringMetadataValue(svc.Metadata, "home_assistant_endpoint", "endpoint")
	}
}

func matchesAdoptedInventoryService(svc *controlplane.ServiceRuntime, target *homeassistant.AdoptedTarget) bool {
	if svc == nil || svc.ServerID != target.ServerID || isAdoptedInventoryServiceAbsent(svc) {
		return false
	}
	// When an exact container ID is named, NEVER fall back to a reusable service
	// key or service ID — a replacement container must not satisfy the old card.
	if wantContainer := strings.TrimSpace(target.ContainerID); wantContainer != "" {
		return strings.TrimSpace(jobs.ApplicationContainerIdentity(svc)) == wantContainer
	}
	if target.ServiceID != "" && (svc.ID == target.ServiceID || svc.ServiceKey == target.ServiceID) {
		return true
	}
	return target.ServiceKey != "" && svc.ServiceKey == target.ServiceKey
}

func isAdoptedInventoryServiceAbsent(svc *controlplane.ServiceRuntime) bool {
	if svc == nil {
		return true
	}
	if stringMetadataValue(svc.Access, "reason_code") == "discovery_service_absent" {
		return true
	}
	if observed, ok := svc.Metadata["inventory_observed"].(bool); ok && !observed {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(svc.ObservedState)) {
	case "absent", "removed":
		return true
	default:
		return false
	}
}

func stringMetadataValue(meta map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := meta[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// adoptedHAOnlyFailureProjector keeps local Guard adopted-HA incident
// projection active when no outbound RIL publisher worker is running, while
// leaving managed-service recovery untouched.
type adoptedHAOnlyFailureProjector struct {
	outbox *signals.PostgresOutbox
}

func (adoptedHAOnlyFailureProjector) ProjectGuardFailure(context.Context, *sql.Tx, *controlplane.ServerRuntime, string, controlplane.ManagedServiceFailure, time.Time) error {
	return nil
}

func (p adoptedHAOnlyFailureProjector) ProjectAdoptedHAFailure(ctx context.Context, tx *sql.Tx, server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime, observedAt time.Time) error {
	if p.outbox == nil {
		return nil
	}
	return p.outbox.ProjectAdoptedHAFailure(ctx, tx, server, service, observedAt)
}
