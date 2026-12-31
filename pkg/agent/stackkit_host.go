package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// minHostMaintenanceStackKitsVersion is the first StackKits release that
// ships `stackkit host updates plan|apply` and `stackkit host reboot`
// (stackkit.host-maintenance/v1).
const minHostMaintenanceStackKitsVersion = "v0.46.6"

// hostRebootDelay is the fixed delay passed to `stackkit host reboot`. It
// gives the agent time to return the acknowledgement before the node goes
// down; the caller cannot choose it.
const hostRebootDelay = "30s"

// stackKitHostArgs renders the fixed argv of a host maintenance operation.
// The only caller input is the plan digest of an apply, and it must be a
// sha256 digest; everything else is constant.
func stackKitHostArgs(command *agentpb.StackKitCommand) ([]string, error) {
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_PLAN:
		return []string{"host", "updates", "plan", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY:
		digest := strings.TrimSpace(command.HostPlanDigest)
		if !stackkitcommand.ValidHostPlanDigest(digest) {
			return nil, fmt.Errorf("StackKit host update apply requires a sha256 plan digest")
		}
		if !command.OwnerApproved {
			return nil, fmt.Errorf("StackKit host update apply requires Owner approval")
		}
		return []string{"host", "updates", "apply", "--plan-digest", digest, "--yes", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT:
		if !command.OwnerApproved {
			return nil, fmt.Errorf("StackKit host reboot requires Owner approval")
		}
		return []string{"host", "reboot", "--yes", "--delay", hostRebootDelay, "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR:
		if !command.OwnerApproved {
			return nil, fmt.Errorf("StackKit host security repair requires Owner approval")
		}
		if err := stackkitcommand.ValidateCommand(command); err != nil {
			return nil, err
		}
		// Advanced mode: a Homelab-managed host. Every argument is either a
		// constant or a control id of the closed evidence vocabulary.
		args := []string{"host", "security", "repair", "--apply", "--mode", "advanced", "--json", "--no-record"}
		if workspace := HostSecurityWorkspace(); workspace != "" {
			args = append(args, "--chdir", workspace)
		}
		for _, control := range command.HostSecurityControls {
			args = append(args, "--control", control)
		}
		return args, nil
	default:
		return nil, fmt.Errorf("unsupported StackKit host operation %s", command.Operation.String())
	}
}

// hostSecurityWorkspaceEnv overrides the node's StackKits workspace.
const hostSecurityWorkspaceEnv = "HOMELAB_STACKKIT_WORKSPACE"

// defaultHostSecurityWorkspace is where a home installed by Homelab lives; the
// kit it holds decides which site expectations apply.
const defaultHostSecurityWorkspace = nodehome.DefaultWorkspace

// stackKitWorkspaceRoot is the folder of this node's home: the operator's
// setting, else /opt/stackkit once Homelab installed a home there, else the
// home the public installer left on this server. No request names it.
func stackKitWorkspaceRoot() string {
	root := configuredWorkspaceRoot()
	if root != defaultHostSecurityWorkspace || holdsStackKitState(root) {
		return root
	}
	if folder := installedHomeFolder(context.Background()); folder != "" {
		return folder
	}
	return root
}

func configuredWorkspaceRoot() string {
	if path := strings.TrimSpace(os.Getenv(hostSecurityWorkspaceEnv)); path != "" {
		return path
	}
	return defaultHostSecurityWorkspace
}

// holdsStackKitState reports whether a home is or was being installed in path.
// Connecting a server and an attempt that ended early leave /opt/stackkit, or a
// .stackkit in it, without one.
func holdsStackKitState(path string) bool {
	for _, name := range []string{nodehome.AccessManifest, nodehome.AddressBoundSpecPath, nodehome.CanonicalSpecPath, nodehome.SpecPath} {
		if _, err := os.Lstat(filepath.Join(path, filepath.FromSlash(name))); err == nil {
			return true
		}
	}
	return false
}

// commandWorkspaceRoot is the root a command's working_directory must stay
// inside: the configured folder, or the folder of a home this node verified
// itself. A directory that is neither is answered with the configured root, so
// the confinement check refuses it.
func commandWorkspaceRoot(directory string) string {
	root := configuredWorkspaceRoot()
	if absolute, err := filepath.Abs(filepath.Clean(root)); err == nil && insideFolder(absolute, directory) {
		return root
	}
	if hostHome.folderHolds(directory) {
		return directory
	}
	return root
}

// personalHome reports a home in the folder of a person who administers this
// server, outside the folder root alone can change.
func personalHome(directory string) bool {
	root := commandWorkspaceRoot(directory)
	return root != configuredWorkspaceRoot() && !hostHome.rootOwned(root)
}

// rilWorkspaceRoot is the root StackKits may publish the applied profile for.
// It admits only evidence that root alone can write. For a person's own folder
// it keeps the configured root, so StackKits publishes none; the executor
// records that profile itself after a command that proves the home
// (ProvenPersonalHome).
func rilWorkspaceRoot(directory string) string {
	if personalHome(directory) {
		return configuredWorkspaceRoot()
	}
	return commandWorkspaceRoot(directory)
}

// ProvenPersonalHome names the person's own folder a successful command proved
// a whole applied home in, or "".
func ProvenPersonalHome(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) string {
	if !result.GetSuccess() || command.GetDryRun() || command.GetOffline() || !personalHome(command.GetWorkingDirectory()) {
		return ""
	}
	switch command.GetOperation() {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_RECONCILE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:
		return command.GetWorkingDirectory()
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE:
		if answer, err := stackkitcommand.ParseHomeReach(command, result); err == nil && answer.State == stackkitcommand.HomeReachStateDone {
			return command.GetWorkingDirectory()
		}
		return ""
	default:
		return ""
	}
}

func insideFolder(root, directory string) bool {
	relative, err := filepath.Rel(root, directory)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// HostSecurityWorkspace is the node's StackKits workspace when it exists as a
// real directory, else "" (the baseline is then judged for an unknown site).
func HostSecurityWorkspace() string {
	path := stackKitWorkspaceRoot()
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !filepath.IsAbs(path) {
		return ""
	}
	return path
}

// hostCapability is one capability the machine itself grants.
type hostCapability struct {
	name string
	// available measures it. release is the installed StackKits version, empty
	// when there is none.
	available func(executor *StackKitExecutor, release string) bool
}

// hostCapabilities is the one list of these capabilities. The Guard measures
// from it, and the unprivileged process passes on exactly its names
// (HostCapabilityNames).
var hostCapabilities = []hostCapability{
	// The Guard host operations run in the Guard itself and need no release.
	{stackkitcommand.HostInspectCapability, func(*StackKitExecutor, string) bool { return hostInspectAvailable() }},
	{stackkitcommand.HostOperateCapability, func(*StackKitExecutor, string) bool {
		return hostInspectAvailable() && os.Geteuid() == 0 && (installedTool("docker") || installedTool("systemctl"))
	}},
	{stackkitcommand.HostContainerPackagesCapability, func(*StackKitExecutor, string) bool {
		return hostInspectAvailable() && os.Geteuid() == 0 && installedTool("docker") && HostSecurityWorkspace() != ""
	}},
	// The system journal of any unit is readable for root only.
	{stackkitcommand.HostUnitJournalCapability, func(*StackKitExecutor, string) bool {
		return hostInspectAvailable() && os.Geteuid() == 0 && installedTool("systemctl") && installedTool("journalctl")
	}},
	// Only the split Guard's executor, whose own admission binds the command to
	// this server, prepares a container runtime.
	{stackkitcommand.HostRuntimePrepareCapability, func(*StackKitExecutor, string) bool {
		return runtimePreparationAvailable()
	}},
	{stackkitcommand.HostUnitNamesCapability, func(*StackKitExecutor, string) bool {
		return hostInspectAvailable() && os.Geteuid() == 0 && installedTool("systemctl")
	}},
	// The home network move commands act on the workspace and need no root.
	{stackkitcommand.NetworkCapability, func(_ *StackKitExecutor, release string) bool {
		return stackkitcommand.ReleaseAtLeast(release, stackkitcommand.MinNetworkRelease)
	}},
	// The agent link pins a public key in the identity workspace; it needs the
	// release that ships `stackkit identity agent-link`, not root.
	{stackkitcommand.AgentLinkCapability, func(_ *StackKitExecutor, release string) bool {
		return stackkitcommand.ReleaseAtLeast(release, stackkitcommand.MinAgentLinkRelease)
	}},
	{stackkitcommand.AgentLinkAttemptCapability, func(executor *StackKitExecutor, release string) bool {
		return stackkitcommand.ReleaseAtLeast(release, stackkitcommand.MinAgentLinkRelease) && executor.agentLinkAttemptsSupported(release)
	}},
	{stackkitcommand.DrivesCapability, func(executor *StackKitExecutor, release string) bool {
		return release != "" && runtime.GOOS == "linux" && os.Geteuid() == 0 && HostSecurityWorkspace() != "" && executor.drivesSupported(release)
	}},
	// The way in runs a container and its token file belongs to that container's
	// account, so the address needs root and Docker comes with the home.
	{stackkitcommand.HomeAddressCapability, func(_ *StackKitExecutor, release string) bool {
		return release != "" && runtime.GOOS == "linux" && os.Geteuid() == 0 && HostSecurityWorkspace() != ""
	}},
	// The same, by a Guard that knows the personal server addresses of phone apps.
	{stackkitcommand.HomeAddressAppHostsCapability, func(_ *StackKitExecutor, release string) bool {
		return release != "" && runtime.GOOS == "linux" && os.Geteuid() == 0 && HostSecurityWorkspace() != ""
	}},
	// Changing the home's address stops and starts its containers and its way in.
	{stackkitcommand.HomeReachCapability, func(_ *StackKitExecutor, release string) bool {
		return stackkitcommand.ReleaseAtLeast(release, stackkitcommand.MinHomeReachRelease) && runtime.GOOS == "linux" && os.Geteuid() == 0 && HostSecurityWorkspace() != ""
	}},
	{stackkitcommand.OwnerRecoveryCapability, func(_ *StackKitExecutor, release string) bool {
		return stackkitcommand.OwnerRecoverySupported(release)
	}},
	// Host maintenance: the process is root, NoNewPrivileges is off (apt and
	// the reboot guard need setuid helpers and systemd-run), and the pinned
	// StackKits release ships the host commands. The installer's
	// homelab-agent.service runs the HTTPS agent as root with
	// NoNewPrivileges=no; the hardened packaging/homelab-agent.service runs as
	// User=homelab with NoNewPrivileges=yes and therefore never advertises it.
	{stackkitcommand.HostMaintenanceCapability, func(_ *StackKitExecutor, release string) bool {
		return hostMaintenancePrivileged() && stackkitcommand.ReleaseAtLeast(release, minHostMaintenanceStackKitsVersion)
	}},
}

// HostCapabilityNames names every capability HostMaintenanceCapabilities can report.
func HostCapabilityNames() []string {
	names := make([]string, len(hostCapabilities))
	for i, capability := range hostCapabilities {
		names[i] = capability.name
	}
	return names
}

// HostMaintenanceCapabilities returns what this process may do on its machine.
func (executor *StackKitExecutor) HostMaintenanceCapabilities() []string {
	release := executor.installedReleaseVersion()
	var capabilities []string
	for _, capability := range hostCapabilities {
		if capability.available(executor, release) {
			capabilities = append(capabilities, capability.name)
		}
	}
	return capabilities
}

// InstalledReleaseVersion is the pinned StackKits version, or "" without one.
func (executor *StackKitExecutor) InstalledReleaseVersion() string {
	return executor.installedReleaseVersion()
}

// installedReleaseVersion is the pinned StackKits version, or "" when no
// release is installed or its pin cannot be read.
func (executor *StackKitExecutor) installedReleaseVersion() string {
	if !executor.Available() {
		return ""
	}
	pin, err := stackkitrelease.LoadPin(executor.pinPath)
	version := pin.Version
	if errors.Is(err, stackkitrelease.ErrPreRenamePublicPin) {
		ctx, cancel := context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
		defer cancel()
		release, resolveErr := executor.resolveInstalledRelease(ctx)
		err = resolveErr
		version = release.Receipt().Version
	}
	if err != nil {
		return ""
	}
	return version
}

func hostMaintenancePrivileged() bool {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return false
	}
	noNewPrivs, ok := processNoNewPrivs("/proc/self/status")
	return ok && !noNewPrivs
}

// processNoNewPrivs reads the NoNewPrivs flag from a /proc status file.
func processNoNewPrivs(path string) (bool, bool) {
	file, err := os.Open(path) // #nosec G304 -- fixed procfs path.
	if err != nil {
		return false, false
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		value, found := strings.CutPrefix(scanner.Text(), "NoNewPrivs:")
		if found {
			return strings.TrimSpace(value) != "0", true
		}
	}
	return false, false
}
