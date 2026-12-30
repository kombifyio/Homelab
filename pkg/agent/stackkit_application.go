package agent

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// ApplicationCapabilities names what the installed release allows, as a Guard
// in one process reports it.
func (executor *StackKitExecutor) ApplicationCapabilities() []string {
	var names []string
	for _, capability := range executor.ReleaseCapabilities(context.Background()) {
		names = append(names, capability.Name)
	}
	return names
}

// ReleaseCapabilities measures what the installed release allows within the
// host's discovery budget.
func (executor *StackKitExecutor) ReleaseCapabilities(parent context.Context) []stackkitcommand.ReleaseCapability {
	if !executor.Available() {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, hostSecurityHelpTimeout)
	defer cancel()
	if executor.automaticAdmission != nil {
		// Pin resolution snapshots the catalog. Keep it and the signed tree
		// check on the same installation, including across Guard processes.
		if caps, err := executor.lockedReleaseCapabilities(ctx); err == nil {
			return caps
		}
	}
	// On contention, timeout or migration, retain the ordinary validated
	// pin path. Only a locked measurement may advertise automation.
	release, err := executor.resolveInstalledRelease(ctx)
	if err != nil {
		return nil
	}
	return stackkitcommand.MeasureReleaseCapabilities(release, nil)
}

// InstalledUpdateSupport measures the catalog and signed installed tree under one runtime lock.
func (executor *StackKitExecutor) InstalledUpdateSupport(ctx context.Context) (*stackkitcommand.InstalledUpdateSupport, error) {
	executor.mu.RLock()
	defer executor.mu.RUnlock()
	unlock, err := executor.lockRuntime(ctx, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	release, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if err != nil {
		return nil, err
	}
	if err = executor.admitAutomaticUpdate(ctx, release, true); err != nil {
		return nil, err
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, err
	}
	if err = stackkitcommand.RequireAutomaticApplicationUpdate(catalog); err != nil {
		return nil, err
	}
	if err = stackkitcommand.RequireUpdateInspection(catalog); err != nil {
		return nil, err
	}
	p := release.Receipt()
	return &stackkitcommand.InstalledUpdateSupport{
		Version: p.Version, PlatformOS: p.Platform.OS, PlatformArch: p.Platform.Arch,
		ArchiveSHA256: p.ArchiveSHA256, ReleaseIndexSHA256: p.IndexSHA256, MeasuredAt: time.Now().UTC(),
	}, nil
}

func (executor *StackKitExecutor) lockedReleaseCapabilities(ctx context.Context) ([]stackkitcommand.ReleaseCapability, error) {
	executor.mu.RLock()
	defer executor.mu.RUnlock()
	unlock, err := executor.lockRuntime(ctx, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	release, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if err != nil {
		return nil, err
	}
	var measured bool
	var admissionErr error
	return stackkitcommand.MeasureReleaseCapabilities(release, func() error {
		if !measured {
			admissionErr = executor.admitAutomaticUpdate(ctx, release, true)
			measured = true
		}
		return admissionErr
	}), nil
}

func stackKitApplicationArgs(release stackkitrelease.Release, c *agentpb.StackKitCommand) ([]string, error) {
	if err := stackkitcommand.ValidateCommand(c); err != nil {
		return nil, err
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, err
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_RELEASE {
		if err := stackkitcommand.RequireApplicationAdoptionRelease(catalog); err != nil {
			return nil, err
		}
	}
	args, err := catalog.RenderArgv(stackkitcommand.ApplicationOperationName(c.Operation), applicationArgValues(c))
	if err != nil {
		return nil, err
	}
	// A governed start, stop or restart of an adopted application carries
	// the contract hash of its own primitive; the CLI refuses another.
	hashArgs, err := stackKitRILPrimitiveHashArgs(c)
	if err != nil {
		return nil, err
	}
	return append(args, hashArgs...), nil
}

func applicationArgValues(c *agentpb.StackKitCommand) map[string]string {
	return map[string]string{
		"workloadRef":       c.ServiceKey,
		"containerId":       c.ApplicationContainerId,
		"planDigest":        c.ApplicationPlanDigest,
		"operationId":       c.ApplicationOperationId,
		"adoptionId":        c.ApplicationAdoptionId,
		"applicationAction": c.ApplicationAction,
	}
}

// stackKitApplicationStackArgs renders one "Stack it" phase from the pinned
// release catalog; the release, not the Guard, owns the argv. Optional plan
// overrides (--http-port, --no-outbound, --memory-mib, --cpus) are rendered
// only when explicitly set so adopt runs with the exact options of its plan.
func stackKitApplicationStackArgs(release stackkitrelease.Release, c *agentpb.StackKitCommand) ([]string, error) {
	if err := stackkitcommand.ValidateCommand(c); err != nil {
		return nil, err
	}
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, err
	}
	operation := stackkitcommand.ApplicationStackOperationName(c.Operation)
	values := map[string]string{
		"containerId":        c.ApplicationContainerId,
		"ownApplicationName": c.OwnApplicationName,
		"planDigest":         c.ApplicationPlanDigest,
		"operationId":        c.ApplicationOperationId,
	}
	var literals []string
	if c.StackItHttpPort > 0 {
		values["httpPort"] = strconv.Itoa(int(c.StackItHttpPort))
	}
	if c.StackItNoOutbound {
		literals = append(literals, "--no-outbound")
	}
	if c.StackItMemoryMib > 0 {
		values["memoryMiB"] = strconv.Itoa(int(c.StackItMemoryMib))
	}
	if c.StackItCpus != "" {
		values["cpus"] = c.StackItCpus
	}
	if c.StackItAdoptComposeProject {
		literals = append(literals, "--adopt-compose-project")
	}
	if c.StackItHttpService != "" {
		values["httpService"] = c.StackItHttpService
	}
	if c.StackItSecurityObservability {
		literals = append(literals, "--enable-security-observability")
	}
	if c.StackItMonitoringIntegration {
		literals = append(literals, "--enable-monitoring-integration")
	}
	args, err := catalog.RenderSelectedArgv(operation, values, literals...)
	if err != nil {
		return nil, err
	}
	if c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_STACK_PLAN || c.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_STACK {
		// Older release catalogs (v0.57.10) expose --memory-mib, --cpus,
		// --adopt-compose-project, --http-service, --enable-security-observability
		// and --enable-monitoring-integration on `stackkit app own --from-container`
		// without listing them in optionalArgs.
		if c.StackItMemoryMib > 0 && !slices.Contains(args, "--memory-mib") {
			args = append(args, "--memory-mib", strconv.Itoa(int(c.StackItMemoryMib)))
		}
		if c.StackItCpus != "" && !slices.Contains(args, "--cpus") {
			args = append(args, "--cpus", c.StackItCpus)
		}
		if c.StackItAdoptComposeProject && !slices.Contains(args, "--adopt-compose-project") {
			args = append(args, "--adopt-compose-project")
		}
		if c.StackItHttpService != "" && !slices.Contains(args, "--http-service") {
			args = append(args, "--http-service", c.StackItHttpService)
		}
		if c.StackItSecurityObservability && !slices.Contains(args, "--enable-security-observability") {
			args = append(args, "--enable-security-observability")
		}
		if c.StackItMonitoringIntegration && !slices.Contains(args, "--enable-monitoring-integration") {
			args = append(args, "--enable-monitoring-integration")
		}
	}
	return args, nil
}
