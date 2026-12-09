package specv2

import (
	"fmt"
	"strings"
)

// Closed provenance vocabulary of the StackKits #InstallIntentV2 contract
// (foundation/architecture_v2.cue #BootstrapLevelSourceV2). The level
// constants (BootstrapLevelClean, BootstrapLevelIdentity, BootstrapLevelTailored)
// live in workload_bootstrap_level.go.
const (
	BootstrapLevelSourceUnifierProposal = "unifier_proposal"
	BootstrapLevelSourceSystemDefault   = "system_default"
)

// MaterializeBootstrapLevel writes the creating person's setup-depth proposal
// into a new stack's install intent before the spec is validated and
// persisted. It is called only for a new deployment: a later profile edit
// never reaches an existing stack, whose persisted install values stay its
// authority. A bare install runs no application setup, so the level is
// clamped to clean whatever was proposed. It returns the effective level.
func MaterializeBootstrapLevel(spec map[string]any, level, source string) (string, error) {
	if spec == nil {
		return "", fmt.Errorf("specv2: no spec to materialize install.bootstrapLevel into")
	}
	switch level {
	case BootstrapLevelClean, BootstrapLevelIdentity, BootstrapLevelTailored:
	default:
		return "", fmt.Errorf("specv2: install.bootstrapLevel %q is not clean, identity or tailored", level)
	}
	switch source {
	case BootstrapLevelSourceUnifierProposal, BootstrapLevelSourceSystemDefault:
	default:
		return "", fmt.Errorf("specv2: install.bootstrapLevelSource %q is not a creation provenance", source)
	}
	install, ok := spec["install"].(map[string]any)
	if !ok {
		if spec["install"] != nil {
			return "", fmt.Errorf("specv2: install is not an object")
		}
		install = map[string]any{}
		spec["install"] = install
	}
	if mode, _ := install["mode"].(string); strings.TrimSpace(mode) == "bare" {
		level = BootstrapLevelClean
	}
	install["bootstrapLevel"] = level
	install["bootstrapLevelSource"] = source
	return level, nil
}
