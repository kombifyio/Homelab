package specv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	bootstrapLevelMigrationAPIVersion     = "stackkit.bootstrap-level-migration/v1"
	bootstrapLevelMigrationKind           = "StackSpecBootstrapLevelMigration"
	bootstrapLevelMigrationMigrated       = "migrated"
	bootstrapLevelMigrationAlreadyCurrent = "already-current"
)

// BootstrapLevelMigrator is the governed server-side v2-to-v2 cutover of a
// stored StackSpec to the required install.bootstrapLevel. Homelab never
// translates the retired install.platform.setupPolicy.applicationDefault
// itself: the pinned cutover CLI (`stackkit migrate --bootstrap-level`) does,
// and Homelab reads its result back and validates it once more through the
// same CLI. It never runs on a node and never down-projects a level.
type BootstrapLevelMigrator interface {
	MigrateBootstrapLevel(ctx context.Context, stored map[string]any) (*BootstrapLevelMigrationResult, error)
}

// BootstrapLevelMigrationResult is the validated outcome for one stored spec.
type BootstrapLevelMigrationResult struct {
	// Status is "migrated" or "already-current".
	Status                     string
	BootstrapLevel             string
	BootstrapLevelSource       string
	PreviousApplicationDefault string
	CanonicalSpec              map[string]any
}

// Migrated reports whether the stored spec changed and must be persisted.
func (r *BootstrapLevelMigrationResult) Migrated() bool {
	return r != nil && r.Status == bootstrapLevelMigrationMigrated
}

type bootstrapLevelMigrationEnvelope struct {
	APIVersion                 string          `json:"apiVersion"`
	Kind                       string          `json:"kind"`
	Status                     string          `json:"status"`
	Source                     json.RawMessage `json:"source"`
	InstallMode                string          `json:"installMode"`
	PreviousApplicationDefault string          `json:"previousApplicationDefault,omitempty"`
	BootstrapLevel             string          `json:"bootstrapLevel"`
	BootstrapLevelSource       string          `json:"bootstrapLevelSource"`
	CanonicalStackSpec         map[string]any  `json:"canonicalStackSpec"`
	CanonicalStackSpecSHA256   string          `json:"canonicalStackSpecSHA256"`
	InPlace                    bool            `json:"inPlace"`
	Backup                     string          `json:"backup,omitempty"`
	NextSteps                  []string        `json:"nextSteps"`
}

