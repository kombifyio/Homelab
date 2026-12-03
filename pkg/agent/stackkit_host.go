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

// defaultHostSecurityWorkspace is where a Homelab-managed node keeps its
// StackKits workspace; the kit it holds decides which site expectations apply.
const defaultHostSecurityWorkspace = "/opt/stackkit"

// stackKitWorkspaceRoot is the directory every StackKit command's
// working_directory must stay inside.
func stackKitWorkspaceRoot() string {
	if path := strings.TrimSpace(os.Getenv(hostSecurityWorkspaceEnv)); path != "" {
		return path
	}
	return defaultHostSecurityWorkspace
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

// HostMaintenanceCapabilities returns the host maintenance capability when
// this agent can run it: the process is root, NoNewPrivileges is off (apt and
// the reboot guard need setuid helpers and systemd-run), and the pinned
// StackKits release ships the host commands. The installer's
// homelab-agent.service runs the HTTPS agent as root with
// NoNewPrivileges=no; the hardened packaging/homelab-agent.service runs as
// User=homelab with NoNewPrivileges=yes and therefore never advertises it.
func (executor *StackKitExecutor) HostMaintenanceCapabilities() []string {
	// The Guard host operations run in the Guard itself and need no release.
	capabilities := hostOperationCapabilities()
	if !executor.Available() {
		return capabilities
	}
	pin, err := stackkitrelease.LoadPin(executor.pinPath)
	version := pin.Version
	if errors.Is(err, stackkitrelease.ErrPreRenamePublicPin) {
		ctx, cancel := context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
		release, resolveErr := executor.resolveInstalledRelease(ctx)
		cancel()
		err = resolveErr
		version = release.Receipt().Version
	}
	if err != nil {
		return capabilities
	}
	// The home network move commands act on the workspace and need no root.
	if stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinNetworkRelease) {
		capabilities = append(capabilities, stackkitcommand.NetworkCapability)
	}
	// The agent link pins a public key in the identity workspace; it needs the
	// release that ships `stackkit identity agent-link`, not root.
	if stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinAgentLinkRelease) {
		capabilities = append(capabilities, stackkitcommand.AgentLinkCapability)
	}
	if hostMaintenancePrivileged() && stackkitcommand.ReleaseAtLeast(version, minHostMaintenanceStackKitsVersion) {
		capabilities = append(capabilities, stackkitcommand.HostMaintenanceCapability)
	}
	return capabilities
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
