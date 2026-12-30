// Package layoutadvice turns an owner's selection into one explained,
// StackKits-verified layout recommendation and carries it through the durable
// Recommendation/v1 record. It is the single path shared by the
// recommendation routes and the wizard runs, so the advice shown and the
// advice accepted are computed the same way.
//
// Order of one computation: project the selection onto the stored StackSpec
// through the pinned release (authoring stays StackKits'), plan with the
// Unifier's Layout Planner over every server of the owner's homelab (an
// add-server change stays inside its deployment), choose the target that
// carries it out (extend a deployment, join a bare server into one, or found
// one on a bare server), write
// one nodeRef per planned workload into the target's proposal, verify that
// proposal against exact inventory with `stackkit feasibility`, and only then
// propose a record. Nothing is executed here (owner decision D2).
package layoutadvice

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// Flows that show a layout recommendation.
const (
	FlowAddServer  = "add-server"
	FlowAddUseCase = "add-use-case"

	stackSpecV2Key = "stack_spec_v2"
	plannedPrefix  = "planned:"
)

// Verification statuses of the StackKits feasibility check.
const (
	VerificationVerified    = "verified"
	VerificationInfeasible  = "infeasible"
	VerificationUnknown     = "unknown"
	VerificationUnavailable = "unavailable"
	VerificationSkipped     = "skipped"
)

var (
	// ErrStackNotFound covers a missing or foreign kit deployment.
	ErrStackNotFound = errors.New("layoutadvice: kit deployment not found")
	// ErrNoSpec means the deployment has no canonical StackSpec yet.
	ErrNoSpec = errors.New("layoutadvice: kit deployment has no canonical StackSpec")
	// ErrSelectionMismatch means a run's selection is not the accepted one.
	ErrSelectionMismatch = errors.New("layoutadvice: the run does not carry the accepted selection")
	// ErrUnverifiable means the fresh state cannot be planned and verified, so
	// shown advice cannot be accepted now.
	ErrUnverifiable = errors.New("layoutadvice: the recommendation cannot be revalidated against the current homelab")
	// ErrUnavailable means a required dependency is not configured.
	ErrUnavailable = errors.New("layoutadvice: layout recommendations are unavailable")
	// ErrPinServer means a chosen server is not one the owner's deployments
	// declare in this tenant: another tenant's or owner's, a bare server, an
	// unknown or a decommissioned one.
	ErrPinServer = errors.New("layoutadvice: the chosen server is not a server of your StackKit deployments")
	// ErrPinInvalid means a server choice does not fit the selection.
	ErrPinInvalid = errors.New("layoutadvice: the server choice does not fit the selection")
)

// StackReader loads kit deployments.
type StackReader interface {
	GetStack(ctx context.Context, tenantID, stackID string) (*controlplane.Stack, error)
	ListStacksByTenant(ctx context.Context, tenantID string) ([]controlplane.Stack, error)
}

// ServerReader lists canonical servers; an empty stack id lists the tenant's.
type ServerReader interface {
	ListServerRuntimesByTenant(ctx context.Context, tenantID, stackID string) ([]controlplane.ServerRuntime, error)
}

