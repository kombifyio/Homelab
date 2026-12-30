package specv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"gopkg.in/yaml.v3"
)

const (
	// StackKitCLIEnv names the development-only CLI override; production
	// resolves the binary through the pinned-release admission instead.
	StackKitCLIEnv = "HOMELAB_STACKKIT_CLI"
	// CompatibilityManifestEnv points at the SHA-verified compatibility
	// manifest published beside the exact StackKits release artifact.
	CompatibilityManifestEnv = "HOMELAB_STACKKIT_COMPATIBILITY_MANIFEST"

	releasePinEnv   = "HOMELAB_STACKKIT_RELEASE_PIN"
	releaseCacheEnv = "HOMELAB_STACKKIT_RELEASE_CACHE"

	defaultValidateTimeout                   = 2 * time.Minute
	validateOutputTail                       = 4000
	wizardRuntimeAdapter                     = "standalone-compose"
	maxCompatibilityBytes                    = 1 << 20
	MaxCandidateSpecBytes                    = 256 << 10
	MaxCandidateInventoryBytes               = 256 << 10
	defaultMaxCandidateStdoutBytes           = 1 << 20
	defaultMaxCandidateStderrBytes           = 64 << 10
	defaultMaxConcurrentCandidateValidations = 2
	defaultCandidateQueueWait                = 5 * time.Second
	// Existing legacy seeds retain their compute-tier authoring contract.
	authoringComputeTier = "standard"
	// authoringOwnerEmail is the owner the image seeds are authored with
	// (Dockerfile spec templates); it never reaches a projected StackSpec.
	authoringOwnerEmail = "owner@smoke.stackkit.cc"
	// platformAddressBase is the shared parent a managed Cloud deployment
	// keeps as network.domain.base until its rollout binds an install zone.
	platformAddressBase = "kombify.me"
	// authoringInstallZone stands in for that zone in the scratch init only.
	authoringInstallZone = "homelab-authoring." + platformAddressBase
)

// SpecValidator is the acceptance authority for projected specs: the pinned
// StackKits CLI's own `validate`, never a Homelab reimplementation.
type SpecValidator interface {
	ValidateSpec(ctx context.Context, spec map[string]any) error
}

// CLIValidator runs `stackkit --no-log --chdir <dir> --spec stack-spec.yaml
// validate` against a scratch workspace holding the projected document.
type CLIValidator struct {
	Binary  string
	Timeout time.Duration
	// ReleaseVersion is informational provenance when the binary came from
	// the pinned-release admission.
	ReleaseVersion string
	// MaxConcurrentValidations caps concurrent candidate-validation CLI
	// subprocesses for this validator. Zero uses the shared process-wide cap.
	MaxConcurrentValidations int
	// ConcurrencyWaitTimeout bounds how long ValidateCandidate waits for a
	// semaphore slot before failing with ErrCandidateValidationBusy.
	// Zero uses defaultCandidateQueueWait; negative fails immediately.
	ConcurrencyWaitTimeout time.Duration

	candidateUnsupported bool
	goalWorkloads        map[string]string
	goalBindings         map[string]workloadModuleBinding
	commandRunner        func(context.Context, string, []string, string) ([]byte, error)
	candidateSemOnce     sync.Once
	candidateSem         chan struct{}
}

var (
	// ErrCandidateValidationTooLarge signals that the candidate StackSpec or
	// Inventory exceeds the bounded input cap before any CLI process spawns.
	ErrCandidateValidationTooLarge = errors.New("specv2: candidate validation input exceeds size limit")
	// ErrCandidateValidationBusy signals that all candidate-validation CLI
	// subprocess slots are occupied.
	ErrCandidateValidationBusy = errors.New("specv2: candidate validation concurrency limit reached")

	defaultCandidateValidationSem = make(chan struct{}, defaultMaxConcurrentCandidateValidations)
)

// NewCLIValidatorFromEnv resolves the validator binary: the fail-closed
// pinned-release admission when the pin is configured, else the explicit
// development override. It returns (nil, nil) when neither is configured so
// callers can fail closed with a precise reason instead of guessing at PATH.
func NewCLIValidatorFromEnv() (*CLIValidator, error) {
	validator, err := NewCandidateCLIValidatorFromEnv()
	if err != nil || validator == nil {
		return validator, err
	}
	validator.goalWorkloads, validator.goalBindings, err = loadGoalMetadata(strings.TrimSpace(os.Getenv(CompatibilityManifestEnv)), validator.ReleaseVersion)
	if err != nil {
		return nil, err
	}
	return validator, nil
}

// NewCandidateCLIValidatorFromEnv resolves the same executable without the
// application authoring metadata that candidate validation does not use.
func NewCandidateCLIValidatorFromEnv() (*CLIValidator, error) {
	pinPath := strings.TrimSpace(os.Getenv(releasePinEnv))
	cacheRoot := strings.TrimSpace(os.Getenv(releaseCacheEnv))
	switch {
	case pinPath != "" && cacheRoot != "":
		release, err := (stackkitrelease.Cache{Root: cacheRoot}).ResolvePin(pinPath)
		if err != nil {
			return nil, fmt.Errorf("specv2: admit pinned published StackKits release: %w", err)
		}
		return &CLIValidator{
			Binary:               release.BinaryPath(),
			Timeout:              defaultValidateTimeout,
			ReleaseVersion:       release.Receipt().Version,
			candidateUnsupported: !release.CandidateValidationSupported(),
		}, nil
	case pinPath != "" || cacheRoot != "":
		return nil, fmt.Errorf("specv2: %s and %s must be configured together", releasePinEnv, releaseCacheEnv)
	}
	if binary := strings.TrimSpace(os.Getenv(StackKitCLIEnv)); binary != "" {
		return &CLIValidator{Binary: binary, Timeout: defaultValidateTimeout}, nil
	}
	return nil, nil
}

