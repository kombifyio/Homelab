package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

func reconcileAdditionalDomainsInSpecFile(specPath string, additionalDomains, removedAdditionalDomains []string) error {
	if len(additionalDomains) == 0 && len(removedAdditionalDomains) == 0 {
		return nil
	}
	raw, err := os.ReadFile(specPath) // #nosec G304 -- specPath is created inside the job's validated work directory.
	if err != nil {
		return fmt.Errorf("read bound StackSpec for additional domains: %w", err)
	}
	document, err := decodeStackSpecDocument(raw)
	if err != nil {
		return fmt.Errorf("decode bound StackSpec for additional domains: %w", err)
	}
	stackrouting.ReconcileAdditionalDomainsInCanonicalV2(document, additionalDomains, removedAdditionalDomains)
	encoded, err := json.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode bound StackSpec with additional domains: %w", err)
	}
	if err := os.WriteFile(specPath, encoded, 0o600); err != nil {
		return fmt.Errorf("write bound StackSpec with additional domains: %w", err)
	}
	return nil
}

const (
	retiredComposeGenerationTarget = "compose"
	defaultAppliedGenerationTarget = "opentofu"
)

// upgradeRetiredComposeGenerationTarget upgrades an older stored StackSpec
// that still carries the retired direct-Compose target (`generation.target:
// "compose"`, removed in StackKits ADR-0045 §6 P4) to `"opentofu"`, the
// applied default target of all current kits. All other targets (including
// `"opentofu"`, `"terramate"`, missing, or unknown values) are left untouched
// so invalid targets still fail closed in the pinned StackKits CLI.
func upgradeRetiredComposeGenerationTarget(spec map[string]any) bool {
	generation, ok := spec["generation"].(map[string]any)
	if !ok || generation == nil {
		return false
	}
	target, ok := generation["target"].(string)
	if !ok || strings.TrimSpace(target) != retiredComposeGenerationTarget {
		return false
	}
	generation["target"] = defaultAppliedGenerationTarget
	return true
}

// ensureExecutedStackSpecBootstrapLevel runs the governed pinned-CLI cutover
// (`stackkit migrate --bootstrap-level`) when an already-persisted pre-cutover
// v2 StackSpec still carries the retired install.platform.setupPolicy.applicationDefault
// field or lacks install.bootstrapLevel (platform-ited6a / KOMBIFY-HOMELAB-D),
// and upgrades the retired `generation.target: "compose"` to `"opentofu"` so
// controller-side `stackkit generate` admits settled older homelabs
// (platform-nmrmy6). Current specs return untouched with zero subprocesses.
func ensureExecutedStackSpecBootstrapLevel(
	runCtx context.Context,
	binary string,
	workDir string,
	executedSpecPath string,
	commonArgs []string,
	timeout time.Duration,
) (string, []string, error) {
	raw, err := os.ReadFile(executedSpecPath) // #nosec G304 -- executedSpecPath lives in the job's validated work directory.
	if err != nil {
		return "", nil, fmt.Errorf("read StackSpec before validation: %w", err)
	}
	spec, err := decodeStackSpecDocument(raw)
	if err != nil {
		return "", nil, fmt.Errorf("parse StackSpec before validation: %w", err)
	}
	needsBootstrap := specv2.NeedsBootstrapLevelMigration(spec)
	needsAdminConsole := specv2.NeedsAdminConsolePoliciesMigration(spec)
	upgradedCompose := upgradeRetiredComposeGenerationTarget(spec)
	if !needsBootstrap && !needsAdminConsole && !upgradedCompose {
		return executedSpecPath, commonArgs, nil
	}
	migrator := &specv2.CLIValidator{Binary: binary, Timeout: timeout}
	currentSpec := spec
	if needsBootstrap {
		result, err := migrator.MigrateBootstrapLevel(runCtx, currentSpec)
		if err != nil {
			return "", nil, fmt.Errorf("migrate pre-cutover StackSpec bootstrapLevel: %w", err)
		}
		currentSpec = result.CanonicalSpec
	}
	if specv2.NeedsAdminConsolePoliciesMigration(currentSpec) {
		result, err := migrator.MigrateAdminConsolePolicies(runCtx, currentSpec)
		if err != nil {
			return "", nil, fmt.Errorf("migrate pre-cutover StackSpec admin-console policies: %w", err)
		}
		currentSpec = result.CanonicalSpec
	}
	// Re-apply after CLI migrations in case a migrator preserved the legacy target.
	upgradeRetiredComposeGenerationTarget(currentSpec)
	migratedBytes, err := json.MarshalIndent(currentSpec, "", "  ")
	if err != nil {
		return "", nil, fmt.Errorf("marshal migrated StackSpec: %w", err)
	}
	migratedBytes = append(migratedBytes, '\n')
	migratedPath := filepath.Join(workDir, canonicalStackSpecFilename)
	if err := os.WriteFile(migratedPath, migratedBytes, 0o600); err != nil {
		return "", nil, fmt.Errorf("write migrated StackSpec: %w", err)
	}
	return migratedPath, []string{"--no-log", "--chdir", workDir, "--spec", filepath.Base(migratedPath)}, nil
}
