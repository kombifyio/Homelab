package unifier

import (
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/core"
)

// The declared experience answer is the most trusted techiness source: it
// must decide the operator band of a recommendation, and without it the
// observed channel baseline stays in charge.
func TestSelfDisclosureExperienceDecidesRecommendationOperatorBand(t *testing.T) {
	authority := NewWizardRecommendationAuthority(nil)
	request := core.WizardRecommendationRequest{Goals: []string{"photos"}, DeploymentLane: "self-hosted", Surface: "easy"}

	cases := []struct {
		experience string
		band       string
	}{
		{core.SelfDisclosureExperienceHandsOff, "oneclick"},
		{core.SelfDisclosureExperienceGuided, "guided"},
		{core.SelfDisclosureExperienceCurious, "guided"},
		{core.SelfDisclosureExperienceTechie, "techie"},
		{core.SelfDisclosureExperienceExpert, "expert"},
	}
	for _, tc := range cases {
		response := authority.Recommend(WizardRecommendationEvaluation{
			Request:                 request,
			TenantID:                "tenant-1",
			OwnerID:                 "owner-1",
			SelfDisclosure:          &core.OperatorSelfDisclosure{Experience: tc.experience, Placement: "home"},
			SelfDisclosureUpdatedAt: time.Now(),
		})
		operator := response.DecisionContext.Operator
		if operator == nil || operator.Band != tc.band || operator.Source != selfDisclosureSource {
			t.Fatalf("experience %q produced operator %#v, want band %q from self-disclosure", tc.experience, operator, tc.band)
		}
	}

	baseline := authority.Recommend(WizardRecommendationEvaluation{
		Request:        request,
		SelfDisclosure: &core.OperatorSelfDisclosure{Placement: "home"},
	})
	if operator := baseline.DecisionContext.Operator; operator == nil || operator.Source == selfDisclosureSource {
		t.Fatalf("disclosure without an experience answer must keep the observed baseline, got %#v", operator)
	}
}

func TestSelfDisclosureAffinityAndAutonomyAreIndependent(t *testing.T) {
	for affinity, score := range map[string]int{"starter": 2, "everyday": 4, "builder": 8, "expert": 10} {
		for autonomy, level := range map[string]string{"manual": "clean", "assisted": "identity", "tailored": "tailored", "": "tailored"} {
			disclosure := &core.OperatorSelfDisclosure{TechAffinity: affinity, SetupAutonomy: autonomy}
			profile := OperatorCapabilityFromSelfDisclosure(disclosure, time.Now())
			if profile == nil || profile.Score != score || profile.Band != operatorCapabilityBand(score) {
				t.Fatalf("affinity %s autonomy %s: %+v", affinity, autonomy, profile)
			}
			got, source := BootstrapLevelFromSelfDisclosure(disclosure)
			wantSource := "unifier_proposal"
			if autonomy == "" {
				wantSource = "system_default"
			}
			if got != level || source != wantSource {
				t.Fatalf("affinity %s autonomy %s proposed %s/%s", affinity, autonomy, got, source)
			}
			found := false
			for _, constraint := range selfDisclosureConstraints(disclosure) {
				if constraint.Key == "install.bootstrapLevel" {
					found = constraint.Value == level && constraint.Source == wantSource
				}
			}
			if !found {
				t.Fatalf("bootstrap proposal not carried in decision constraints: %s/%s", affinity, autonomy)
			}
		}
	}
	if level, source := BootstrapLevelFromSelfDisclosure(nil); level != "tailored" || source != "system_default" {
		t.Fatalf("unanswered default %s/%s", level, source)
	}
	for score := 3; score <= 6; score++ {
		band := operatorCapabilityBand(score)
		guidance := buildGuidance(&core.DecisionContext{Operator: &core.OperatorCapabilityProfile{Score: score, Band: band}})
		if band != "guided" || len(guidance) == 0 || guidance[0].Code != "guided_choices" {
			t.Fatalf("channel score %d fell through guidance: %s %+v", score, band, guidance)
		}
	}
}