type compatibilityManifest struct {
	SchemaVersion string                                `json:"schemaVersion"`
	Release       stackkitrelease.UseCaseCatalogRelease `json:"release"`
	Compatibility struct {
		ApplicationDelivery []struct {
			UseCaseRef            string `json:"useCaseRef"`
			WorkloadRef           string `json:"workloadRef"`
			AdapterRef            string `json:"adapterRef"`
			Status                string `json:"status"`
			DefaultAlternativeRef string `json:"defaultAlternativeRef"`
			DefaultModuleRef      string `json:"defaultModuleRef"`
		} `json:"applicationDelivery"`
	} `json:"compatibility"`
}

// DeliverableGoals reports which use cases the exact pinned release can
// actually deliver through the wizard's runtime adapter, keyed by use-case
// slug. It reads the same compatibility manifest that AuthorGoals gates on, so
// a surface asking "can I have this?" and the authoring path answering it can
// never disagree.
//
// Returns (nil, false, nil) when no manifest is configured: a caller that
// cannot establish deliverability must say nothing rather than guess, and an
// empty map would read as "nothing is deliverable".
func DeliverableGoals() (map[string]string, bool, error) {
	path := strings.TrimSpace(os.Getenv(CompatibilityManifestEnv))
	if path == "" {
		return nil, false, nil
	}
	goals, err := loadGoalWorkloads(path, "")
	if err != nil {
		return nil, true, err
	}
	return goals, true, nil
}

// GoalDeliveryStatuses reports the pinned release's own delivery status of
// every use case on the wizard's runtime adapter ("supported", "beta",
// "preview", "unsupported"), keyed by use-case slug, so a surface labels a
// beta use case as such instead of guessing. Same manifest and the same
// (nil, false, nil) contract as DeliverableGoals.
func GoalDeliveryStatuses() (map[string]string, bool, error) {
	path := strings.TrimSpace(os.Getenv(CompatibilityManifestEnv))
	if path == "" {
		return nil, false, nil
	}
	manifest, err := readCompatibilityManifest(path)
	if err != nil {
		return nil, true, err
	}
	statuses := goalDeliveryStatuses(manifest)
	platforms, err := platformGoalBindings(manifest)
	if err != nil {
		return nil, true, err
	}
	for goal, platform := range platforms {
		statuses[goal] = platform.status
	}
	return statuses, true, nil
}

func goalDeliveryStatuses(manifest compatibilityManifest) map[string]string {
	statuses := map[string]string{}
	for _, delivery := range manifest.Compatibility.ApplicationDelivery {
		goal := strings.TrimSpace(delivery.UseCaseRef)
		if delivery.AdapterRef == wizardRuntimeAdapter && goal != "" {
			statuses[goal] = strings.TrimSpace(delivery.Status)
		}
	}
	return statuses
}

// deliverableStatus admits a use case the pinned release delivers on the
// wizard's adapter. Beta deliveries install and carry a Beta label in the
// Wizard (owner decision 2026-10-07); preview and unsupported stay recorded.
func deliverableStatus(status string) bool {
	return status == "supported" || status == "beta"
}

func loadGoalWorkloads(path, releaseVersion string) (map[string]string, error) {
	workloads, _, err := loadGoalMetadata(path, releaseVersion)
	return workloads, err
}

type workloadModuleBinding struct {
	AlternativeRef string
	ModuleRef      string
}

func loadGoalMetadata(path, releaseVersion string) (map[string]string, map[string]workloadModuleBinding, error) {
	manifest, err := readCompatibilityManifest(path)
	if err != nil {
		return nil, nil, err
	}
	goals, bindings, err := goalMetadata(manifest, releaseVersion)
	if err != nil {
		return nil, nil, err
	}
	platforms, err := platformGoalBindings(manifest)
	if err != nil {
		return nil, nil, err
	}
	for goal, platform := range platforms {
		goals[goal] = goal
		bindings[goal] = platform.binding
	}
	return goals, bindings, nil
}

type platformGoalBinding struct {
	binding workloadModuleBinding
	status  string
}

// Platform installations use StackKits' host lifecycle, not an application
// delivery adapter. Their executable release catalog binding is the admission
// source; no synthetic standalone-compose compatibility row is invented.
func platformGoalBindings(manifest compatibilityManifest) (map[string]platformGoalBinding, error) {
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return nil, err
	}
	platforms := map[string]platformGoalBinding{}
	for _, useCase := range catalog.UseCases {
		for _, alternative := range useCase.Alternatives {
			if alternative.ID != useCase.DefaultAlternative || alternative.ProvidesRuntimeAdapterRef == "" || len(alternative.Modules) != 1 || !deliverableStatus(useCase.ApplicationMaturity(alternative.ID)) {
				continue
			}
			if strings.TrimPrefix(catalog.Release.Version, "v") != strings.TrimPrefix(manifest.Release.Version, "v") || catalog.Release.Tag != manifest.Release.Tag || catalog.Release.SourceSHA != manifest.Release.SourceSHA {
				return nil, fmt.Errorf("specv2: platform catalog and compatibility manifest have different release identities")
			}
			if contractID(useCase.ID) != useCase.ID || contractID(alternative.ID) != alternative.ID || contractID(alternative.Modules[0].ID) != alternative.Modules[0].ID {
				return nil, fmt.Errorf("specv2: invalid platform catalog authoring binding")
			}
			platforms[useCase.ID] = platformGoalBinding{binding: workloadModuleBinding{AlternativeRef: alternative.ID, ModuleRef: alternative.Modules[0].ID}, status: useCase.ApplicationMaturity(alternative.ID)}
		}
	}
	return platforms, nil
}