// MigrateBootstrapLevel invokes the exact admitted cutover CLI on a private
// copy of the stored spec. The CLI writes its decision and the canonical spec
// to two governed outputs; both must agree and the spec must pass the same
// CLI's validation before Homelab may persist it.
func (v *CLIValidator) MigrateBootstrapLevel(ctx context.Context, stored map[string]any) (*BootstrapLevelMigrationResult, error) {
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return nil, fmt.Errorf("specv2: StackKits bootstrap-level migration authority is not configured")
	}
	apiVersion, _ := stored["apiVersion"].(string)
	if !isAdmittedV2SpecAPIVersion(apiVersion) {
		return nil, fmt.Errorf("specv2: bootstrap-level migration accepts a stored %s or %s spec only", NativeSpecAPIVersion, SpecAPIVersion)
	}
	workDir, err := os.MkdirTemp("", "specv2-bootstrap-level-")
	if err != nil {
		return nil, fmt.Errorf("specv2: create bootstrap-level migration workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	const sourceName, resultName, specName = "stored-stack-spec.json", "bootstrap-level-result.json", "migrated-stack-spec-v2.json"
	if err := writeMigrationDocument(filepath.Join(workDir, sourceName), stored); err != nil {
		return nil, fmt.Errorf("specv2: write stored spec for bootstrap-level migration: %w", err)
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, commandErr := v.runCLI(runCtx, []string{
		"--no-log", "--chdir", workDir,
		"migrate", sourceName,
		"--bootstrap-level",
		"--format", "json",
		"--output", resultName,
		"--spec-output", specName,
	}, workDir)
	if runCtx.Err() != nil {
		return nil, fmt.Errorf("specv2: StackKits bootstrap-level migration timed out after %s: %w", timeout, runCtx.Err())
	}
	if commandErr != nil {
		return nil, fmt.Errorf("specv2: StackKits bootstrap-level migration failed: %w: %s", commandErr, tailText(output, validateOutputTail))
	}
	resultData, err := readBoundedMigrationFile(filepath.Join(workDir, resultName))
	if err != nil {
		return nil, fmt.Errorf("specv2: read StackKits bootstrap-level migration decision: %w", err)
	}
	var envelope bootstrapLevelMigrationEnvelope
	decoder := json.NewDecoder(bytes.NewReader(resultData))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("specv2: decode StackKits bootstrap-level migration decision: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return nil, fmt.Errorf("specv2: decode StackKits bootstrap-level migration decision: %w", err)
	}
	if envelope.APIVersion != bootstrapLevelMigrationAPIVersion || envelope.Kind != bootstrapLevelMigrationKind {
		return nil, fmt.Errorf("specv2: unsupported StackKits bootstrap-level migration contract")
	}
	if envelope.Status != bootstrapLevelMigrationMigrated && envelope.Status != bootstrapLevelMigrationAlreadyCurrent {
		return nil, fmt.Errorf("specv2: unsupported StackKits bootstrap-level migration status %q", envelope.Status)
	}
	if envelope.InPlace || envelope.Backup != "" {
		return nil, fmt.Errorf("specv2: StackKits bootstrap-level migration must not rewrite its input in place")
	}
	specData, err := readBoundedMigrationFile(filepath.Join(workDir, specName))
	if err != nil {
		return nil, fmt.Errorf("specv2: read migrated StackSpec v2: %w", err)
	}
	canonical, err := decodeMigrationSpec(specData)
	if err != nil {
		return nil, fmt.Errorf("specv2: decode migrated StackSpec v2: %w", err)
	}
	envelopeJSON, _ := json.Marshal(envelope.CanonicalStackSpec)
	canonicalJSON, _ := json.Marshal(canonical)
	if !bytes.Equal(envelopeJSON, canonicalJSON) {
		return nil, fmt.Errorf("specv2: StackKits bootstrap-level migration outputs disagree on the canonical spec")
	}
	if err := requireMigratedBootstrapLevel(canonical, envelope, apiVersion); err != nil {
		return nil, err
	}
	if err := v.ValidateSpec(runCtx, canonical); err != nil {
		return nil, fmt.Errorf("specv2: validate migrated StackSpec v2: %w", err)
	}
	return &BootstrapLevelMigrationResult{
		Status:                     envelope.Status,
		BootstrapLevel:             envelope.BootstrapLevel,
		BootstrapLevelSource:       envelope.BootstrapLevelSource,
		PreviousApplicationDefault: envelope.PreviousApplicationDefault,
		CanonicalSpec:              canonical,
	}, nil
}

func isAdmittedV2SpecAPIVersion(apiVersion string) bool {
	return apiVersion == SpecAPIVersion || apiVersion == NativeSpecAPIVersion
}

// NeedsBootstrapLevelMigration reports whether stored is an admitted v2
// StackSpec that still lacks required install.bootstrapLevel or carries the
// retired install.platform.setupPolicy.applicationDefault field.
func NeedsBootstrapLevelMigration(stored map[string]any) bool {
	if len(stored) == 0 {
		return false
	}
	apiVersion, _ := stored["apiVersion"].(string)
	if !isAdmittedV2SpecAPIVersion(apiVersion) {
		return false
	}
	install, _ := stored["install"].(map[string]any)
	level, _ := install["bootstrapLevel"].(string)
	if strings.TrimSpace(level) == "" {
		return true
	}
	if platform, ok := install["platform"].(map[string]any); ok {
		if setupPolicy, ok := platform["setupPolicy"].(map[string]any); ok {
			if _, retired := setupPolicy["applicationDefault"]; retired {
				return true
			}
		}
	}
	return false
}

// requireMigratedBootstrapLevel checks the canonical spec preserves the
// admitted v2 apiVersion, carries exactly the level the decision reports, and
// drops the retired field so a defective or substituted CLI cannot hand Homelab
// an unmigrated, downgraded, or promoted spec.
func requireMigratedBootstrapLevel(canonical map[string]any, envelope bootstrapLevelMigrationEnvelope, expectedAPIVersion string) error {
	if apiVersion, _ := canonical["apiVersion"].(string); apiVersion != expectedAPIVersion || !isAdmittedV2SpecAPIVersion(apiVersion) {
		return fmt.Errorf("specv2: StackKits bootstrap-level migration escaped the %s contract", expectedAPIVersion)
	}
	install, _ := canonical["install"].(map[string]any)
	level, _ := install["bootstrapLevel"].(string)
	source, _ := install["bootstrapLevelSource"].(string)
	switch level {
	case "clean", "identity", "tailored":
	default:
		return fmt.Errorf("specv2: migrated spec carries no valid install.bootstrapLevel")
	}
	if level != envelope.BootstrapLevel || (source != "" && source != envelope.BootstrapLevelSource) {
		return fmt.Errorf("specv2: StackKits bootstrap-level migration decision disagrees with its canonical spec")
	}
	if envelope.Status == bootstrapLevelMigrationMigrated && source != "upgrade_migrated" {
		return fmt.Errorf("specv2: a migrated spec must record bootstrapLevelSource upgrade_migrated")
	}
	if mode, _ := install["mode"].(string); mode == "bare" && level != "clean" {
		return fmt.Errorf("specv2: a bare install must migrate to bootstrap level clean")
	}
	if platform, _ := install["platform"].(map[string]any); platform != nil {
		if setupPolicy, _ := platform["setupPolicy"].(map[string]any); setupPolicy != nil {
			if _, retained := setupPolicy["applicationDefault"]; retained {
				return fmt.Errorf("specv2: migrated spec still carries the retired install.platform.setupPolicy.applicationDefault")
			}
		}
	}
	return nil
}

var _ BootstrapLevelMigrator = (*CLIValidator)(nil)
