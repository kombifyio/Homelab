package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/unifier"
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
		runCtx, binary, workDir, executedSpecPath, commonArgs, timeout, req, canonical.AdditionalDomains,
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

func (g *StackKitCLIGenerator) stackKitCLIMetadata(
	executedSpecPath string,
	outputDir string,
	stackKit string,
	managedAddress managedAddressBinding,
	derivedCanonicalSpec bool,
) (map[string]string, string, error) {
	metadata := map[string]string{
		"artifact_generator": "stackkit-cli",
		"stackkit":           stackKit,
	}
	if strings.HasSuffix(executedSpecPath, "stack-spec.address-bound.v2.json") {
		metadata[metadataKeyAddressMode] = addressModeKombifyMe
		metadata[metadataKeyRequestedAddressMode] = addressModeKombifyMe
		metadata[metadataKeyKombifyMeAddressStatus] = "registered"
		if managedAddress.Zone != "" {
			// The bound spec already names the zone as its domain, so the node
			// initializes it like an own domain and runs no prefix bind.
			metadata[metadataKeyKombifyMeAddressPrefix] = ""
			metadata[metadataKeyKombifyMeAddressLayout] = managedAddressLayoutZone
			metadata[metadataKeyKombifyMeAddressZone] = managedAddress.Zone
		} else {
			metadata[metadataKeyKombifyMeAddressPrefix] = managedAddress.Prefix
		}
		if host := managedAddress.Hosts[managedLoginGatewayServiceKey]; host != "" {
			metadata[metadataKeyKombifyMeLoginHost] = host
		}
		if host := managedAddress.Hosts[managedHubServiceKey]; host != "" {
			metadata[metadataKeyKombifyMeHubHost] = host
		}
		if len(managedAddress.Hosts) > 0 {
			routeHosts := make([]string, 0, len(managedAddress.Hosts))
			for _, host := range managedAddress.Hosts {
				routeHosts = append(routeHosts, host)
			}
			sort.Strings(routeHosts)
			metadata[metadataKeyKombifyMeRouteHosts] = strings.Join(routeHosts, ",")
		}
	}
	resolvedPlanPath := filepath.Join(outputDir, ".stackkit", "resolved-plan.json")
	resolvedPlanInfo, statErr := os.Lstat(resolvedPlanPath)
	if statErr != nil {
		return nil, "", fmt.Errorf("StackKits CLI did not persist its canonical ResolvedPlan: %w", statErr)
	}
	if !resolvedPlanInfo.Mode().IsRegular() ||
		resolvedPlanInfo.Mode()&os.ModeSymlink != 0 ||
		resolvedPlanInfo.Size() <= 0 ||
		resolvedPlanInfo.Size() > 32<<20 {
		return nil, "", fmt.Errorf("StackKits canonical ResolvedPlan must be a non-empty regular file")
	}
	resolvedKit, planHash, identityErr := readStackKitResolvedPlanIdentity(resolvedPlanPath)
	if identityErr != nil {
		return nil, "", identityErr
	}
	metadata["stackkit"] = resolvedKit
	metadata["resolved_plan_hash"] = planHash
	metadata["executed_stack_spec_path"] = executedSpecPath
	if g.release != nil {
		receipt := g.release.Receipt()
		metadata["validation_authority"] = "pinned-stackkit-cli"
		metadata["generation_authority"] = "pinned-stackkit-cli"
		metadata["release_version"] = receipt.Version
		metadata["release_archive_sha256"] = receipt.ArchiveSHA256
		metadata["release_receipt"] = g.release.ReceiptPath()
	} else {
		metadata["validation_authority"] = "bundled-stackkit-cli"
		metadata["generation_authority"] = "bundled-stackkit-cli"
	}
	if derivedCanonicalSpec {
		metadata["stack_spec_authority"] = "pinned-stackkit-init-template"
	}
	return metadata, resolvedPlanPath, nil
}