func goalMetadata(manifest compatibilityManifest, releaseVersion string) (map[string]string, map[string]workloadModuleBinding, error) {
	manifestVersion := strings.TrimPrefix(strings.TrimSpace(manifest.Release.Version), "v")
	if manifestVersion == "" || strings.TrimSpace(manifest.Release.Tag) != "v"+manifestVersion {
		return nil, nil, fmt.Errorf("specv2: StackKits compatibility manifest has inconsistent release identity")
	}
	if expected := strings.TrimPrefix(strings.TrimSpace(releaseVersion), "v"); expected != "" && manifestVersion != expected {
		return nil, nil, fmt.Errorf("specv2: StackKits compatibility release v%s does not match admitted release v%s", manifestVersion, expected)
	}
	goals := map[string]string{}
	bindings := map[string]workloadModuleBinding{}
	for _, delivery := range manifest.Compatibility.ApplicationDelivery {
		goal := strings.TrimSpace(delivery.UseCaseRef)
		workload := strings.TrimSpace(delivery.WorkloadRef)
		if delivery.AdapterRef != wizardRuntimeAdapter || !deliverableStatus(delivery.Status) {
			continue
		}
		if goal == "" || workload == "" || contractID(goal) != goal || contractID(workload) != workload {
			return nil, nil, fmt.Errorf("specv2: StackKits compatibility manifest contains an invalid use-case delivery identity")
		}
		if existing, duplicate := goals[goal]; duplicate && existing != workload {
			return nil, nil, fmt.Errorf("specv2: StackKits compatibility manifest maps use case %q to multiple workloads", goal)
		}
		goals[goal] = workload
		binding := workloadModuleBinding{AlternativeRef: delivery.DefaultAlternativeRef, ModuleRef: delivery.DefaultModuleRef}
		if binding.AlternativeRef != "" || binding.ModuleRef != "" {
			if contractID(binding.AlternativeRef) != binding.AlternativeRef || contractID(binding.ModuleRef) != binding.ModuleRef {
				return nil, nil, fmt.Errorf("specv2: invalid native module binding for workload %q", workload)
			}
			if existing, ok := bindings[workload]; ok && existing != binding {
				return nil, nil, fmt.Errorf("specv2: conflicting native module binding for workload %q", workload)
			}
			bindings[workload] = binding
		}
	}
	return goals, bindings, nil
}

