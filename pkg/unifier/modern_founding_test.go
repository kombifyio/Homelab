package unifier

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/layout"
)

// Only the pinned metadata's features.multiNode admits a join; a kit's name
// and tags never stand in for it.
func TestMultiNodeJoinNeedsTheDeclaredFeature(t *testing.T) {
	write := func(features string) *StackKitLoader {
		t.Helper()
		root := t.TempDir()
		dir := filepath.Join(root, StackKitModernHomelab)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		metadata := "apiVersion: stackkit.catalog/v1alpha1\nkind: KitCatalogMetadata\nmetadata:\n  name: modern-homelab\n  displayName: Modern Homelab\n  version: 1.1.0\n  tags:\n    - federation\n    - home\n    - cloud\n" + features
		if err := os.WriteFile(filepath.Join(dir, "stackkit.yaml"), []byte(metadata), 0o600); err != nil {
			t.Fatal(err)
		}
		loader, err := NewStackKitLoaderWithDir(root)
		if err != nil {
			t.Fatal(err)
		}
		return loader
	}
	if err := write("").RequireMultiNodeJoin(StackKitModernHomelab); err == nil {
		t.Fatal("federation tags admitted a join without features.multiNode")
	}
	if err := write("features:\n  multiNode: true\n").RequireMultiNodeJoin(StackKitModernHomelab); err != nil {
		t.Fatalf("a declared multiNode feature was refused: %v", err)
	}
}

type kitList []string

func (k kitList) ListStackKits() []string { return k }

func siteWorker(id, environment, stack string) core.Worker {
	return core.Worker{
		ID: "worker-" + id, ServerID: id, Name: id, Status: "online", StackID: stack, EnvironmentClass: environment,
		Tags:         map[string]string{"ip": map[string]string{"srv-vps": "203.0.113.10", "srv-home": "192.168.10.21"}[id]},
		Capabilities: core.WorkerCapabilities{CPU: 8, RAM: 16384, Disk: 512, Arch: "amd64"},
	}
}

// Modern Homelab is recommended only with the flag on and one free server at
// home plus one free Cloud server, both known from their enrollment, the
// Cloud server with a public address the home server can dial. It is
// never synthesized from a managed-cloud lane and never offered while the
// flag is off.
func TestModernIsRecommendedOnlyForTwoFreeEnrolledSites(t *testing.T) {
	authority := NewWizardRecommendationAuthority(kitList{StackKitBasement, StackKitCloud, StackKitModernHomelab})
	request := core.WizardRecommendationRequest{Goals: []string{"photos"}, DeploymentLane: "self-hosted", Surface: "easy"}
	recommend := func(enabled bool, request core.WizardRecommendationRequest, workers ...core.Worker) []core.WizardRecommendation {
		t.Helper()
		return authority.Recommend(WizardRecommendationEvaluation{
			Request: request, TenantID: "tenant-1", OwnerID: "owner-1", ModernFoundingEnabled: enabled,
			Inventory: WizardRecommendationInventory{State: "fresh", Workers: workers},
		}).Recommendations
	}
	offersModern := func(recommendations []core.WizardRecommendation) bool {
		for _, recommendation := range recommendations {
			if recommendation.StackKit == StackKitModernHomelab {
				return true
			}
			for _, alternative := range recommendation.Alternatives {
				if alternative == StackKitModernHomelab {
					return true
				}
			}
		}
		return false
	}
	home, cloud := siteWorker("home-1", "local", ""), siteWorker("vps-1", "cloud", "")
	cloud.PublicAddressReady = true
	if got := recommend(true, request, home, cloud); len(got) == 0 || got[0].StackKit != StackKitModernHomelab {
		t.Fatalf("two free enrolled sites with the flag on must recommend Modern, got %+v", got)
	}
	for name, recommendations := range map[string][]core.WizardRecommendation{
		"flag off":                              recommend(false, request, home, cloud),
		"Cloud server serves a deployment":      recommend(true, request, home, func() core.Worker { w := cloud; w.StackID = "stack-9"; return w }()),
		"Cloud server without a public address": recommend(true, request, home, siteWorker("vps-1", "cloud", "")),
		"Cloud server of unknown site":          recommend(true, request, home, siteWorker("vps-1", "unknown", "")),
		"Home server serves a deployment":       recommend(true, request, siteWorker("home-1", "local", "stack-9"), cloud),
		"managed lane is no Cloud server":       recommend(true, core.WizardRecommendationRequest{Goals: []string{"photos"}, DeploymentLane: "saas", ProviderID: "ionos", Surface: "easy"}, home),
		"offline Cloud server":                  recommend(true, request, home, func() core.Worker { w := cloud; w.Status = "offline"; return w }()),
	} {
		if offersModern(recommendations) {
			t.Fatalf("%s: Modern was offered: %+v", name, recommendations)
		}
	}
}