func prepareCanonicalStackKitCLI(
	runCtx context.Context,
	binary string,
	workDir string,
	executedSpecPath string,
	commonArgs []string,
	timeout time.Duration,
	req StackKitArtifactGenerateRequest,
	additionalDomains []string,
) (string, []string, managedAddressBinding, error) {
	var migrateErr error
	executedSpecPath, commonArgs, migrateErr = ensureExecutedStackSpecBootstrapLevel(
		runCtx, binary, workDir, executedSpecPath, commonArgs, timeout,
	)
	if migrateErr != nil {
		return "", nil, managedAddressBinding{}, migrateErr
	}

	validateArgs := append(append([]string(nil), commonArgs...), "validate")
	validate := exec.CommandContext(runCtx, binary, validateArgs...) // #nosec G204 -- binary is admitted from the pinned release; args are fixed.
	validate.Dir = workDir
	validate.Env = firstPartyStackKitProcessEnv()
	validateOutput, validateErr := validate.CombinedOutput()
	if validateErr != nil {
		if runCtx.Err() != nil {
			return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI validate timed out after %s: %w", timeout, runCtx.Err())
		}
		return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI validate failed: %w: %s", validateErr, tailText(string(validateOutput), 4000))
	}

	// Only public routes need a managed address. The pinned CLI refuses to
	// plan a StackSpec without any (and exits without a message), which made
	// every local-access rollout from the Windows client fail here.
	managed, managedErr := stackSpecNeedsManagedAddress(executedSpecPath)
	if managedErr != nil {
		return "", nil, managedAddressBinding{}, managedErr
	}
	if !managed {
		return executedSpecPath, commonArgs, managedAddressBinding{}, nil
	}

	addressPlanArgs := append(append([]string(nil), commonArgs...), "address", "plan")
	addressPlanCommand := exec.CommandContext(runCtx, binary, addressPlanArgs...) // #nosec G204 -- binary and fixed command contract come from the pinned release.
	addressPlanCommand.Dir = workDir
	addressPlanCommand.Env = firstPartyStackKitProcessEnv()
	addressPlanOutput, addressPlanErr := addressPlanCommand.CombinedOutput()
	if addressPlanErr != nil {
		return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI address plan failed: %w: %s", addressPlanErr, tailText(string(addressPlanOutput), 4000))
	}
	var addressPlan stackKitAddressPlan
	if err := json.Unmarshal(addressPlanOutput, &addressPlan); err != nil {
		return "", nil, managedAddressBinding{}, fmt.Errorf("decode StackKits address plan: %w", err)
	}
	zone := ""
	if addressPlan.Provider == "external" && strings.HasSuffix(addressPlan.Domain, "."+addressModeKombifyMeDomain) {
		zone = addressPlan.Domain
		var zoneErr error
		addressPlan, zoneErr = normalizeRegisteredZonePlan(addressPlan, zone)
		if zoneErr != nil {
			return "", nil, managedAddressBinding{}, zoneErr
		}
	}
	if addressPlan.Provider != addressModeKombifyMe {
		return executedSpecPath, commonArgs, managedAddressBinding{}, nil
	}
	address, identityErr := kombifyme.NewManagedAddress(req.TenantID, req.OwnerID, req.StackID)
	if identityErr != nil {
		return "", nil, managedAddressBinding{}, identityErr
	}
	if zone != "" {
		origin, err := managedAddressOrigin(req.RuntimeTarget)
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		if err := verifyExistingManagedAddress(runCtx, addressPlan, address, origin); err != nil {
			return "", nil, managedAddressBinding{}, err
		}
	}
	binding, bindErr := allocateManagedAddressPlan(runCtx, addressPlan, req.RuntimeTarget, address)
	if bindErr != nil {
		return "", nil, managedAddressBinding{}, bindErr
	}
	if zone != "" && (binding.Zone != zone || binding.Prefix != addressPlan.SubdomainPrefix) {
		return "", nil, managedAddressBinding{}, fmt.Errorf("recovery changed its installation address binding")
	}
	if zone != "" {
		// The released BindZone operation allocates a zone beneath the input
		// domain. This candidate already names that exact owned zone; binding
		// again would change PocketID's immutable origin to a nested zone.
		for _, service := range addressPlan.Services {
			if binding.Hosts[service.ServiceKey] != service.Host {
				return "", nil, managedAddressBinding{}, fmt.Errorf("registered service differs from its bound candidate host")
			}
		}
		raw, err := os.ReadFile(executedSpecPath) // #nosec G304 -- validated candidate is confined to the renderer workspace.
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		persister, err := unifier.NewSpecPersisterWithPath(workDir)
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		boundSpecPath, err := persister.SaveBoundStackSpecSnapshotBytes(raw)
		if err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		if err := applyAdditionalDomainsToSpecFile(boundSpecPath, additionalDomains); err != nil {
			return "", nil, managedAddressBinding{}, err
		}
		return boundSpecPath, []string{"--no-log", "--chdir", workDir, "--spec", filepath.Base(boundSpecPath)}, binding, nil
	}
	boundSpecPath := filepath.Join(workDir, "stack-spec.address-bound.v2.json")
	bindFlag := "--prefix"
	if binding.Zone != "" {
		bindFlag = "--zone"
	}
	bindArgs := append(append([]string(nil), commonArgs...), "address", "bind", bindFlag, binding.Prefix, "--output", filepath.Base(boundSpecPath))
	// An earlier rollout left its own bound document here. The setup may have
	// changed since, and StackKits replaces a document only by its current hash.
	boundHash, hashErr := currentBoundSpecHash(runCtx, binary, workDir, boundSpecPath)
	if hashErr != nil {
		return "", nil, managedAddressBinding{}, hashErr
	}
	if boundHash != "" {
		bindArgs = append(bindArgs, "--expected-spec-hash", boundHash)
	}
	bindCommand := exec.CommandContext(runCtx, binary, bindArgs...) // #nosec G204 -- binary and fixed command contract come from the pinned release.
	bindCommand.Dir = workDir
	bindCommand.Env = firstPartyStackKitProcessEnv()
	bindOutput, bindErr := bindCommand.CombinedOutput()
	if bindErr != nil {
		return "", nil, managedAddressBinding{}, fmt.Errorf("StackKits CLI address bind failed: %w: %s", bindErr, tailText(string(bindOutput), 4000))
	}
	// Apply additional custom domains after address bind so every route's
	// primary address equals its newly bound <service>.<zone>.kombify.me host
	// even on pinned StackKits releases that predate BindZone address sync.
	if err := applyAdditionalDomainsToSpecFile(boundSpecPath, additionalDomains); err != nil {
		return "", nil, managedAddressBinding{}, err
	}
	return boundSpecPath, []string{"--no-log", "--chdir", workDir, "--spec", filepath.Base(boundSpecPath)}, binding, nil
}