func readCompatibilityManifest(path string) (compatibilityManifest, error) {
	if strings.TrimSpace(path) == "" {
		return compatibilityManifest{}, fmt.Errorf("specv2: %s is required with the StackKits CLI", CompatibilityManifestEnv)
	}
	manifestPath := filepath.Clean(path)
	info, err := os.Lstat(manifestPath) // #nosec G304 G703 -- operator/image configuration selects the immutable manifest.
	if err != nil {
		return compatibilityManifest{}, fmt.Errorf("specv2: inspect pinned StackKits compatibility manifest: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > maxCompatibilityBytes {
		return compatibilityManifest{}, fmt.Errorf("specv2: pinned StackKits compatibility manifest must be a bounded regular non-symlink file")
	}
	file, err := os.Open(manifestPath) // #nosec G304 G703 -- path passed the bounded regular-file check above.
	if err != nil {
		return compatibilityManifest{}, fmt.Errorf("specv2: open pinned StackKits compatibility manifest: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, info.Size()+1))
	if err != nil {
		return compatibilityManifest{}, fmt.Errorf("specv2: read pinned StackKits compatibility manifest: %w", err)
	}
	if int64(len(data)) != info.Size() {
		return compatibilityManifest{}, fmt.Errorf("specv2: pinned StackKits compatibility manifest changed while it was read")
	}
	var manifest compatibilityManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return compatibilityManifest{}, fmt.Errorf("specv2: decode pinned StackKits compatibility manifest: %w", err)
	}
	if manifest.SchemaVersion != "stackkits-compatibility/v1" {
		return compatibilityManifest{}, fmt.Errorf("specv2: unsupported StackKits compatibility schema %q", manifest.SchemaVersion)
	}
	return manifest, nil
}

// AuthorGoals lets the published manifest decide which selected use cases are
// shipped, then invokes that same release's CLI to author defaults, placement,
// adapter selection and required secret references.
func (v *CLIValidator) AuthorGoals(ctx context.Context, kitSlug, name, domainBase, apiVersion string, selection GoalSelection) (GoalAuthoring, error) {
	apiVersion = strings.TrimSpace(apiVersion)
	if v == nil || strings.TrimSpace(v.Binary) == "" || v.goalWorkloads == nil {
		return GoalAuthoring{}, fmt.Errorf("StackKits release goal author is not configured")
	}
	if !IsKnownKitSlug(kitSlug) {
		return GoalAuthoring{}, fmt.Errorf("StackKits release goal author rejected kit %q", kitSlug)
	}
	if !IsCanonicalAPIVersion(apiVersion) {
		return GoalAuthoring{}, fmt.Errorf("unsupported StackKits authoring API version %q", apiVersion)
	}
	mappedGoals, unmapped, workloadIDs := selectGoalWorkloads(selection.Goals, v.goalWorkloads)
	if len(mappedGoals) == 0 && len(selection.PlatformServices) == 0 {
		return GoalAuthoring{UnmappedGoals: unmapped}, nil
	}
	if selection.Dedicated != nil && kitSlug != KitSlugCloud {
		return GoalAuthoring{}, fmt.Errorf("specv2: %s needs a dedicated Cloud Kit with a fixed public IPv4", selection.Dedicated.Workload)
	}
	useCases, choiceArgs, bindings, err := v.installChoices(apiVersion, mappedGoals, workloadIDs, selection)
	if err != nil {
		return GoalAuthoring{}, err
	}
	cloudArgs, err := selection.cloudPlacementArgs(v.ReleaseVersion)
	if err != nil {
		return GoalAuthoring{}, err
	}

	workDir, err := os.MkdirTemp("", "specv2-author-")
	if err != nil {
		return GoalAuthoring{}, fmt.Errorf("create StackKits authoring workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Init itself may select use cases; the kit-authoring overlay Homelab
	// applies later is still only metadata.name and network.domain.base.
	// --owner-source=local matches the image-authored seeds.
	//
	// Native seeds accept CUE-owned catalog defaults as explicit initial
	// authoring intent. Existing legacy seeds retain their API and semantics;
	// adding a goal never silently migrates the installed stack.
	args := []string{
		"--no-log", "--chdir", workDir, "init", kitSlug,
		"--non-interactive", "--name", contractID(name),
		"--owner-source", "local",
		// Init refuses a local owner without an email (StackKits v0.32.1+).
		// The scratch owner and its custody are discarded. Only workload/module
		// entries and their declared access/data intent leave this workspace.
		"--owner-email", authoringOwnerEmail,
		"--owner-username", "owner",

		"--api-version", apiVersion,
	}
	if len(useCases) > 0 {
		args = append(args, "--use-case", strings.Join(useCases, ","))
	}
	for _, id := range slices.Sorted(maps.Keys(selection.PlatformServices)) {
		args = append(args, "--platform-service", id+"="+selection.PlatformServices[id])
	}
	args = append(args, choiceArgs...)
	args = append(args, cloudArgs...)
	if selection.PrivateRemoteAccess {
		args = append(args, "--enable", privateRemoteAccess)
	}
	if apiVersion == NativeSpecAPIVersion {
		args = append(args, "--catalog-defaults")
	} else {
		args = append(args, "--compute-tier", authoringComputeTier, "--platform", wizardRuntimeAdapter)
	}
	domainBase = strings.TrimSpace(domainBase)
	// Init refuses a local identity realm on the shared kombify.me parent
	// (StackKits v0.53.9+). The scratch realm is discarded, so a managed Cloud
	// stack authors under a stand-in zone and its routes return to the
	// stack's platform addressing below.
	authorDomain := domainBase
	if kitSlug == KitSlugCloud && strings.EqualFold(domainBase, platformAddressBase) {
		authorDomain = authoringInstallZone
	}
	if authorDomain != "" {
		args = append(args, "--domain", authorDomain)
	}
	output, err := v.runAuthoring(runCtx, args, workDir)
	if err != nil {
		if runCtx.Err() != nil {
			return GoalAuthoring{}, fmt.Errorf("StackKits CLI goal authoring timed out after %s: %w", timeout, runCtx.Err())
		}
		if refusal := cloudDataConsentRefusal(output); refusal != nil {
			return GoalAuthoring{}, refusal
		}
		return GoalAuthoring{}, fmt.Errorf("StackKits CLI goal authoring failed: %w: %s", err, tailText(output, validateOutputTail))
	}
	document, err := os.ReadFile(filepath.Join(workDir, "stack-spec.yaml"))
	if err != nil {
		return GoalAuthoring{}, fmt.Errorf("read StackKits-authored spec: %w", err)
	}
	authored, err := goalAuthoringFromDocument(document, kitSlug, mappedGoals, unmapped, workloadIDs, bindings, selection.capabilityBindings)
	if err == nil {
		authored.GoalWorkloads = make(map[string]string, len(mappedGoals))
		for _, goal := range mappedGoals {
			authored.GoalWorkloads[goal] = v.goalWorkloads[goal]
			if dedicated := selection.Dedicated; dedicated != nil && dedicated.Goal == goal {
				authored.GoalWorkloads[goal] = dedicated.Workload
			}
		}
	}
	if err != nil || authorDomain == domainBase {
		return authored, err
	}
	if err := rebaseAuthoredRoutes(authored.Routes, authorDomain, domainBase); err != nil {
		return GoalAuthoring{}, err
	}
	return authored, nil
}

func (v *CLIValidator) runAuthoring(ctx context.Context, args []string, workDir string) ([]byte, error) {
	if v.commandRunner != nil {
		return v.commandRunner(ctx, v.Binary, append([]string(nil), args...), workDir)
	}
	cmd := exec.CommandContext(ctx, v.Binary, args...) // #nosec G204 -- binary is release-admitted and arguments are closed validated IDs.
	cmd.Dir = workDir
	cmd.Env = os.Environ()
	return cmd.CombinedOutput()
}

// rebaseAuthoredRoutes moves the hosts of routes authored under a stand-in
// zone onto the stack's own domain base, <service>.<base>, as the found
// projection writes them. A host other than its serviceRef in the stand-in
// zone fails closed.
func rebaseAuthoredRoutes(routes map[string]map[string]any, from, to string) error {
	for workload, byRef := range routes {
		for ref, raw := range byRef {
			route, _ := raw.(map[string]any)
			host, _ := route["host"].(string)
			if host == "" {
				continue
			}
			service, _ := route["serviceRef"].(string)
			label, found := strings.CutSuffix(strings.ToLower(host), "."+from)
			if !found || label == "" || label != service {
				return fmt.Errorf("StackKits-authored workload %q route %q host %q is outside its authoring zone", workload, ref, host)
			}
			route["host"] = label + "." + to
		}
	}
	return nil
}

// installChoices adds the selection's installing alternatives and add-on
// workloads of shipped goals to the release init request. Only the native
// contract selects alternatives, so a legacy seed refuses them rather than
// installing a default the operator did not choose. Each choice carries its
// catalog binding so the authored document is checked against exactly what
// was requested.
func (v *CLIValidator) installChoices(apiVersion string, mappedGoals []string, workloadIDs map[string]bool, selection GoalSelection) ([]string, []string, map[string]workloadModuleBinding, error) {
	useCases := append([]string(nil), mappedGoals...)
	bindings := make(map[string]workloadModuleBinding, len(v.goalBindings))
	for workload, binding := range v.goalBindings {
		bindings[workload] = binding
	}
	if apiVersion != NativeSpecAPIVersion {
		if selection.hasInstallChoices() {
			return nil, nil, nil, fmt.Errorf("alternatives and add-ons need a %s StackSpec, the seed is %s", NativeSpecAPIVersion, apiVersion)
		}
		return useCases, nil, bindings, nil
	}
	var args []string
	for _, goal := range mappedGoals {
		choice, ok := selection.Alternatives[goal]
		if !ok || contractID(choice.Alternative) != choice.Alternative || contractID(choice.Module) != choice.Module {
			continue
		}
		args = append(args, "--use-case-alternative", goal+"="+choice.Alternative)
		bindings[v.goalWorkloads[goal]] = workloadModuleBinding{AlternativeRef: choice.Alternative, ModuleRef: choice.Module}
	}
	args = append(args, selection.capabilityArgs(mappedGoals)...)
	if dedicated := selection.Dedicated; dedicated != nil {
		if len(mappedGoals) != 1 || mappedGoals[0] != dedicated.Goal || len(selection.ExistingPlatforms) != 0 {
			return nil, nil, nil, fmt.Errorf("specv2: %s requires a dedicated node", dedicated.Workload)
		}
		delete(workloadIDs, v.goalWorkloads[dedicated.Goal])
		workloadIDs[dedicated.Workload] = true
		bindings[dedicated.Workload] = workloadModuleBinding{AlternativeRef: dedicated.Alternative, ModuleRef: dedicated.Module}
	}
	for _, platform := range selection.ExistingPlatforms {
		if slices.Contains(useCases, platform.Workload) {
			continue
		}
		if contractID(platform.Workload) != platform.Workload || contractID(platform.Alternative) != platform.Alternative {
			return nil, nil, nil, fmt.Errorf("specv2: invalid installed platform authoring context")
		}
		useCases = append(useCases, platform.Workload)
		args = append(args, "--use-case-alternative", platform.Workload+"="+platform.Alternative)
	}
	for _, addOn := range selection.AddOns {
		workload := addOn.Workload
		if !slices.Contains(mappedGoals, addOn.Goal) || workloadIDs[workload] ||
			contractID(workload) != workload || contractID(addOn.Alternative) != addOn.Alternative || contractID(addOn.Module) != addOn.Module {
			continue
		}
		useCases = append(useCases, workload)
		workloadIDs[workload] = true
		bindings[workload] = workloadModuleBinding{AlternativeRef: addOn.Alternative, ModuleRef: addOn.Module}
	}
	return useCases, args, bindings, nil
}

func selectGoalWorkloads(goals []string, goalWorkloads map[string]string) ([]string, []string, map[string]bool) {
	seen := map[string]bool{}
	mappedGoals := make([]string, 0, len(goals))
	unmapped := make([]string, 0, len(goals))
	workloadIDs := map[string]bool{}
	for _, raw := range goals {
		goal := strings.ToLower(strings.TrimSpace(raw))
		if goal == "" || seen[goal] {
			continue
		}
		seen[goal] = true
		workload, supported := goalWorkloads[goal]
		if !supported {
			unmapped = append(unmapped, goal)
			continue
		}
		mappedGoals = append(mappedGoals, goal)
		workloadIDs[workload] = true
	}
	sort.Strings(unmapped)
	return mappedGoals, unmapped, workloadIDs
}

func goalAuthoringFromDocument(document []byte, kitSlug string, mappedGoals, unmapped []string, workloadIDs map[string]bool, bindings map[string]workloadModuleBinding, selectedCapabilities []capabilityBinding) (GoalAuthoring, error) {
	var authoredSpec map[string]any
	if err := yaml.Unmarshal(document, &authoredSpec); err != nil {
		return GoalAuthoring{}, fmt.Errorf("decode StackKits-authored spec: %w", err)
	}
	if err := RequireCanonicalV2(authoredSpec); err != nil {
		return GoalAuthoring{}, fmt.Errorf("StackKits CLI authored a non-v2 StackSpec: %w", err)
	}
	kit, _ := authoredSpec["kit"].(map[string]any)
	if authoredKit, _ := kit["slug"].(string); authoredKit != kitSlug {
		return GoalAuthoring{}, fmt.Errorf("StackKits CLI authored kit %q, want %q", authoredKit, kitSlug)
	}
	authoredWorkloads, _ := authoredSpec["workloads"].(map[string]any)
	for _, capability := range selectedCapabilities {
		if !slices.Contains(mappedGoals, capability.goal) {
			continue
		}
		workload := capability.workload
		entry, _ := authoredWorkloads[workload].(map[string]any)
		alternative, _ := entry["alternative"].(string)
		module := capability.modules[alternative]
		if module == "" || entry["enabled"] == false {
			return GoalAuthoring{}, fmt.Errorf("StackKits CLI omitted or changed the selected %s capability workload %q", capability.goal, workload)
		}
		workloadIDs[workload] = true
		bindings[workload] = workloadModuleBinding{AlternativeRef: alternative, ModuleRef: module}
	}
	selected := make(map[string]any, len(workloadIDs))
	modules, _ := authoredSpec["modules"].(map[string]any)
	profiles := map[string]map[string]any{}
	routes := map[string]map[string]any{}
	policies := map[string]map[string]any{}
	authoredRoutes, _ := authoredSpec["routes"].(map[string]any)
	authoredAccess, _ := authoredSpec["access"].(map[string]any)
	data, _ := authoredSpec["data"].(map[string]any)
	dataBindings, _ := data["bindings"].(map[string]any)
	selectedData := map[string]map[string]any{}
	for workloadID := range workloadIDs {
		entry, exists := authoredWorkloads[workloadID]
		if !exists {
			return GoalAuthoring{}, fmt.Errorf("StackKits CLI omitted compatibility workload %q", workloadID)
		}
		selected[workloadID] = entry
		binding := bindings[workloadID]
		if binding.ModuleRef != "" {
			for ref, raw := range authoredRoutes {
				route, _ := raw.(map[string]any)
				if route["moduleRef"] != binding.ModuleRef {
					continue
				}
				policyRef, _ := route["accessPolicyRef"].(string)
				policy, found := authoredAccess[policyRef]
				if policyRef == "" || !found {
					return GoalAuthoring{}, fmt.Errorf("StackKits-authored workload %q route has no declared access policy", workloadID)
				}
				if routes[workloadID] == nil {
					routes[workloadID], policies[workloadID] = map[string]any{}, map[string]any{}
				}
				routes[workloadID][ref], policies[workloadID][policyRef] = raw, policy
				// The published endpoint contract constrains data.bindingRef to
				// serviceRef. Optional stateless endpoints have no data binding;
				// the pinned validator enforces required declared dependencies.
				serviceRef, _ := route["serviceRef"].(string)
				if value, found := dataBindings[serviceRef]; serviceRef != "" && found {
					if selectedData[workloadID] == nil {
						selectedData[workloadID] = map[string]any{}
					}
					selectedData[workloadID][serviceRef] = value
				}
			}
		}
		if authoredSpec["apiVersion"] == NativeSpecAPIVersion {
			binding, exists := bindings[workloadID]
			workload, _ := entry.(map[string]any)
			profile, profileExists := modules[binding.ModuleRef]
			if !exists || !profileExists || binding.AlternativeRef != workload["alternative"] {
				return GoalAuthoring{}, fmt.Errorf("StackKits native workload %q has no matching release-owned module profile binding", workloadID)
			}
			profiles[workloadID] = map[string]any{binding.ModuleRef: profile}
		}
	}
	network, _ := authoredSpec["network"].(map[string]any)
	tls, _ := network["tls"].(map[string]any)
	minimumTLS, _ := tls["minVersion"].(string)
	// At the pinned release only route contracts write capabilities.enable
	// (every kit's initial spec enables none), so the routed selection's list
	// is exactly what its routes need.
	authoredCapabilities, _ := authoredSpec["capabilities"].(map[string]any)
	var capabilities []string
	if enabled, _ := authoredCapabilities["enable"].([]any); len(routes) > 0 {
		for _, raw := range enabled {
			if capability, _ := raw.(string); capability != "" {
				capabilities = append(capabilities, capability)
			}
		}
	}
	services, _ := authoredSpec["platformServices"].(map[string]any)
	return GoalAuthoring{
		PlatformServices: services,
		TLSMinVersion:    minimumTLS,
		Capabilities:     capabilities,
		UseCases:         authoredUseCases(authoredSpec, mappedGoals),
		Workloads:        selected,
		ModuleProfiles:   profiles,
		Routes:           routes,
		AccessPolicies:   policies,
		DataBindings:     selectedData,
		UnmappedGoals:    unmapped,
	}, nil
}

func authoredUseCases(spec map[string]any, mappedGoals []string) []string {
	ids := make([]string, 0, len(mappedGoals))
	if raw, ok := spec["useCases"].([]any); ok {
		for _, value := range raw {
			if id, ok := value.(string); ok {
				id = strings.ToLower(strings.TrimSpace(id))
				if id != "" {
					ids = append(ids, id)
				}
			}
		}
	}
	if len(ids) == 0 {
		ids = append(ids, mappedGoals...)
	}
	sort.Strings(ids)
	return ids
}

func (v *CLIValidator) ValidateSpec(ctx context.Context, spec map[string]any) error {
	if err := RequireCanonicalV2(spec); err != nil {
		return err
	}
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return fmt.Errorf("specv2: validator not configured")
	}
	workDir, err := os.MkdirTemp("", "specv2-validate-")
	if err != nil {
		return fmt.Errorf("specv2: create validate workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	handoff := deepCopyValue(spec).(map[string]any)
	DropBindingRejectedFields(handoff)
	// JSON is valid YAML; the seed templates are authored the same way.
	document, err := json.Marshal(handoff)
	if err != nil {
		return fmt.Errorf("specv2: encode projected spec: %w", err)
	}
	specPath := filepath.Join(workDir, "stack-spec.yaml")
	if writeErr := os.WriteFile(specPath, document, 0o600); writeErr != nil {
		return fmt.Errorf("specv2: write projected spec: %w", writeErr)
	}

	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"--no-log", "--chdir", workDir, "--spec", filepath.Base(specPath), "validate"}
	output, err := v.runCLI(runCtx, args, workDir)
	if err != nil {
		if runCtx.Err() != nil {
			return fmt.Errorf("specv2: StackKits CLI validate timed out after %s: %w", timeout, runCtx.Err())
		}
		return fmt.Errorf("specv2: StackKits CLI validate failed: %w: %s", err, tailText(output, validateOutputTail))
	}
	return nil
}

// CandidateValidator resolves imported intent before Homelab persists it.
type CandidateValidator interface {
	ValidateCandidate(context.Context, []byte, []byte) (CandidateValidation, error)
}

// CandidateValidation is the pinned CLI resolve --candidate-result wire
// contract. Homelab forwards its issues without translating paths or reasons.
type CandidateValidation struct {
	Valid                bool             `json:"valid"`
	Errors               []CandidateIssue `json:"errors,omitempty"`
	Warnings             []CandidateIssue `json:"warnings,omitempty"`
	NormalizedIntentHash string           `json:"normalized_intent_hash,omitempty"`
	CompilerVersion      string           `json:"compiler_version,omitempty"`
	PlanHash             string           `json:"plan_hash,omitempty"`
	PlanBindingPending   bool             `json:"plan_binding_pending,omitempty"`
}

// ImportCandidateInventoryKey holds the validated, bound Inventory in the
// stack record. The worker uses it to reproduce the preview plan hash.
const ImportCandidateInventoryKey = "import_candidate_inventory"

// ImportInventoryDigest identifies the Inventory document used in a preview.
func ImportInventoryDigest(raw []byte) string {
	var document any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&document); err == nil && json.Valid(raw) {
		if canonical, err := json.Marshal(document); err == nil {
			raw = canonical
		}
	}
	sum := sha256.Sum256(bytes.TrimSpace(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// CompareImportCandidateEvidence protects a stored import handoff. A caller
// may authorize a compiler change only on a retry before any job exists.
func CompareImportCandidateEvidence(stored, incoming map[string]any, allowCompilerChange bool) error {
	intent, _ := stored["normalized_intent_hash"].(string)
	if intent == "" || incoming["normalized_intent_hash"] != intent {
		return errors.New("import candidate validation mismatch for normalized_intent_hash")
	}
	wantInventory, _ := stored["inventory_sha256"].(string)
	gotInventory, _ := incoming["inventory_sha256"].(string)
	if gotInventory != wantInventory {
		return errors.New("import candidate validation mismatch for inventory_sha256")
	}
	wantPending, wantKnown := stored["plan_binding_pending"].(bool)
	gotPending, gotKnown := incoming["plan_binding_pending"].(bool)
	if wantKnown != gotKnown || wantPending != gotPending {
		return errors.New("import candidate validation mismatch for plan_binding_pending")
	}
	previous, _ := stored["compiler_version"].(string)
	current, _ := incoming["compiler_version"].(string)
	// The released v1 candidate contract in 0.71.19 had no compiler
	// provenance field. Its receipt can only be refreshed before a job.
	previousPlanCompiler := previous
	if previousPlanCompiler == "" {
		previousPlanCompiler = "stackkits-resolver/0.71.19"
	}
	knownUpgrade := allowCompilerChange && current != "" && previousPlanCompiler != current
	wantPlan, _ := stored["plan_hash"].(string)
	gotPlan, _ := incoming["plan_hash"].(string)
	if wantPlan != gotPlan && !knownUpgrade {
		return errors.New("import candidate validation mismatch for plan_hash")
	}
	if current != previous && !allowCompilerChange {
		return errors.New("import candidate validation mismatch for compiler_version")
	}
	return nil
}

type CandidateIssue struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (v *CLIValidator) acquireCandidateSlot(ctx context.Context) (func(), error) {
	sem := defaultCandidateValidationSem
	if v.MaxConcurrentValidations > 0 {
		v.candidateSemOnce.Do(func() {
			v.candidateSem = make(chan struct{}, v.MaxConcurrentValidations)
		})
		sem = v.candidateSem
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	default:
	}
	if v.ConcurrencyWaitTimeout < 0 {
		return nil, ErrCandidateValidationBusy
	}
	wait := v.ConcurrencyWaitTimeout
	if wait == 0 {
		wait = defaultCandidateQueueWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-timer.C:
		return nil, ErrCandidateValidationBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (v *CLIValidator) ValidateCandidate(ctx context.Context, spec, inventory []byte) (CandidateValidation, error) {
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return CandidateValidation{}, fmt.Errorf("specv2: candidate validator not configured")
	}
	if v.candidateUnsupported {
		return CandidateValidation{}, fmt.Errorf("specv2: pinned StackKits release %s lacks native candidate validation v2", v.ReleaseVersion)
	}
	if len(spec) > MaxCandidateSpecBytes || len(inventory) > MaxCandidateInventoryBytes {
		return CandidateValidation{}, ErrCandidateValidationTooLarge
	}
	release, err := v.acquireCandidateSlot(ctx)
	if err != nil {
		return CandidateValidation{}, err
	}
	defer release()

	workDir, err := os.MkdirTemp("", "specv2-candidate-")
	if err != nil {
		return CandidateValidation{}, fmt.Errorf("specv2: create candidate workspace: %w", err)
	}
	defer os.RemoveAll(workDir)
	const name = "stack-spec.yaml"
	if err := os.WriteFile(filepath.Join(workDir, name), spec, 0o600); err != nil {
		return CandidateValidation{}, fmt.Errorf("specv2: write candidate: %w", err)
	}
	args := []string{"--no-log", "--chdir", workDir, "resolve", "--candidate-result", name}
	hasInventory := len(bytes.TrimSpace(inventory)) != 0
	if hasInventory {
		const inventoryName = "inventory.json"
		if err := os.WriteFile(filepath.Join(workDir, inventoryName), inventory, 0o600); err != nil {
			return CandidateValidation{}, fmt.Errorf("specv2: write candidate Inventory: %w", err)
		}
		args = append(args, "--inventory", inventoryName)
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	output, stderr, runErr := v.candidateCommandOutput(runCtx, args, workDir)
	if err := runCtx.Err(); err != nil {
		return CandidateValidation{}, fmt.Errorf("specv2: candidate resolution interrupted: %w", err)
	}
	if errors.Is(runErr, errCandidateOutputExceeded) {
		return CandidateValidation{}, runErr
	}
	var result CandidateValidation
	if err := json.Unmarshal(output, &result); err != nil {
		if diag := tailText(stderr, validateOutputTail); diag != "" {
			return CandidateValidation{}, fmt.Errorf("specv2: StackKits CLI returned no candidate validation result: %w (stderr: %s)", err, diag)
		}
		return CandidateValidation{}, fmt.Errorf("specv2: StackKits CLI returned no candidate validation result: %w", err)
	}
	if runErr == nil && result.Valid && len(result.Errors) == 0 && isCandidateDigest(result.NormalizedIntentHash) {
		if hasInventory {
			if !result.PlanBindingPending && isCandidateDigest(result.PlanHash) {
				return result, nil
			}
		} else if (result.PlanBindingPending && result.PlanHash == "") || (!result.PlanBindingPending && isCandidateDigest(result.PlanHash)) {
			return result, nil
		}
	}
	if runErr != nil && !result.Valid && len(result.Errors) != 0 &&
		result.PlanHash == "" && result.NormalizedIntentHash == "" && !result.PlanBindingPending {
		return result, nil
	}
	if diag := tailText(stderr, validateOutputTail); diag != "" {
		return CandidateValidation{}, fmt.Errorf("specv2: StackKits CLI returned inconsistent candidate validation evidence (stderr: %s)", diag)
	}
	return CandidateValidation{}, fmt.Errorf("specv2: StackKits CLI returned inconsistent candidate validation evidence")
}

var errCandidateOutputExceeded = errors.New("specv2: StackKits CLI candidate validation output exceeded size cap")

type boundedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func isCandidateDigest(s string) bool {
	digest, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(digest) != 64 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (v *CLIValidator) candidateCommandOutput(ctx context.Context, args []string, workDir string) ([]byte, []byte, error) {
	if v.commandRunner != nil {
		out, err := v.commandRunner(ctx, v.Binary, append([]string(nil), args...), workDir)
		if len(out) > defaultMaxCandidateStdoutBytes {
			return nil, nil, errCandidateOutputExceeded
		}
		return out, nil, err
	}
	cmd := v.cliCommand(ctx, args, workDir)
	stdout := &boundedBuffer{limit: defaultMaxCandidateStdoutBytes}
	stderr := &boundedBuffer{limit: defaultMaxCandidateStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if stdout.truncated {
		return nil, stderr.buf.Bytes(), errCandidateOutputExceeded
	}
	return stdout.buf.Bytes(), stderr.buf.Bytes(), err
}

func (v *CLIValidator) runCLI(ctx context.Context, args []string, workDir string) ([]byte, error) {
	if v.commandRunner != nil {
		return v.commandRunner(ctx, v.Binary, append([]string(nil), args...), workDir)
	}
	return v.cliCommand(ctx, args, workDir).CombinedOutput()
}

func (v *CLIValidator) cliCommand(ctx context.Context, args []string, workDir string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, v.Binary, args...) // #nosec G204 -- binary comes from pinned-release admission or the operator env; callers provide closed arguments.
	cmd.Dir = workDir
	cmd.Env = os.Environ()
	return cmd
}

func tailText(output []byte, limit int) string {
	text := strings.TrimSpace(string(output))
	if len(text) <= limit {
		return text
	}
	return text[len(text)-limit:]
}

var _ SpecValidator = (*CLIValidator)(nil)
var _ GoalAuthor = (*CLIValidator)(nil)
