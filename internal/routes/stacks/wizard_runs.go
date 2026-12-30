// POST /api/v1/wizard/runs â€” the wizard-run facade (ADR-0036 phase 3).
//
// One endpoint for both wizard run kinds: the first run founds the homelab
// with its first kit deployment, every later run expands it (found a new kit
// or join an existing deployment). The facade lives in package stacks because
// it composes the create-stack core (persist, server intent, owner bootstrap,
// dispatch) unexported here; the read-only preview sibling stays in package
// routes (internal/routes/wizard_api.go).
//
// Executable projections are validated by the pinned CLI before runtime state
// persists. Valid desired choices that a pin cannot realize are saved in the
// canonical intent and keyed ledger as blocked, without generating a plan.
// A second
// first-run against an existing homelab is structurally coerced to an
// expansion instead of minting a parallel homelab (bead kombify-Techstack-4jhr).
package stacks

import (
	"context"
	"github.com/kombifyio/homelab/internal/layoutadvice"
	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/routes/auth"
	"github.com/kombifyio/homelab/internal/routes/trust"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const (
	// stackConfigKeySpecV2 is the config_json key holding the projected
	// Architecture v2 stack spec â€” the join/rollout authority for native-v2
	// stacks. pkg/jobs mirrors this literal (payload contract).
	stackConfigKeySpecV2 = "stack_spec_v2"
	// stackConfigKeySpecV1State demotes the frozen user_config sibling after
	// a governed migrate-on-write. The v1 document stays available as audit
	// evidence, but stack_spec_v2 is the only join/rollout authority.
	stackConfigKeySpecV1State = "stack_spec_v1_state"
	stackConfigSpecV1Archived = "archived"

	maxWizardRunBodyBytes = 2 << 20

	wizardRunUserGuidanceKey = "user_guidance"
	wizardRunGuidanceTitle   = "title"
	wizardRunGuidanceBody    = "body"

	wizardRunKindFound = specv2.KitAssignmentFound
	wizardRunKindJoin  = specv2.KitAssignmentJoin

	// Queued-job literals shared with the legacy create dispatch paths in
	// crud_handlers.go.
	wizardRunProvisionJobType = "provision"
	wizardRunDeployJobType    = "deploy"
	wizardRunQueuedNoOrchStep = "Queued (no orchestrator available)"

	// Run response states: found runs enter provisioning, joins wait for the
	// new node's pairing.
	wizardRunStateField           = "state"
	wizardRunStateProvisioning    = "provisioning"
	wizardRunStateAwaitingPairing = "awaiting_pairing"
	wizardRunExistingServerIDs    = "existing_server_ids"
	wizardRunPlannedServerID      = "planned_server_id"
)

// WizardRunRouteConfig wires the wizard-run facade. Seeds, Projector,
// Validator, and Migrator are release-bound dependencies; Trust carries the
// pairing mint stores.
type WizardRunRouteConfig struct {
	AuthRuntime      auth.RuntimeStore
	Orch             *orchestrator.Orchestrator
	DeploymentMode   config.DeploymentMode
	Features         managedRuntimeFeatureChecker
	Seeds            specv2.SeedSource
	Projector        specv2.Projector
	Validator        specv2.SpecValidator
	Migrator         specv2.SpecMigrator
	ReleaseVersion   string
	Trust            trust.RouteStores
	ManagedLeases    jobs.ManagedLeaseManager
	ManagedExpansion WizardManagedRuntimeExpansion
	ExistingServers  WizardExistingServers
	// ExistingHomeAssistant tells whether the named existing server has a Home
	// Assistant and how far that answer reaches (specv2.ExistingAppSearch*).
	ExistingHomeAssistant func(ctx context.Context, tenantID, ownerID, serverID string) (present bool, search string)
	// HomeAddress reads the kombify.me address the owner confirmed for the
	// home on a connected server, on a Homelab that cannot register one
	// itself. Nil refuses access on the go without an own domain, as before.
	HomeAddress WizardHomeAddress
	// MultiNodeJoin gates an enrolled server joining a deployment on the
	// pinned StackKits release. Nil refuses every such join.
	MultiNodeJoin      WizardMultiNodeJoin
	GuestProvisioner   WizardGuestProvisioner
	NotificationOutbox productnotifications.ProductEventEnqueuer
	Wallet             controlplane.WalletStore
	IdentityRuntime    WizardIdentityRuntime
	// KombifyWallet is the central kombify Wallet client. Nil means the
	// deployment reads the built-in (legacy) wallet through Wallet.
	KombifyWallet *kombifywallet.Client
	// AddressEnrollment enrolls a homelab on the person's own server at
	// kombify Me. Nil refuses such a run for its missing domain.
	AddressEnrollment WizardAddressEnrollment
	// LayoutAdvice revalidates and accepts layout recommendations a run
	// carries. Nil refuses runs that carry one.
	LayoutAdvice *layoutadvice.Service
	// LANBridge returns the enabled private-LAN bridge of a Homelab that runs
	// on a computer at home, with the pin of its certificate, or "" without one.
	LANBridge func() (origin, pin string)
	// GuardBinaryPins resolves the verified HOMELAB_BINARY_SHA256 pin string
	// from the canonical signed-release authority in package routes, avoiding a
	// package cycle without duplicating verification logic. Nil fails closed on
	// remote SSH enrollment.
	GuardBinaryPins func() (string, error)
}

// WizardManagedRuntimeExpansion is the narrow adapter boundary from the
// wizard facade to the canonical managed-runtime authority. The implementation
// lives in package routes; keeping this contract here avoids a package cycle
// without duplicating provider control, admission, or receipt logic.
type WizardManagedRuntimeExpansion interface {
	Execute(*httpx.Event, WizardManagedRuntimeExpansionRequest) (*WizardManagedRuntimeExpansionResult, error)
}

type WizardManagedRuntimeExpansionFunc func(*httpx.Event, WizardManagedRuntimeExpansionRequest) (*WizardManagedRuntimeExpansionResult, error)

func (execute WizardManagedRuntimeExpansionFunc) Execute(e *httpx.Event, request WizardManagedRuntimeExpansionRequest) (*WizardManagedRuntimeExpansionResult, error) {
	return execute(e, request)
}

type WizardManagedRuntimeExpansionRequest struct {
	StackID           string
	IdempotencyKey    string
	RuntimeSlotKey    string
	NodeRole          string
	RuntimeOfferingID string
	ProviderID        string
	ProviderRegion    string
	IONOSDatacenter   string
	StackKit          string
	Services          []string
}

// WizardManagedRuntimeExpansionResult is the secret-free correlation receipt
// copied from the canonical authority into the durable wizard-run ledger.
type WizardManagedRuntimeExpansionResult struct {
	StackID              string
	JobID                string
	RuntimeSlotKey       string
	RuntimeSlotID        string
	LeaseID              string
	RuntimeServerID      string
	ResourceGenerationID string
	OperationID          string
	ProviderID           string
	ProviderRegion       string
	IONOSDatacenter      string
	NodeRole             string
	RuntimeOfferingID    string
	EnrollmentStatus     string
	RuntimePhase         string
	IdempotentReplay     bool
	Message              string
	Warnings             []string
}

type wizardRunHandlers struct {
	crud       crudRouteHandlers
	wizardRuns controlplane.WizardRunStore
	// selfDisclosures reads the creating person's setup_autonomy proposal.
	selfDisclosures controlplane.OperatorSelfDisclosureStore
	cfg             WizardRunRouteConfig
	// identitySnapshots coalesces the dashboard's identity reads per stack.
	identitySnapshots *identitySnapshotCoalescer
}

// RegisterWizardRunRoutes registers POST /api/v1/wizard/runs. The facade is
// Postgres-first: without control-plane stores it fails closed (503), the
// PocketBase legacy lane is deliberately not supported here.
func RegisterWizardRunRoutes(r *httpx.Router, cfg WizardRunRouteConfig) {
	h := newWizardRunHandlers(cfg)
	r.POST("/api/v1/wizard/runs", h.createWizardRun)
	r.GET("/api/v1/stacks/{id}/use-cases/configuration", h.getUseCaseConfiguration)
	r.POST("/api/v1/stacks/{id}/use-cases/{workload}/configure", h.configureUseCase)
	r.POST("/api/v1/stacks/{id}/use-cases/remove", h.removeUseCase)
	r.GET("/api/v1/stacks/{id}/media-folder", h.getMediaFolder)
	r.POST("/api/v1/stacks/{id}/media-folder", h.changeMediaFolder)
	// GET /api/v1/wizard/runs/active - the owner's latest run with a live job
	// snapshot; the dashboard banner and the creating page's resume use it.
	r.GET("/api/v1/wizard/runs/active", h.getActiveWizardRun)
	// POST /api/v1/wizard/runs/{runId}/dismiss - hide one run's notice for its
	// owner on every device.
	r.POST("/api/v1/wizard/runs/{runId}/dismiss", h.dismissWizardRun)
	// POST /api/v1/stacks/{id}/resume-remote-enrollment - Retry connect-remote
	// Guard enrollment on the persisted SSH connection without rerunning StackKit.
	r.POST("/api/v1/stacks/{id}/resume-remote-enrollment", h.resumeRemoteEnrollment)
	r.GET("/api/v1/stacks/{id}/identity", h.getStackIdentity)
	r.POST("/api/v1/stacks/{id}/identity/owner-activation", h.issueOwnerActivation)
	r.POST("/api/v1/stacks/{id}/identity/recovery/setup", h.setupOwnerRecovery)
	r.POST("/api/v1/stacks/{id}/identity/recovery/acknowledge", h.acknowledgeOwnerRecovery)
	r.POST("/api/v1/stacks/{id}/identity/recovery/set", h.writeOwnerRecoverySet)
	r.POST("/api/v1/stacks/{id}/identity/household-invitations", h.createHouseholdInvitation)
}

// newWizardRunHandlers builds the wizard handlers from the route config. The
// durable remote-enrollment executor uses the same construction so the queue
// handler and the HTTP routes share one wallet/pairing custody path.
func newWizardRunHandlers(cfg WizardRunRouteConfig) wizardRunHandlers {
	if cfg.IdentityRuntime == nil && cfg.Orch != nil {
		cfg.IdentityRuntime = orchestratorWizardIdentityRuntime{orch: cfg.Orch}
	}
	stores := currentControlPlaneStores()
	return wizardRunHandlers{
		crud: crudRouteHandlers{
			authRuntime:        cfg.AuthRuntime,
			orch:               cfg.Orch,
			deploymentMode:     cfg.DeploymentMode,
			stackStore:         stores.Stacks,
			homelabStore:       stores.Homelabs,
			jobStore:           stores.Jobs,
			walletStore:        stores.Wallet,
			activityStore:      stores.Activity,
			serverStore:        stores.Servers,
			serviceStore:       stores.Services,
			routingStore:       stores.Routing,
			runtimeFeatures:    cfg.Features,
			managedLeases:      cfg.ManagedLeases,
			notificationOutbox: cfg.NotificationOutbox,
			kombifyWallet:      cfg.KombifyWallet,
		},
		wizardRuns:        stores.WizardRuns,
		selfDisclosures:   stores.SelfDisclosures,
		cfg:               cfg,
		identitySnapshots: newIdentitySnapshotCoalescer(),
	}
}