// validatedSpecHashPattern reads the normalized hash of the document that
// "stackkit validate" accepted.
var validatedSpecHashPattern = regexp.MustCompile(`\(spec (sha256:[a-f0-9]{64})\)`)

// currentBoundSpecHash is the normalized hash of the bound document an earlier
// rollout left in the renderer workspace, or "" when there is none. Homelab
// alone writes that working copy. StackKits compares the hash again when it
// replaces the file, so a document that changes in between is still refused.
func currentBoundSpecHash(ctx context.Context, binary, workDir, boundSpecPath string) (string, error) {
	info, err := os.Lstat(boundSpecPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect the earlier bound StackSpec: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("the earlier bound StackSpec is not a regular file")
	}
	command := exec.CommandContext(ctx, binary, "--no-log", "--chdir", workDir, "--spec", filepath.Base(boundSpecPath), "validate") // #nosec G204 -- binary and fixed command contract come from the pinned release.
	command.Dir = workDir
	command.Env = firstPartyStackKitProcessEnv()
	output, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("StackKits CLI cannot validate the earlier bound StackSpec: %w: %s", err, tailText(string(output), 4000))
	}
	match := validatedSpecHashPattern.FindSubmatch(output)
	if match == nil {
		return "", errors.New("StackKits CLI names no spec hash for the earlier bound StackSpec")
	}
	return string(match[1]), nil
}

