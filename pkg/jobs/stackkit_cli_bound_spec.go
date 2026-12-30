package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/pkg/specv2"
)

// validatedSpecHashPattern reads the normalized hash of the document that
// "stackkit validate" accepted.
var validatedSpecHashPattern = regexp.MustCompile(`\(spec (sha256:[a-f0-9]{64})\)`)

func currentBoundSpecHashLocked(ctx context.Context, binary, boundSpecPath string) (string, error) {
	raw, info, err := readRegularBoundSpec(boundSpecPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp("", "homelab-bound-spec-")
	if err != nil {
		return "", fmt.Errorf("create scratch workspace to validate the earlier bound StackSpec: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	const snapshotName = "earlier.json"
	if err := os.WriteFile(filepath.Join(tmpDir, snapshotName), raw, 0o600); err != nil {
		return "", fmt.Errorf("stage the earlier bound StackSpec for validation: %w", err)
	}
	command := exec.CommandContext(ctx, binary, "--no-log", "--chdir", tmpDir, "--spec", snapshotName, "validate") // #nosec G204 -- binary and fixed command contract come from the pinned release.
	command.Dir = tmpDir
	command.Env = firstPartyStackKitProcessEnv()
	output, err := command.CombinedOutput()
	if err != nil {
		if ctx.Err() == nil && canClearRetiredBoundSpec(ctx, binary, tmpDir, raw, output) {
			if rmErr := removeUnchangedBoundSpec(boundSpecPath, info, raw); rmErr != nil {
				return "", rmErr
			}
			return "", nil
		}
		return "", fmt.Errorf("StackKits CLI cannot validate the earlier bound StackSpec: %w: %s", err, tailText(string(output), 4000))
	}
	match := validatedSpecHashPattern.FindSubmatch(output)
	if match == nil {
		return "", errors.New("StackKits CLI names no spec hash for the earlier bound StackSpec")
	}
	return string(match[1]), nil
}

const maxBoundSpecInspectBytes = 1 << 20

var boundSpecPathLocks sync.Map

func lockBoundSpecWorkspace(workDir string) (func(), error) {
	key := filepath.Clean(workDir)
	actual, _ := boundSpecPathLocks.LoadOrStore(key, &sync.Mutex{})
	mu := actual.(*sync.Mutex)
	mu.Lock()
	releaseFile, err := acquireBoundSpecFileLock(key)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	return func() {
		releaseFile()
		mu.Unlock()
	}, nil
}

func readRegularBoundSpec(boundSpecPath string) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(boundSpecPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("inspect the earlier bound StackSpec: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.New("the earlier bound StackSpec is not a regular file")
	}
	if info.Size() > maxBoundSpecInspectBytes {
		return nil, nil, errors.New("the earlier bound StackSpec exceeds the maximum readable size")
	}
	raw, err := os.ReadFile(boundSpecPath) // #nosec G304 -- boundSpecPath is Homelab's own working copy inside workDir, verified as a regular file immediately above.
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("read the earlier bound StackSpec: %w", err)
	}
	if len(raw) > maxBoundSpecInspectBytes {
		return nil, nil, errors.New("the earlier bound StackSpec exceeds the maximum readable size")
	}
	return raw, info, nil
}

func removeUnchangedBoundSpec(boundSpecPath string, expectedInfo os.FileInfo, expectedRaw []byte) error {
	currentRaw, currentInfo, err := readRegularBoundSpec(boundSpecPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("recheck retired earlier bound StackSpec before removal: %w", err)
	}
	if !os.SameFile(expectedInfo, currentInfo) || !bytes.Equal(expectedRaw, currentRaw) {
		return errors.New("the earlier bound StackSpec changed during validation")
	}
	if rmErr := os.Remove(boundSpecPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("remove retired earlier bound StackSpec: %w", rmErr)
	}
	return nil
}

// canClearRetiredBoundSpec returns true only when there is direct CLI evidence
// that the exact earlier bound working copy bytes that failed validation failed
// solely because of retired settings (privileged-route policies without
// ownerRemoteOptIn, retired access.*.lanStepDown, or pre-cutover
// install.bootstrapLevel / install.platform.setupPolicy.applicationDefault)
// with no unrelated defect.
func canClearRetiredBoundSpec(ctx context.Context, binary, tmpDir string, raw, validateOutput []byte) bool {
	if len(raw) == 0 || len(raw) > maxBoundSpecInspectBytes {
		return false
	}
	var earlier map[string]any
	if err := json.Unmarshal(raw, &earlier); err != nil || len(earlier) == 0 {
		return false
	}
	text := string(validateOutput)
	// StackKits emits privileged_route_owner_decision_required only after
	// confirming that stripping retired settings and adding ownerRemoteOptIn
	// leaves a CUE-valid StackSpec with no other validation defects.
	if strings.Contains(text, "privileged_route_owner_decision_required") && len(specv2.LegacyPrivilegedPolicies(earlier)) > 0 {
		return true
	}
	strippedLANStepDown := stripRetiredLANStepDown(earlier)
	needsBootstrapLevel := specv2.NeedsBootstrapLevelMigration(earlier)
	if !strippedLANStepDown && !needsBootstrapLevel {
		return false
	}
	if !mentionsRetiredBoundSpecField(text, strippedLANStepDown, needsBootstrapLevel) {
		return false
	}
	return retiredBoundSpecValidatesOnceStripped(ctx, binary, tmpDir, earlier, needsBootstrapLevel)
}

func stripRetiredLANStepDown(spec map[string]any) bool {
	access, _ := spec["access"].(map[string]any)
	removed := false
	for _, rawPolicy := range access {
		if policy, _ := rawPolicy.(map[string]any); policy != nil {
			if _, stored := policy["lanStepDown"]; stored {
				delete(policy, "lanStepDown")
				removed = true
			}
		}
	}
	return removed
}

func mentionsRetiredBoundSpecField(output string, hasLANStepDown, needsBootstrapLevel bool) bool {
	if hasLANStepDown && strings.Contains(output, "lanStepDown") {
		return true
	}
	if needsBootstrapLevel && (strings.Contains(output, "applicationDefault") || strings.Contains(output, "bootstrapLevel")) {
		return true
	}
	return false
}

func retiredBoundSpecValidatesOnceStripped(ctx context.Context, binary, tmpDir string, stripped map[string]any, needsBootstrapLevel bool) bool {
	const sourceName, resultName, migratedName = "stripped.json", "bootstrap-level-result.json", "migrated.json"
	encoded, err := json.Marshal(stripped)
	if err != nil {
		return false
	}
	if err := os.WriteFile(filepath.Join(tmpDir, sourceName), encoded, 0o600); err != nil {
		return false
	}
	validateName := sourceName
	if needsBootstrapLevel {
		migrateCmd := exec.CommandContext(ctx, binary,
			"--no-log", "--chdir", tmpDir,
			"migrate", sourceName,
			"--bootstrap-level",
			"--format", "json",
			"--output", resultName,
			"--spec-output", migratedName,
		) // #nosec G204 -- binary and fixed command contract come from the pinned release.
		migrateCmd.Dir = tmpDir
		migrateCmd.Env = firstPartyStackKitProcessEnv()
		if _, err := migrateCmd.CombinedOutput(); err != nil {
			return false
		}
		validateName = migratedName
	}
	validateCmd := exec.CommandContext(ctx, binary, "--no-log", "--chdir", tmpDir, "--spec", validateName, "validate") // #nosec G204 -- binary and fixed command contract come from the pinned release.
	validateCmd.Dir = tmpDir
	validateCmd.Env = firstPartyStackKitProcessEnv()
	revalOutput, err := validateCmd.CombinedOutput()
	return err == nil && validatedSpecHashPattern.Match(revalOutput)
}