// JobReader reads the job that carries out an accepted recommendation.
type JobReader interface {
	GetJob(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
}

// WorkerInventory returns the owner's registry workers with their facts.
type WorkerInventory func(ctx context.Context, tenantID, ownerID string) ([]core.Worker, error)

// Service computes and records layout recommendations.
type Service struct {
	Stacks    StackReader
	Servers   ServerReader
	Workers   WorkerInventory
	Catalog   func() (stackkitrelease.UseCaseCatalog, error)
	Projector specv2.Projector
	Checker   specv2.FeasibilityChecker
	Records   actions.RecommendationAuthority
	Jobs      JobReader
	Planner   layout.Planner
	Now       func() time.Time
	// MultiNodeJoin offers a bare server joining a deployment only where the
	// pinned release declares multi-node join for its kit.
	MultiNodeJoin MultiNodeJoin

	cacheMu sync.Mutex
	cache   map[string]cachedVerification
}

type cachedVerification struct {
	verification Verification
	at           time.Time
}

const verificationCacheTTL = 10 * time.Minute

// Scope is the authenticated owner scope of a request.
type Scope struct {
	TenantID string
	OwnerID  string
	// WikiAdmitted is the owner's current managed Wiki installation
	// decision. Without it a preview never recommends a new Wiki.
	WikiAdmitted bool
	// CloudPlacement is the owner's modern_homelab_founding decision.
	// Without it a layout that places a workload on a Modern Cloud site is
	// never verified, so it cannot be accepted.
	CloudPlacement bool
}

// Selection is the owner's question, stored with the record so acceptance
// re-asks exactly it.
type Selection struct {
	Flow           string                       `json:"flow"`
	StackID        string                       `json:"stack_id"`
	Goals          []string                     `json:"goals"`
	ComputeProfile string                       `json:"compute_profile,omitempty"`
	Settings       map[string]map[string]any    `json:"use_case_settings,omitempty"`
	Capabilities   map[string]map[string]string `json:"use_case_capabilities,omitempty"`
	// PlannedNode is the node an add-server run brings, when its size is
	// known before it enrolls (a managed offering or a hypervisor guest).
	PlannedNode *PlannedNode `json:"planned_node,omitempty"`
	// Pins are the owner's "Choose another server" choices: use case id to
	// server id. An add-server selection pins only to the deployment the
	// server joins (an app whose data stays home goes to its Home server). The planner re-solves with them and
	// StackKits verifies the result before it can be accepted.
	Pins map[string]string `json:"pins,omitempty"`
}

// PlannedNode is a node with a declared size.
type PlannedNode struct {
	Name      string   `json:"name"`
	CPUCores  int      `json:"cpu_cores"`
	RAMGB     float64  `json:"ram_gb"`
	StorageGB int      `json:"storage_gb"`
	Arch      string   `json:"arch,omitempty"`
	Source    string   `json:"source"`
	Roles     []string `json:"roles,omitempty"`
	Transport string   `json:"transport,omitempty"`
}

// View is what clients render: one recommendation with plain reasons.
type View struct {
	ID             string                 `json:"id,omitempty"`
	APIVersion     string                 `json:"api_version"`
	State          string                 `json:"state"`
	Scope          string                 `json:"scope"`
	StackID        string                 `json:"stack_id"`
	Flow           string                 `json:"flow"`
	Target         Target                 `json:"target"`
	Outcome        layout.Outcome         `json:"outcome"`
	ProposalDigest string                 `json:"proposal_digest,omitempty"`
	SnapshotDigest string                 `json:"snapshot_digest"`
	MaterialDigest string                 `json:"material_digest,omitempty"`
	ExpiresAt      *time.Time             `json:"expires_at,omitempty"`
	SupersededBy   string                 `json:"superseded_by,omitempty"`
	CatalogRelease string                 `json:"catalog_release"`
	Planner        layout.PlannerIdentity `json:"planner"`
	Nodes          []NodeView             `json:"nodes"`
	Assignments    []AssignmentView       `json:"assignments"`
	Existing       []ExistingView         `json:"existing,omitempty"`
	// Servers are the servers the owner can choose for a use case instead.
	Servers      []ServerChoice    `json:"servers,omitempty"`
	Notes        []layout.Reason   `json:"notes,omitempty"`
	Conflicts    []layout.Conflict `json:"conflicts,omitempty"`
	Verification Verification      `json:"verification"`
}

// NodeView is one node of the layout.
type NodeView struct {
	ID          string `json:"id"`
	SpecNodeRef string `json:"spec_node_ref,omitempty"`
	Name        string `json:"name"`
	Primary     bool   `json:"primary,omitempty"`
	Planned     bool   `json:"planned,omitempty"`
	// StackID and StackName name the deployment the node belongs to; both
	// are empty for a bare server.
	StackID      string              `json:"stack_id,omitempty"`
	StackName    string              `json:"stack_name,omitempty"`
	State        string              `json:"state"`
	Availability layout.Availability `json:"availability"`
	Capacity     layout.Resources    `json:"capacity"`
	Reserved     layout.Resources    `json:"reserved"`
	Workloads    []string            `json:"workloads"`
}

// AssignmentView explains one placement.
type AssignmentView struct {
	Workload    string          `json:"workload"`
	Workloads   []string        `json:"workloads,omitempty"`
	Title       string          `json:"title"`
	Goal        string          `json:"goal"`
	NodeID      string          `json:"node_id"`
	NodeName    string          `json:"node_name"`
	SpecNodeRef string          `json:"spec_node_ref,omitempty"`
	Band        string          `json:"band"`
	Provenance  string          `json:"provenance"`
	Reasons     []layout.Reason `json:"reasons"`
	// SiteKind is the kind of the site of the assigned node (home or cloud)
	// where the deployment declares it.
	SiteKind string `json:"site_kind,omitempty"`
	// CloudData marks a Modern Cloud placement of a workload that keeps
	// data: it goes there only with the person's consent ("Keep {app}'s
	// data on {server}"); without it the use case is placed home.
	CloudData bool `json:"cloud_data"`
}

// ServerChoice is one server of the owner's deployments a use case can be
// pinned to.
type ServerChoice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	StackID   string `json:"stack_id"`
	StackName string `json:"stack_name"`
	Connected bool   `json:"connected"`
}