func applyAdditionalDomainsToSpecFile(specPath string, additionalDomains []string) error {
	if len(additionalDomains) == 0 {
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
	stackrouting.ApplyAdditionalDomainsToCanonicalV2(document, additionalDomains)
	encoded, err := json.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode bound StackSpec with additional domains: %w", err)
	}
	if err := os.WriteFile(specPath, encoded, 0o600); err != nil {
		return fmt.Errorf("write bound StackSpec with additional domains: %w", err)
	}
	return nil
}

// ensureExecutedStackSpecBootstrapLevel runs the governed pinned-CLI cutover
// (`stackkit migrate --bootstrap-level`) when an already-persisted pre-cutover
// v2 StackSpec still carries the retired install.platform.setupPolicy.applicationDefault
// field or lacks install.bootstrapLevel (platform-ited6a / KOMBIFY-HOMELAB-D).
// Current specs return untouched with zero subprocesses.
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
	if !needsBootstrap && !needsAdminConsole {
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

// stackSpecNeedsManagedAddress reports whether the canonical StackSpec
// publishes a route, the precondition of `stackkit address plan`, that no home
// registers itself.
func stackSpecNeedsManagedAddress(path string) (bool, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the executed spec lives in the job's validated work directory.
	if err != nil {
		return false, fmt.Errorf("read canonical StackSpec: %w", err)
	}
	document, err := decodeStackSpecDocument(data)
	if err != nil {
		return false, err
	}
	kit := stringFromInterface(mapFromInterface(document["kit"])["slug"])
	domain := stringFromInterface(mapFromInterface(mapFromInterface(document["network"])["domain"])["base"])
	if homeRegistersItsNames(kit, domain) {
		return false, nil
	}
	for _, raw := range mapFromInterface(document["routes"]) {
		if strings.TrimSpace(stringFromInterface(mapFromInterface(raw)["exposure"])) == "public" {
			return true, nil
		}
	}
	return false, nil
}

// homeRegistersItsNames reports a Modern Homelab at a kombify.me address of its
// own. Its home holds the registration of that address and gives the names of
// the applications on the Cloud server that server's address when it applies,
// so Homelab registers none of them with its platform identity.
func homeRegistersItsNames(kit, domain string) bool {
	return NormalizeStackKitRef(kit) == specv2.KitSlugModern && specv2.IsInstallZone(domain)
}

func readStackKitResolvedPlanIdentity(path string) (string, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("read StackKits canonical ResolvedPlan: %w", err)
	}
	var identity struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		PlanHash   string `json:"planHash"`
		Kit        struct {
			Slug string `json:"slug"`
		} `json:"kit"`
	}
	if err := json.Unmarshal(data, &identity); err != nil {
		return "", "", fmt.Errorf("decode StackKits canonical ResolvedPlan identity: %w", err)
	}
	if identity.APIVersion != "stackkit.resolved-plan/v1" ||
		identity.Kind != "ResolvedPlan" ||
		strings.TrimSpace(identity.Kit.Slug) == "" ||
		!isSHA256Digest(identity.PlanHash) {
		return "", "", fmt.Errorf("StackKits canonical ResolvedPlan identity is incomplete")
	}
	return strings.TrimSpace(identity.Kit.Slug), identity.PlanHash, nil
}

