package unifier

import (
	"context"
	"fmt"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// A use case and its add-on workloads are one placed unit, so an add-on can
// never land away from its primary (StackKits rejects such a split).
func TestFootprintDemandsGroupAddOnsWithTheirUseCase(t *testing.T) {
	catalog := stackkitrelease.UseCaseCatalog{UseCases: []stackkitrelease.UseCase{
		{ID: "photos", Title: "Photos", AddOns: []stackkitrelease.UseCaseAddOn{{ID: "photos-share"}}},
	}}
	demands := footprintDemands(catalog, []stackkitrelease.WorkloadFootprint{
		{Workload: "photos", Module: "stackkits-immich-runtime", ReservationProvenance: "measured", Reservation: stackkitrelease.UseCaseResources{RAMGB: 2}},
		{Workload: "photos-share", Module: "stackkits-photos-share-runtime", ReservationProvenance: "measured", Reservation: stackkitrelease.UseCaseResources{RAMGB: 0.5}},
	})
	if len(demands) != 1 || demands[0].Workload != "photos" || len(demands[0].Workloads) != 2 || demands[0].Reservation.RAMGB != 2.5 {
		t.Fatalf("want one photos unit with both workloads, got %+v", demands)
	}
}

// Creation Decision Matrix row "Choose another server" (docs/CREATION-DECISION-MATRIX.md):
// the owner's server choice for a use case is a pin the planner re-solves
// with. A feasible choice places the use case on the chosen server under
// that server's StackSpec node, which becomes its placement.nodeRefs; a
// choice without room is a conflict that names the chosen server, never a
// silent move elsewhere.
func TestOwnerPinPlacesUseCaseOnTheChosenServer(t *testing.T) {
	catalog, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	worker := func(id, name string, cores int, ramGB int, ip string) core.Worker {
		return core.Worker{
			ID: "worker-" + id, ServerID: id, Name: name, Status: "online",
			Tags: map[string]string{"ip": ip},
			Capabilities: core.WorkerCapabilities{
				CPU: cores, RAM: ramGB * 1024, Disk: 2048, Arch: "amd64", AMD64MicroarchitectureLevel: 3,
			},
		}
	}
	input := func(pins map[string]string, workers ...core.Worker) LayoutInput {
		in := LayoutInput{
			Scope: "stack:alpha", StackID: "alpha", OwnerID: "owner", Workers: workers, PrimaryServerID: "srv-main",
			SpecNodeRefs: map[string]string{}, NodeRoles: map[string][]string{}, Goals: []string{"photos"}, Pins: pins,
		}
		for _, w := range workers {
			in.SpecNodeRefs[w.ServerID] = "node-" + w.ServerID
			in.NodeRoles[w.ServerID] = []string{"controller"}
		}
		return in
	}
	main, spare, tiny := worker("srv-main", "main", 16, 64, "192.168.10.10"), worker("srv-spare", "spare", 8, 32, "192.168.10.11"), worker("srv-tiny", "tiny", 1, 1, "192.168.10.12")
	plan := func(in LayoutInput) LayoutComputation {
		t.Helper()
		computation, err := ComputeLayout(context.Background(), catalog, in, nil)
		if err != nil {
			t.Fatal(err)
		}
		return computation
	}

	recommended := plan(input(nil, main, spare))
	if recommended.Result.Outcome != layout.OutcomeFeasible || len(recommended.Result.Options[0].Assignments) != 1 {
		t.Fatalf("photos must fit the homelab without a choice, got %+v", recommended.Result)
	}
	other := "srv-spare"
	if recommended.Result.Options[0].Assignments[0].NodeID == other {
		other = "srv-main"
	}

	chosen := plan(input(map[string]string{"photos": other}, main, spare))
	if chosen.Result.Outcome != layout.OutcomeFeasible || len(chosen.Result.Options) == 0 {
		t.Fatalf("a choice with room must stay feasible, got %+v", chosen.Result)
	}
	assignment := chosen.Result.Options[0].Assignments[0]
	if assignment.NodeID != other || assignment.SpecNodeRef != "node-"+other || len(assignment.Reasons) == 0 || assignment.Reasons[0].Code != layout.PinOwnerChoice {
		t.Fatalf("photos must run on the chosen %s under its node ref with reason %s, got %+v", other, layout.PinOwnerChoice, assignment)
	}
	if len(chosen.Problem.Pins) != 1 || chosen.Problem.Pins[0] != (layout.Pin{Workload: "photos", NodeID: other, Reason: layout.PinOwnerChoice}) {
		t.Fatalf("the choice must be a pin of the problem, got %+v", chosen.Problem.Pins)
	}
	if chosen.Problem.Digest == recommended.Problem.Digest {
		t.Fatal("a choice must change the problem digest, so acceptance re-solves it")
	}
	// The accepted assignment is what reaches the StackSpec.
	spec := map[string]any{
		"nodes":     []any{map[string]any{"id": "node-srv-main"}, map[string]any{"id": "node-srv-spare"}},
		"workloads": map[string]any{"photos": map[string]any{"placement": map[string]any{"nodeRefs": []any{}}}},
	}
	if err := specv2.ApplyLayoutNodeRefs(spec, map[string]string{"photos": assignment.SpecNodeRef}); err != nil {
		t.Fatal(err)
	}
	refs := spec["workloads"].(map[string]any)["photos"].(map[string]any)["placement"].(map[string]any)["nodeRefs"]
	if got := fmt.Sprint(refs); got != "[node-"+other+"]" {
		t.Fatalf("photos.placement.nodeRefs must name the chosen server's node, got %s", got)
	}

	refused := plan(input(map[string]string{"photos": "srv-tiny"}, main, spare, tiny))
	if refused.Result.Outcome != layout.OutcomeProvenInfeasible || len(refused.Result.Options) != 0 || len(refused.Result.Conflicts) != 1 {
		t.Fatalf("a choice without room must be proven infeasible with no option, got %+v", refused.Result)
	}
	var named bool
	for _, reason := range refused.Result.Conflicts[0].Reasons {
		named = named || (reason.Code == "chosen_node_lacks_room" && reason.Params["node"] == "tiny")
	}
	if !named {
		t.Fatalf("the conflict must name the chosen server, got %+v", refused.Result.Conflicts[0].Reasons)
	}

	// An add-on of a running use case stays with it: the choice never
	// splits it away (StackKits rejects such a split).
	addOn := input(map[string]string{"photos": "srv-spare"}, main, spare)
	addOn.Settings = map[string]map[string]any{"photos": {"public-sharing": true}}
	addOn.Existing = []layout.Component{{ID: "photos", Workload: "photos", NodeID: "srv-main", Management: layout.ManagementManaged}}
	kept := plan(addOn)
	if len(kept.Problem.Pins) != 1 || kept.Problem.Pins[0].NodeID != "srv-main" || kept.Problem.Pins[0].Reason != "with_use_case" {
		t.Fatalf("the add-on must stay with its running use case despite a choice, got %+v", kept.Problem.Pins)
	}
}

func TestMultiNodeLayoutRejectsUnreachableNodeAddress(t *testing.T) {
	catalog, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	worker := func(id, name, ip string) core.Worker {
		return core.Worker{
			ID: "worker-" + id, ServerID: id, Name: name, Status: "online",
			Tags: map[string]string{"ip": ip},
			Capabilities: core.WorkerCapabilities{
				CPU: 8, RAM: 16384, Disk: 500, Arch: "amd64", AMD64MicroarchitectureLevel: 3,
			},
		}
	}

	// Both connected nodes lack concrete non-loopback unicast addresses ->
	// OutcomeUnknown with node_address_unreachable note.
	badA := worker("srv-a", "node-a", "")
	badB := worker("srv-b", "node-b", "127.0.0.1")
	comp, err := ComputeLayout(context.Background(), catalog, LayoutInput{
		Scope:           "stack:beta",
		StackID:         "beta",
		OwnerID:         "owner",
		Workers:         []core.Worker{badA, badB},
		PrimaryServerID: "srv-a",
		SpecNodeRefs:    map[string]string{"srv-a": "node-a", "srv-b": "node-b"},
		NodeRoles:       map[string][]string{"srv-a": {"controller"}, "srv-b": {"worker"}},
		Goals:           []string{"files"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if comp.Result.Outcome != layout.OutcomeUnknown {
		t.Fatalf("expected OutcomeUnknown for unreachable multi-node addresses, got %+v", comp.Result)
	}
	foundNote := false
	for _, note := range comp.Result.Notes {
		if note.Code == "node_address_unreachable" {
			foundNote = true
			break
		}
	}
	if !foundNote {
		t.Fatalf("expected node_address_unreachable note, got %+v", comp.Result.Notes)
	}

	// Two connected nodes with link-local / IPv6 loopback addresses ->
	// OutcomeUnknown with node_address_unreachable note.
	badLL := worker("srv-a", "node-a", "fe80::1")
	badV6 := worker("srv-b", "node-b", "::1")
	compLL, err := ComputeLayout(context.Background(), catalog, LayoutInput{
		Scope:           "stack:beta-ll",
		StackID:         "beta-ll",
		OwnerID:         "owner",
		Workers:         []core.Worker{badLL, badV6},
		PrimaryServerID: "srv-a",
		SpecNodeRefs:    map[string]string{"srv-a": "node-a", "srv-b": "node-b"},
		NodeRoles:       map[string][]string{"srv-a": {"controller"}, "srv-b": {"worker"}},
		Goals:           []string{"files"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if compLL.Result.Outcome != layout.OutcomeUnknown {
		t.Fatalf("expected OutcomeUnknown for link-local/loopback multi-node addresses, got %+v", compLL.Result)
	}
	foundLLNote := false
	for _, note := range compLL.Result.Notes {
		if note.Code == "node_address_unreachable" {
			foundLLNote = true
			break
		}
	}
	if !foundLLNote {
		t.Fatalf("expected node_address_unreachable note for link-local multi-node, got %+v", compLL.Result.Notes)
	}

	// Mixed multi-node: reachable node remains eligible, link-local node is excluded with node_address_unreachable.
	goodA := worker("srv-a", "node-a", "192.168.10.10")
	linkLocalB := worker("srv-b", "node-b", "fe80::1")
	compMixed, err := ComputeLayout(context.Background(), catalog, LayoutInput{
		Scope:           "stack:beta-mixed",
		StackID:         "beta-mixed",
		OwnerID:         "owner",
		Workers:         []core.Worker{goodA, linkLocalB},
		PrimaryServerID: "srv-a",
		SpecNodeRefs:    map[string]string{"srv-a": "node-a", "srv-b": "node-b"},
		NodeRoles:       map[string][]string{"srv-a": {"controller"}, "srv-b": {"worker"}},
		Goals:           []string{"files"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	foundMixedNote := false
	for _, note := range compMixed.Result.Notes {
		if note.Code == "node_address_unreachable" && note.Params["node"] == "node-b" {
			foundMixedNote = true
			break
		}
	}
	if !foundMixedNote || compMixed.Result.Outcome != layout.OutcomeFeasible || len(compMixed.Result.Options) == 0 || len(compMixed.Result.Options[0].Loads) != 1 || compMixed.Result.Options[0].Loads[0].NodeID != "srv-a" {
		t.Fatalf("expected reachable node-a placed and link-local node-b excluded with node_address_unreachable, got %+v", compMixed.Result)
	}
}

func TestSingleNodeLoopbackAndLinkLocalRemainPlaceable(t *testing.T) {
	catalog, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"127.0.0.1", "::1", "fe80::1"} {
		single := core.Worker{
			ID: "worker-srv-1", ServerID: "srv-1", Name: "single-node", Status: "online",
			Tags: map[string]string{"ip": addr},
			Capabilities: core.WorkerCapabilities{
				CPU: 8, RAM: 16384, Disk: 500, Arch: "amd64", AMD64MicroarchitectureLevel: 3,
			},
		}
		comp, err := ComputeLayout(context.Background(), catalog, LayoutInput{
			Scope:           "stack:single",
			StackID:         "single",
			OwnerID:         "owner",
			Workers:         []core.Worker{single},
			PrimaryServerID: "srv-1",
			SpecNodeRefs:    map[string]string{"srv-1": "node-srv-1"},
			NodeRoles:       map[string][]string{"srv-1": {"controller"}},
			Goals:           []string{"files"},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if comp.Result.Outcome != layout.OutcomeFeasible || len(comp.Result.Options) == 0 || len(comp.Result.Options[0].Assignments) != 1 {
			t.Fatalf("single-node homelab with address %q must remain placeable, got %+v", addr, comp.Result)
		}
	}
}

// cloudEligibleCatalog is the pinned catalog with the named modules declared
// Cloud-eligible, as a StackKits release with the cloudEligible field would
// publish them. The pinned release itself carries no such field.
func cloudEligibleCatalog(t *testing.T, modules ...string) stackkitrelease.UseCaseCatalog {
	t.Helper()
	catalog, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	mark := func(alternatives []stackkitrelease.UseCaseAlternative) {
		for a := range alternatives {
			for m := range alternatives[a].Modules {
				for _, id := range modules {
					if alternatives[a].Modules[m].ID == id {
						alternatives[a].Modules[m].CloudEligible = true
					}
				}
			}
		}
	}
	for u := range catalog.UseCases {
		mark(catalog.UseCases[u].Alternatives)
		for a := range catalog.UseCases[u].AddOns {
			mark(catalog.UseCases[u].AddOns[a].Alternatives)
		}
	}
	return catalog
}

// modernLayoutInput is a Modern Homelab layout over one home server (the
// primary) and the given Cloud server.
func modernLayoutInput(goals []string, cloud core.Worker) LayoutInput {
	home := siteWorker("srv-home", "local", "")
	return LayoutInput{Scope: "stack:alpha", StackID: "alpha", OwnerID: "owner", Goals: goals, MultiSite: true,
		Workers: []core.Worker{home, cloud}, PrimaryServerID: home.ServerID,
		SpecNodeRefs: map[string]string{home.ServerID: "node-home", cloud.ServerID: "node-cloud"},
		NodeRoles:    map[string][]string{home.ServerID: {"controller"}, cloud.ServerID: {"controller"}}}
}

func layoutDemand(t *testing.T, computation LayoutComputation, goal string) layout.Demand {
	t.Helper()
	for _, demand := range computation.Problem.Demands {
		if demand.Goal == goal {
			return demand
		}
	}
	t.Fatalf("no demand for %s in %+v", goal, computation.Problem.Demands)
	return layout.Demand{}
}

func layoutPin(computation LayoutComputation, workload string) (layout.Pin, bool) {
	for _, pin := range computation.Problem.Pins {
		if pin.Workload == workload {
			return pin, true
		}
	}
	return layout.Pin{}, false
}

func layoutNodeOf(computation LayoutComputation, workload string) string {
	if computation.Result.Outcome != layout.OutcomeFeasible || len(computation.Result.Options) == 0 {
		return ""
	}
	for _, assignment := range computation.Result.Options[0].Assignments {
		if assignment.Workload == workload {
			return assignment.NodeID
		}
	}
	return ""
}

// Brief F0 (Modern planner eligibility): in a Modern Homelab layout a use
// case may reach the Cloud server only if StackKits declares every one of its
// modules Cloud-eligible; everything else is home-only and never spills to
// the Cloud. Single-site layouts are unchanged.
func TestModernPlannerPlacesOnlyCloudEligibleUseCasesOnTheCloud(t *testing.T) {
	pinned, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	// dev's default alternative (gitea) and its policy-sized footprint stand
	// in for a Cloud-eligible application with no measured profile.
	eligible := cloudEligibleCatalog(t, "stackkits-gitea-runtime")
	cloud := siteWorker("srv-vps", "cloud", "")
	compute := func(catalog stackkitrelease.UseCaseCatalog, in LayoutInput) LayoutComputation {
		t.Helper()
		computation, err := ComputeLayout(context.Background(), catalog, in, nil)
		if err != nil {
			t.Fatal(err)
		}
		return computation
	}

	t.Run("case 1: single-site layout is unchanged", func(t *testing.T) {
		in := modernLayoutInput([]string{"dev"}, cloud)
		in.MultiSite = false
		withField, without := compute(eligible, in), compute(pinned, in)
		if withField.Problem.Digest != without.Problem.Digest {
			t.Fatalf("eligibility changed a single-site problem: %+v vs %+v", withField.Problem, without.Problem)
		}
		if demand := layoutDemand(t, withField, "dev"); demand.SiteAffinity != "" {
			t.Fatalf("a single-site demand carries affinity %q", demand.SiteAffinity)
		}
		if pin, ok := layoutPin(withField, "dev"); !ok || pin.Reason != "profile_not_measured" || pin.NodeID != "srv-home" {
			t.Fatalf("an unmeasured single-site demand must stay pinned to the primary, got %+v", withField.Problem.Pins)
		}
	})

	t.Run("case 2: eligible use case is ranked by its preference, not pinned", func(t *testing.T) {
		computation := compute(eligible, modernLayoutInput([]string{"dev"}, cloud))
		if demand := layoutDemand(t, computation, "dev"); demand.SiteAffinity != layout.SiteAffinityPreferCloud || demand.Provenance == "measured" {
			t.Fatalf("dev must keep its prefer-cloud affinity with an unmeasured profile, got %+v", demand)
		}
		if pin, ok := layoutPin(computation, "dev"); ok {
			t.Fatalf("an eligible unmeasured demand must not be pinned, got %+v", pin)
		}
		if node := layoutNodeOf(computation, "dev"); node != "srv-vps" {
			t.Fatalf("dev must be placed on the Cloud server, got %q in %+v", node, computation.Result)
		}
	})

	t.Run("case 3: one non-eligible add-on makes the use case home-only", func(t *testing.T) {
		in := modernLayoutInput([]string{"dev"}, cloud)
		in.Settings = map[string]map[string]any{"dev": {"workbench-host": true}}
		computation := compute(eligible, in)
		demand := layoutDemand(t, computation, "dev")
		if demand.SiteAffinity != layout.SiteAffinityHomeOnly || !containsString(demand.Modules, "stackkits-workbench-host-runtime") {
			t.Fatalf("dev with a non-eligible add-on must be home-only, got %+v", demand)
		}
		if pin, ok := layoutPin(computation, "dev"); !ok || pin.Reason != "profile_not_measured" || pin.NodeID != "srv-home" {
			t.Fatalf("a non-eligible unmeasured demand must be pinned to the primary, got %+v", computation.Problem.Pins)
		}
	})

	t.Run("case 4 and d15: unknown, empty and inconsistent modules are not eligible", func(t *testing.T) {
		if demandCloudEligible(eligible, layout.Demand{Goal: "dev", Modules: []string{"stackkits-gitea-runtime", "stackkits-not-in-catalog"}}) {
			t.Fatal("a module absent from the catalog was treated as eligible")
		}
		if demandCloudEligible(eligible, layout.Demand{Goal: "dev"}) {
			t.Fatal("a demand without modules was treated as eligible")
		}
		for _, id := range []string{"", "   "} {
			if eligible.ModuleCloudEligible(id) {
				t.Fatalf("module id %q was treated as eligible", id)
			}
		}
		mixed := stackkitrelease.UseCaseCatalog{UseCases: []stackkitrelease.UseCase{
			{ID: "a", Alternatives: []stackkitrelease.UseCaseAlternative{{ID: "x", Modules: []stackkitrelease.UseCaseModule{{ID: "shared", CloudEligible: true}}}}},
			{ID: "b", AddOns: []stackkitrelease.UseCaseAddOn{{ID: "b-addon", Alternatives: []stackkitrelease.UseCaseAlternative{{ID: "y", Modules: []stackkitrelease.UseCaseModule{{ID: "shared"}}}}}}},
		}}
		if mixed.ModuleCloudEligible("shared") {
			t.Fatal("a module declared eligible in one entry and not in another was treated as eligible")
		}
		mixed.UseCases[1].AddOns[0].Alternatives[0].Modules[0].CloudEligible = true
		if !mixed.ModuleCloudEligible("shared") {
			t.Fatal("a module declared eligible in every entry was refused")
		}
	})

	t.Run("case 5: the pinned catalog without the field makes everything home-only", func(t *testing.T) {
		computation := compute(pinned, modernLayoutInput([]string{"dev", "photos", "mail"}, cloud))
		for _, demand := range computation.Problem.Demands {
			if demand.SiteAffinity != layout.SiteAffinityHomeOnly {
				t.Fatalf("%s must be home-only at the pinned catalog, got %q", demand.Goal, demand.SiteAffinity)
			}
		}
	})

	t.Run("case 6 and d13: smart-home device passthrough stays home-only and pinned", func(t *testing.T) {
		catalog := cloudEligibleCatalog(t, "stackkits-home-assistant-runtime")
		// An unmeasured profile, so the primary pin is what decides.
		for u := range catalog.UseCases {
			for a := range catalog.UseCases[u].Alternatives {
				for m, module := range catalog.UseCases[u].Alternatives[a].Modules {
					if module.ID != "stackkits-home-assistant-runtime" {
						continue
					}
					for profile, facts := range module.ComputeProfileFacts {
						provenance := map[string]stackkitrelease.UseCaseResourceProvenance{}
						for key, value := range facts.Provenance {
							provenance[key] = value
						}
						provenance["reservation"] = stackkitrelease.UseCaseResourceProvenance{Source: "policy"}
						facts.Provenance = provenance
						catalog.UseCases[u].Alternatives[a].Modules[m].ComputeProfileFacts[profile] = facts
					}
				}
			}
		}
		plain := compute(catalog, modernLayoutInput([]string{"smart-home"}, cloud))
		if demand := layoutDemand(t, plain, "smart-home"); demand.SiteAffinity != layout.SiteAffinityPreferHome || demand.Provenance == "measured" {
			t.Fatalf("an eligible unmeasured smart-home keeps its preference, got %+v", demand)
		}
		if pin, ok := layoutPin(plain, "smart-home"); ok {
			t.Fatalf("an eligible unmeasured smart-home must not be pinned, got %+v", pin)
		}
		in := modernLayoutInput([]string{"smart-home"}, cloud)
		in.Settings = map[string]map[string]any{"smart-home": {"device-passthrough": true}}
		passthrough := compute(catalog, in)
		if demand := layoutDemand(t, passthrough, "smart-home"); demand.SiteAffinity != layout.SiteAffinityHomeOnly {
			t.Fatalf("device passthrough must make smart-home home-only, got %q", demand.SiteAffinity)
		}
		if pin, ok := layoutPin(passthrough, "smart-home"); !ok || pin.Reason != "profile_not_measured" || pin.NodeID != "srv-home" {
			t.Fatalf("an unmeasured home-only smart-home must be pinned to the primary, got %+v", passthrough.Problem.Pins)
		}
	})

	t.Run("case 10: eligible unmeasured use case goes home when the Cloud lacks room", func(t *testing.T) {
		small := siteWorker("srv-vps", "cloud", "")
		small.Capabilities.CPU, small.Capabilities.RAM = 1, 128
		computation := compute(eligible, modernLayoutInput([]string{"dev"}, small))
		if pin, ok := layoutPin(computation, "dev"); ok {
			t.Fatalf("an eligible unmeasured demand must not be pinned, got %+v", pin)
		}
		if node := layoutNodeOf(computation, "dev"); node != "srv-home" {
			t.Fatalf("dev must fall back to the home server, got %q in %+v", node, computation.Result)
		}
	})

	t.Run("case 11: a prefer-cloud use case that is not eligible is home-only", func(t *testing.T) {
		computation := compute(eligible, modernLayoutInput([]string{"mail"}, cloud))
		if demand := layoutDemand(t, computation, "mail"); demand.SiteAffinity != layout.SiteAffinityHomeOnly {
			t.Fatalf("mail must be home-only while not eligible, got %q", demand.SiteAffinity)
		}
		if node := layoutNodeOf(computation, "mail"); node != "srv-home" {
			t.Fatalf("mail must run at home, got %q", node)
		}
	})

	t.Run("d15: a non-eligible use case never spills to the Cloud when Home is full", func(t *testing.T) {
		in := modernLayoutInput([]string{"photos"}, cloud)
		in.Workers[0].Capabilities.CPU, in.Workers[0].Capabilities.RAM = 1, 256
		computation := compute(eligible, in)
		if computation.Result.Outcome == layout.OutcomeFeasible {
			t.Fatalf("photos must not be placed while Home is full, got %+v", computation.Result)
		}
		for _, option := range computation.Result.Options {
			for _, assignment := range option.Assignments {
				if assignment.NodeID == "srv-vps" {
					t.Fatalf("photos spilled to the Cloud server: %+v", computation.Result)
				}
			}
		}
	})
}
