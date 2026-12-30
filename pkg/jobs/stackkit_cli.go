package jobs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

const (
	stackKitCLIEnv           = "HOMELAB_STACKKIT_CLI"
	defaultStackKitCLIBinary = "stackkit"
)

type StackKitCLIGenerator struct {
	Binary       string
	StackKitsDir string
	Timeout      time.Duration
	release      *stackkitrelease.Release
}

// NewBundledStackKitCLIGenerator uses the Windows client's bundled CLI and
// catalog. It executes the same canonical v2 projection as a pinned controller
// release.
func NewBundledStackKitCLIGenerator(stackKitsDir string) *StackKitCLIGenerator {
	return &StackKitCLIGenerator{
		Binary:       firstNonEmpty(os.Getenv(stackKitCLIEnv), defaultStackKitCLIBinary),
		StackKitsDir: stackKitsDir,
		Timeout:      runtimeActionHTTPTimeout,
	}
}

// NewPinnedStackKitCLIGenerator creates the artifact generator from an exact
// published release admitted by stackkitrelease.Cache. No StackKits source
// checkout is read or linked into the command workspace.
func NewPinnedStackKitCLIGenerator(release stackkitrelease.Release) *StackKitCLIGenerator {
	return &StackKitCLIGenerator{
		Binary:  release.BinaryPath(),
		Timeout: runtimeActionHTTPTimeout,
		release: &release,
	}
}

func (g *StackKitCLIGenerator) GenerateStackKitArtifacts(ctx context.Context, req StackKitArtifactGenerateRequest) (*StackKitArtifactGenerateResult, error) {
	if g == nil {
		return nil, fmt.Errorf("StackKits CLI generator is not configured")
	}
	workDir, err := cleanRequiredDir(req.WorkDir, "StackKits CLI work directory")
	if err != nil {
		return nil, err
	}
	outputDir, err := cleanRequiredDir(req.OutputDir, "StackKits CLI output directory")
	if err != nil {
		return nil, err
	}
	stackSpecPath := filepath.Clean(strings.TrimSpace(req.StackSpecPath))
	if stackSpecPath == "" {
		return nil, fmt.Errorf("StackKits CLI generation requires stack-spec.yaml")
	}
	if !isPathWithinDir(stackSpecPath, workDir) {
		return nil, fmt.Errorf("stack spec path %q must be inside work directory %q", stackSpecPath, workDir)
	}
	outputRel, err := filepath.Rel(workDir, outputDir)
	if err != nil || outputRel == "." || strings.HasPrefix(outputRel, "..") || filepath.IsAbs(outputRel) {
		return nil, fmt.Errorf("output directory %q must be inside work directory %q", outputDir, workDir)
	}

	stackKit := firstNonEmpty(strings.TrimSpace(req.StackKit), DefaultBasementKitRef)
	if g.release == nil {
		stackKitsDir, err := cleanRequiredDir(g.StackKitsDir, "StackKits source directory")
		if err != nil {
			return nil, err
		}
		if err := ensureStackKitCLIWorkspace(workDir, stackKitsDir, stackKit); err != nil {
			return nil, err
		}
	}

	// validate, address plan/bind and generate each evaluate the CUE catalog;
	// the slot covers the whole sequence and the wait does not consume the
	// CLI timeout below.
	waited := false
	release, err := acquireStackKitCLI(ctx, func() {
		waited = true
		if req.Progress != nil {
			req.Progress("Waiting for another rollout to finish generating StackKits artifacts...")
		}
	})
	if err != nil {
		return nil, fmt.Errorf("wait for StackKits CLI generation slot: %w", err)
	}
	defer release()
	if waited && req.Progress != nil {
		req.Progress("Generating StackKits rollout artifacts...")
	}

	timeout := g.Timeout
	if timeout <= 0 || timeout > runtimeActionHTTPTimeout {
		timeout = runtimeActionHTTPTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The pinned CLI executes canonical v2 only. A legacy handoff is projected
	// onto the document StackKits authored, beside it rather than over it, so
	// every mechanism that owns stack-spec.yaml keeps working.
	canonical, err := canonicalStackSpecFor(stackSpecPath, stackKit, req.StackName)
	if err != nil {
		return nil, err
	}
	executedSpecPath := canonical.Path
	// The destination belongs to the resolved plan, not to the caller:
	// generating into Homelab's own tofu/ directory is refused outright
	// with "architecture v2 --output must resolve to governed ResolvedPlan
	// outputRoot deploy". The result reports the directory back so the
	// rollout reads its artifacts from where they were actually written.
	outputDir = filepath.Join(workDir, canonical.OutputRoot)
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		return nil, fmt.Errorf("create governed StackKits output directory: %w", err)
	}

	commonArgs := []string{
		"--no-log",
		"--chdir", workDir,
		"--spec", filepath.Base(executedSpecPath),
	}
	binary := firstNonEmpty(strings.TrimSpace(g.Binary), defaultStackKitCLIBinary)
	executedSpecPath, commonArgs, managedAddress, err := prepareCanonicalStackKitCLI(
		runCtx, binary, workDir, executedSpecPath, commonArgs, timeout, req, canonical.AdditionalDomains, canonical.RemovedAdditionalDomains,
	)
	if err != nil {
		return nil, err
	}

	generateArgs := append(append([]string(nil), commonArgs...),
		"generate",
		"--output", filepath.ToSlash(canonical.OutputRoot),
	)
	// Controller-side generation runs outside a node workspace (no local
	// owner custody). For multi-node kits, StackKits requires an explicit
	// local site/node binding for its inventory probe; bind the kit's
	// primary (authority) node so the controller can resolve the plan.
	if nodes, nodesErr := localExecutionNodes(stackKit); nodesErr == nil && len(nodes) > 1 {
		generateArgs = append(generateArgs,
			"--local-site", nodes[0].SiteRef,
			"--local-node", nodes[0].NodeRef,
		)
	}
	cmd := exec.CommandContext(runCtx, binary, generateArgs...) // #nosec G204 -- binary is admitted from the pinned release; args are fixed.
	cmd.Dir = workDir
	cmd.Env = firstPartyStackKitProcessEnv()
	output, err := cmd.CombinedOutput()
	if err != nil {
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("StackKits CLI generate timed out after %s: %w", timeout, runCtx.Err())
		}
		return nil, fmt.Errorf("StackKits CLI generate failed: %w: %s", err, tailText(string(output), 4000))
	}

	metadata, resolvedPlanPath, metadataErr := g.stackKitCLIMetadata(
		executedSpecPath, outputDir, stackKit, managedAddress, canonical.Derived,
	)
	if metadataErr != nil {
		return nil, metadataErr
	}
	return &StackKitArtifactGenerateResult{
		StackSpecPath:    executedSpecPath,
		OutputDir:        outputDir,
		ResolvedPlanPath: resolvedPlanPath,
		Metadata:         metadata,
	}, nil
}

func tailText(value string, max int) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) <= max {
		return trimmed
	}
	return trimmed[len(trimmed)-max:]
}