func isSHA256Digest(value string) bool {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	for _, char := range value[len("sha256:"):] {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func cleanRequiredDir(path, label string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("%s is required", label)
	}
	cleaned, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	return cleaned, nil
}

// stackKitSharedSchemaDirs names the shared CUE schema package in preference
// order. StackKits renamed it from `base` to `foundation` (StackKits 300b5e6b);
// the Windows client's bundled catalog ships only `foundation`, while older
// source checkouts still carry `base`.
var stackKitSharedSchemaDirs = []string{"foundation", "base"}

func ensureStackKitCLIWorkspace(workDir, stackKitsDir, stackKit string) error {
	required := []string{stackKit, "modules"}
	shared := ""
	for _, name := range stackKitSharedSchemaDirs {
		if _, err := os.Stat(filepath.Join(stackKitsDir, name)); err == nil {
			shared = name
			break
		}
	}
	if shared == "" {
		return fmt.Errorf("StackKits workspace source %s missing: no shared schema package (%s)",
			stackKitsDir, strings.Join(stackKitSharedSchemaDirs, " or "))
	}
	required = append(required, shared)
	for _, name := range append(required, "cue.mod", "addons") {
		target := filepath.Join(stackKitsDir, name)
		if _, err := os.Stat(target); err != nil {
			if slices.Contains(required, name) {
				return fmt.Errorf("StackKits workspace source %s missing: %w", target, err)
			}
			continue
		}
		if err := ensureWorkspaceSymlink(workDir, name, target); err != nil {
			return err
		}
	}
	return nil
}

func ensureWorkspaceSymlink(workDir, name, target string) error {
	link := filepath.Join(workDir, name)
	if existing, err := os.Lstat(link); err == nil {
		if existing.Mode()&os.ModeSymlink == 0 {
			return nil
		}
		current, readErr := os.Readlink(link)
		if readErr == nil && filepath.Clean(current) == filepath.Clean(target) {
			return nil
		}
		if removeErr := os.Remove(link); removeErr != nil {
			return fmt.Errorf("replace StackKits workspace link %s: %w", link, removeErr)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect StackKits workspace link %s: %w", link, err)
	}
	if err := os.Symlink(target, link); err != nil {
		copyErr := copyStackKitWorkspaceEntry(target, link)
		if copyErr == nil {
			return nil
		}
		return fmt.Errorf("create StackKits workspace link %s -> %s: %w; copy fallback failed: %v", link, target, err, copyErr)
	}
	return nil
}

func copyStackKitWorkspaceEntry(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return copyStackKitWorkspaceDir(src, dst, src, dst)
	}
	return copyStackKitWorkspaceFile(src, dst, filepath.Dir(src), filepath.Dir(dst), info.Mode())
}

func copyStackKitWorkspaceDir(src, dst, srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := copyStackKitWorkspaceDir(srcPath, dstPath, srcRoot, dstRoot); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			// Symlinks and other irregular entries could escape the
			// workspace roots when followed; the copy fallback only
			// materializes regular files.
			continue
		}
		if err := copyStackKitWorkspaceFile(srcPath, dstPath, srcRoot, dstRoot, info.Mode()); err != nil {
			return err
		}
	}
	return nil
}

func copyStackKitWorkspaceFile(src, dst, srcRoot, dstRoot string, mode os.FileMode) error {
	if !isPathWithinDir(src, srcRoot) || !isPathWithinDir(dst, dstRoot) {
		return fmt.Errorf("stackkits workspace copy escapes its root: %s -> %s", src, dst)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	dstRel, err := filepath.Rel(dstRoot, dst)
	if err != nil {
		return err
	}
	dstFS, err := os.OpenRoot(dstRoot)
	if err != nil {
		return err
	}
	defer dstFS.Close()
	out, err := dstFS.OpenFile(dstRel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	_, writeErr := out.Write(data)
	closeErr := out.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func isPathWithinDir(path, dir string) bool {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (!filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func tailText(value string, max int) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) <= max {
		return trimmed
	}
	return trimmed[len(trimmed)-max:]
}