// A home-only workload is placed only on a server positively known to be at
// home; an unknown site is a shortfall, never a guess.
func TestHomeOnlyWorkloadNeedsAKnownHomeSite(t *testing.T) {
	addresses := map[string]string{"srv-unknown": "192.168.10.20", "srv-vps": "203.0.113.10", "srv-home": "192.168.10.21"}
	node := func(id, site string) layout.Node {
		return layout.Node{
			ID: id, Name: id, Address: addresses[id], Operator: "owner", TrustClass: layout.TrustOwnerControlled, State: layout.NodeConnected, SiteKind: site,
			Capacity: layout.Resources{CPUCores: 8, RAMGB: 16, StorageGB: 512}, CapacitySource: "inventory", Arch: "amd64",
			Availability: layout.Availability{Class: layout.AvailabilityUnknown, Source: "none"},
		}
	}
	plan := func(nodes ...layout.Node) layout.Result {
		t.Helper()
		snapshot := layout.SealSnapshot(layout.Snapshot{Scope: "stack:alpha", StackID: "alpha", Source: "worker-registry", Nodes: nodes})
		problem := layout.SealProblem(layout.Problem{SnapshotDigest: snapshot.Digest, ComputeProfile: "standard", PolicyProfile: layout.DefaultPolicyProfile,
			Demands: []layout.Demand{{Workload: "smart-home", Goal: "smart-home", Title: "Smart Home", Provenance: "measured", Band: layout.BandImportant,
				SiteAffinity: layout.SiteAffinityHomeOnly, Reservation: layout.Resources{CPUCores: 1, RAMGB: 1, StorageGB: 1}}}})
		result, err := layout.BestFit{}.Plan(context.Background(), snapshot, problem)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	refused := plan(node("srv-unknown", ""), node("srv-vps", layout.SiteKindCloud))
	named := false
	for _, conflict := range refused.Conflicts {
		for _, reason := range conflict.Reasons {
			named = named || reason.Code == "site_affinity_home_required"
		}
	}
	if refused.Outcome == layout.OutcomeFeasible || !named {
		t.Fatalf("a home-only workload was placed without a known home server: %+v", refused)
	}
	placed := plan(node("srv-unknown", ""), node("srv-vps", layout.SiteKindCloud), node("srv-home", layout.SiteKindHome))
	if placed.Outcome != layout.OutcomeFeasible || placed.Options[0].Assignments[0].NodeID != "srv-home" {
		t.Fatalf("the home-only workload must run on the known home server, got %+v", placed)
	}
}

// Outside a multi-site deployment nodes carry no site and workloads no
// affinity: the plan is the site-agnostic plan of before.
func TestSingleSiteLayoutCarriesNoSiteFacts(t *testing.T) {
	catalog, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	in := LayoutInput{Scope: "stack:alpha", StackID: "alpha", OwnerID: "owner", Goals: []string{"photos"},
		Workers:      []core.Worker{siteWorker("srv-vps", "cloud", ""), siteWorker("srv-home", "local", "")},
		SpecNodeRefs: map[string]string{}, NodeRoles: map[string][]string{}}
	computation, err := ComputeLayout(context.Background(), catalog, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range computation.Snapshot.Nodes {
		if node.SiteKind != "" {
			t.Fatalf("a single-site plan carries site kind %q", node.SiteKind)
		}
	}
	for _, demand := range computation.Problem.Demands {
		if demand.SiteAffinity != "" {
			t.Fatalf("a single-site plan carries site affinity %q", demand.SiteAffinity)
		}
	}
	in.MultiSite = true
	multi, err := ComputeLayout(context.Background(), catalog, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if multi.Result.Outcome != layout.OutcomeFeasible || multi.Result.Options[0].Assignments[0].NodeID != "srv-home" {
		t.Fatalf("in a multi-site deployment photos prefers the home server, got %+v", multi.Result)
	}
}

// Brief F0 cases 7 to 9: a pin to the Cloud server, the owner's own or an
// add-on joining its use case there, holds only for a Cloud-eligible use
// case; a non-eligible one is refused as needing a home server.
func TestModernCloudPinNeedsCloudEligibility(t *testing.T) {
	cloud := siteWorker("srv-vps", "cloud", "")
	compute := func(catalog stackkitrelease.UseCaseCatalog, in LayoutInput) LayoutComputation {
		t.Helper()
		computation, err := ComputeLayout(context.Background(), catalog, in, nil)
		if err != nil {
			t.Fatal(err)
		}
		return computation
	}
	homeRequired := func(result layout.Result) bool {
		for _, conflict := range result.Conflicts {
			for _, reason := range conflict.Reasons {
				if reason.Code == "site_affinity_home_required" {
					return true
				}
			}
		}
		return false
	}

	ownerPin := modernLayoutInput([]string{"dev"}, cloud)
	ownerPin.Pins = map[string]string{"dev": "srv-vps"}
	if refused := compute(cloudEligibleCatalog(t), ownerPin); refused.Result.Outcome == layout.OutcomeFeasible || !homeRequired(refused.Result) {
		t.Fatalf("case 7: a non-eligible use case pinned to the Cloud must be refused with site_affinity_home_required, got %+v", refused.Result)
	}
	if placed := compute(cloudEligibleCatalog(t, "stackkits-gitea-runtime"), ownerPin); layoutNodeOf(placed, "dev") != "srv-vps" {
		t.Fatalf("case 8: an eligible use case pinned to the Cloud must run there, got %+v", placed.Result)
	}

	addOn := modernLayoutInput([]string{"dev"}, cloud)
	addOn.Settings = map[string]map[string]any{"dev": {"workbench-host": true}}
	addOn.Existing = []layout.Component{{ID: "dev", Workload: "dev", NodeID: "srv-vps", Management: layout.ManagementManaged}}
	joined := compute(cloudEligibleCatalog(t, "stackkits-gitea-runtime"), addOn)
	if pin, ok := layoutPin(joined, "dev"); !ok || pin.Reason != "with_use_case" || pin.NodeID != "srv-vps" {
		t.Fatalf("case 9: the add-on must be pinned to its use case's Cloud server, got %+v", joined.Problem.Pins)
	}
	if joined.Result.Outcome == layout.OutcomeFeasible || !homeRequired(joined.Result) {
		t.Fatalf("case 9: a non-eligible add-on joining its use case on the Cloud must be refused, got %+v", joined.Result)
	}
}
