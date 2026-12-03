package unifier

import (
	"reflect"
	"testing"

	"github.com/kombifyio/homelab/pkg/core"
)

func TestGuideWizardSelectionPreselectFollowsKnownContext(t *testing.T) {
	available := []string{"photos", "files", "ai", "dev", "media"}
	request := core.WizardRecommendationRequest{SelectionIntent: "all", AvailableGoals: available}

	none := GuideWizardSelection(request, WizardRecommendationEvaluation{})
	if !reflect.DeepEqual(none.Preselect, available) || len(none.Withheld) != 0 {
		t.Fatalf("without context every available goal is selected, got %+v", none)
	}

	small := core.Worker{ID: "w1", Status: "online"}
	small.Capabilities.RAM = 8192
	known := GuideWizardSelection(request, WizardRecommendationEvaluation{
		Inventory:      WizardRecommendationInventory{Workers: []core.Worker{small}, State: "fresh"},
		SelfDisclosure: &core.OperatorSelfDisclosure{Experience: core.SelfDisclosureExperienceGuided},
	})
	if reflect.DeepEqual(known.Preselect, available) {
		t.Fatalf("a guided operator with one 8 GB device must not get everything, got %+v", known.Preselect)
	}
	for _, goal := range known.Preselect {
		if goal == "ai" || goal == "dev" {
			t.Fatalf("%s does not fit this context, got %+v", goal, known)
		}
	}
	if len(known.Withheld) == 0 {
		t.Fatal("withheld goals must be explained")
	}
}

func TestGuideWizardSelectionTipOnlyForRealSelections(t *testing.T) {
	one := GuideWizardSelection(core.WizardRecommendationRequest{Goals: []string{"files"}}, WizardRecommendationEvaluation{})
	if one != nil {
		t.Fatalf("a one-card selection yields no guidance, got %+v", one)
	}

	device := core.Worker{ID: "w1", Status: "online"}
	device.Capabilities.RAM = 8192
	many := GuideWizardSelection(core.WizardRecommendationRequest{
		Goals: []string{"files", "photos", "vault", "mail", "media", "ai"},
	}, WizardRecommendationEvaluation{Inventory: WizardRecommendationInventory{Workers: []core.Worker{device}, State: "fresh"}})
	if many == nil || many.Tip == nil || many.Tip.Code != SelectionTipLocalAI {
		t.Fatalf("an 8 GB device cannot run local AI, got %+v", many)
	}
}

func TestGuideWizardSelectionUsesServerFitProviderPriority(t *testing.T) {
	guidance := GuideWizardSelection(core.WizardRecommendationRequest{
		SelectionIntent:            "all",
		AvailableGoals:             []string{"files", "photos", "media", "ai"},
		DeploymentLane:             wizardRecommendationDeploymentSaaS,
		OfferingEntitlementChecked: true,
		AllowedOfferings:           []string{"monthly-runtime-standard"},
		ServerFit: &core.WizardServerFitRequest{
			ProviderID: "ionos",
			OfferingID: "monthly-runtime-standard",
			Source:     "managed",
		},
	}, WizardRecommendationEvaluation{})
	if guidance == nil || len(guidance.Context) == 0 || guidance.Context[0] != SelectionContextInventory {
		t.Fatalf("expected planned worker inventory context from ServerFit.ProviderID, got %+v", guidance)
	}
}

func TestSelectionDoesNotWithholdWorkloadsForTechAffinity(t *testing.T) {
	request := core.WizardRecommendationRequest{SelectionIntent: "all", AvailableGoals: []string{"dev", "automation", "network"}}
	for _, affinity := range []string{"starter", "everyday", "builder", "expert"} {
		guidance := GuideWizardSelection(request, WizardRecommendationEvaluation{SelfDisclosure: &core.OperatorSelfDisclosure{TechAffinity: affinity}})
		if guidance == nil || !reflect.DeepEqual(guidance.Preselect, request.AvailableGoals) || len(guidance.Withheld) > 0 {
			t.Fatalf("affinity %s hid workloads without capacity evidence: %+v", affinity, guidance)
		}
	}
}