// ExistingView is a deployed workload that stays where it is.
type ExistingView struct {
	Workload string `json:"workload"`
	NodeID   string `json:"node_id"`
}

// Verification is the StackKits feasibility evidence for the shown option.
type Verification struct {
	Status          string          `json:"status"`
	Outcome         string          `json:"outcome,omitempty"`
	CLIVersion      string          `json:"cli_version,omitempty"`
	SpecDigest      string          `json:"spec_digest,omitempty"`
	InventoryDigest string          `json:"inventory_digest,omitempty"`
	Reasons         []layout.Reason `json:"reasons,omitempty"`
}

// recordPayload is the record body: the question and the shown answer.
type recordPayload struct {
	Selection Selection `json:"selection"`
	View      View      `json:"view"`
}

// computed is one complete evaluation.
type computed struct {
	view        View
	target      Target
	computation unifier.LayoutComputation
	proposal    map[string]any
	assignments map[string]string
	material    string
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Preview computes, verifies and records the recommendation for a selection.
// A record exists only for a verified option; anything else is returned as a
// view without a record, so unverified advice is never accepted.
func (s *Service) Preview(ctx context.Context, scope Scope, selection Selection) (View, error) {
	if s == nil || s.Stacks == nil || s.Servers == nil || s.Workers == nil || s.Catalog == nil || s.Projector == nil || s.Records == nil {
		return View{}, ErrUnavailable
	}
	selection = normalizeSelection(selection)
	stack, spec, err := s.ownedSpec(ctx, scope, selection.StackID)
	if err != nil {
		return View{}, err
	}
	// A recommendation is never made for a Wiki the run would refuse.
	if !scope.WikiAdmitted && jobs.SelectsManagedWiki(selection.Goals) {
		raw, err := json.Marshal(spec)
		if err != nil {
			return View{}, err
		}
		if existing, err := jobs.ManagedWikiSelectionPresent(raw); err != nil || !existing {
			return View{}, jobs.ErrManagedWikiInstallNotAdmitted
		}
	}
	result, err := s.evaluate(ctx, scope, stack, spec, selection, s.projections(ctx, selection, nil))
	if err != nil {
		return View{}, err
	}
	if result.view.Outcome != layout.OutcomeFeasible || result.view.Verification.Status != VerificationVerified {
		result.view.State = "unverified"
		return result.view, nil
	}
	record, err := s.Records.Propose(ctx, s.proposal(scope, selection, result))
	if err != nil {
		return View{}, err
	}
	return viewFromRecord(*record, result.view), nil
}
