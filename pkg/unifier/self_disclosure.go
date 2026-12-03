package unifier

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/core"
)

const (
	selfDisclosureSource = "self-disclosure"
	// Voluntary self-disclosure is the most trusted techiness source
	// (CREATION-EXPERIENCE-STANDARD §4), so it starts above the inferred
	// baseline confidence of 0.55.
	selfDisclosureConfidence = 0.85
)

var selfDisclosureAffinityScores = map[string]int{
	"starter": 2, "everyday": 4, "builder": 8, "expert": 10,
}

// OperatorCapabilityFromSelfDisclosure derives the capability profile from a
// voluntary self-disclosure. It returns nil when the operator did not answer
// the tech-affinity question (or its legacy experience equivalent): the other
// answers are context, not techiness, and
// the observed channel baseline stays in charge.
func OperatorCapabilityFromSelfDisclosure(disclosure *core.OperatorSelfDisclosure, updatedAt time.Time) *core.OperatorCapabilityProfile {
	if disclosure == nil {
		return nil
	}
	affinity := disclosure.Canonical().TechAffinity
	score, ok := selfDisclosureAffinityScores[affinity]
	if !ok {
		return nil
	}
	profile := &core.OperatorCapabilityProfile{
		Score:      score,
		Confidence: selfDisclosureConfidence,
		Source:     selfDisclosureSource,
		Evidence: []core.OperatorCapabilityEvidence{{
			Signal: "self-disclosure:tech_affinity:" + affinity,
			Weight: score,
			Source: selfDisclosureSource,
		}},
		UpdatedAt: updatedAt.UTC(),
	}
	normalizeOperatorCapability(profile)
	return profile
}

// selfDisclosureConstraints projects the non-techiness answers into soft
// decision constraints. They inform guidance and ranking context but never
// override an explicit wizard choice, so none of them is required.
func selfDisclosureConstraints(disclosure *core.OperatorSelfDisclosure) []core.DecisionConstraint {
	if disclosure == nil {
		disclosure = &core.OperatorSelfDisclosure{}
	}
	constraints := make([]core.DecisionConstraint, 0, 8)
	add := func(key, value string) {
		if value = strings.TrimSpace(value); value != "" {
			constraints = append(constraints, core.DecisionConstraint{Key: key, Value: value, Source: selfDisclosureSource})
		}
	}
	level, source := BootstrapLevelFromSelfDisclosure(disclosure)
	constraints = append(constraints,
		core.DecisionConstraint{Key: "install.bootstrapLevel", Value: level, Source: source},
		core.DecisionConstraint{Key: "install.bootstrapLevelSource", Value: source, Source: source})
	add("self_disclosure.placement", disclosure.Placement)
	add("self_disclosure.household", disclosure.Household)
	for _, hardware := range disclosure.Hardware {
		add("self_disclosure.hardware", hardware)
	}
	for _, motivation := range disclosure.Motivations {
		add("self_disclosure.motivation", motivation)
	}
	for _, goal := range disclosure.Goals {
		add("self_disclosure.goal", goal)
	}
	return constraints
}

// BootstrapLevelFromSelfDisclosure proposes only the creating principal's
// future stack default. Existing stacks retain their persisted install values.
func BootstrapLevelFromSelfDisclosure(disclosure *core.OperatorSelfDisclosure) (level, source string) {
	if disclosure != nil {
		switch disclosure.SetupAutonomy {
		case "manual":
			return "clean", "unifier_proposal"
		case "assisted":
			return "identity", "unifier_proposal"
		case "tailored":
			return "tailored", "unifier_proposal"
		}
	}
	return "tailored", "system_default"
}
