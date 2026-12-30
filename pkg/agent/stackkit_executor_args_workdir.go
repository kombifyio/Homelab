package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func stackKitOwnerRecoveryArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, err
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP:
		return []string{"break-glass", "setup", "--owner-approve", "--seal-to=" + command.OwnerRecoveryEnvelopeKey,
			"--attempt-id=" + command.OwnerRecoveryAttemptId, "--backup-target-if-bound", "--json"}, nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE:
		return []string{"break-glass", "write", "--backup-target-if-bound", "--json"}, nil
	}
	args := []string{"break-glass", "acknowledge", "--owner-approve", "--json"}
	if command.OwnerRecoverySetupId != "" {
		args = append(args, "--setup-id="+command.OwnerRecoverySetupId, "--confirmation-file=-")
	}
	return args, nil
}

func stackKitInitArgs(command *agentpb.StackKitCommand) ([]string, error) {
	kit := strings.TrimSpace(command.Stackkit)
	if kit != "basement-kit" && kit != "cloud-kit" && kit != "modern-homelab" {
		return nil, fmt.Errorf("StackKit init requires a supported StackKit")
	}
	name := strings.TrimSpace(command.StackName)
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, `/\\`) {
		return nil, fmt.Errorf("StackKit init stack_name is invalid")
	}
	expectedHash := strings.TrimSpace(command.ExpectedSpecHash)
	if expectedHash != "" && !stackKitExpectedSpecHashPattern.MatchString(expectedHash) {
		return nil, fmt.Errorf("StackKit init expected_spec_hash is invalid")
	}
	if err := stackkitcommand.ValidateInitCandidate(command.CandidateSpecJson, kit, name); err != nil {
		return nil, err
	}
	args := []string{"init", kit, "--candidate-spec=-", "--owner-source=local", "--non-interactive"}
	if expectedHash != "" {
		args = append(args, "--expected-spec-hash", expectedHash)
	}
	// A fresh node has no Owner custody yet, and StackKits refuses a local
	// Owner without a real email. A node that already holds custody keeps its
	// established identity when the email is omitted.
	if email := command.OwnerEmail; email != "" {
		if !stackkitcommand.ValidOwnerEmail(email) {
			return nil, fmt.Errorf("StackKit init owner_email is invalid")
		}
		args = append(args, "--owner-email", email)
	}
	return args, nil
}

func stackKitAddressBindArgs(command *agentpb.StackKitCommand) ([]string, error) {
	prefix := strings.TrimSpace(command.AddressPrefix)
	if !stackKitAddressPrefixPattern.MatchString(prefix) {
		return nil, fmt.Errorf("StackKit address prefix is invalid")
	}
	boundSpecPath, err := cleanStackKitRelativePath(command.BoundSpecPath, "", "bound_spec_path")
	if err != nil || boundSpecPath == "" {
		return nil, fmt.Errorf("StackKit bound_spec_path is invalid")
	}
	return []string{"address", "bind", "--prefix", prefix, "--output", filepath.ToSlash(boundSpecPath)}, nil
}

func stackKitGenerateArgs(command *agentpb.StackKitCommand) ([]string, error) {
	output, err := cleanStackKitRelativePath(command.OutputDirectory, "deploy", "output_directory")
	if err != nil {
		return nil, err
	}
	return []string{"generate", "--output", filepath.ToSlash(output)}, nil
}

func stackKitApplyArgs(command *agentpb.StackKitCommand) ([]string, error) {
	siteRef := strings.TrimSpace(command.LocalSiteRef)
	nodeRef := strings.TrimSpace(command.LocalNodeRef)
	channelRef := strings.TrimSpace(command.LocalExecutionChannelRef)
	if siteRef == "" || nodeRef == "" || channelRef == "" {
		return nil, fmt.Errorf("StackKit apply requires local Site, node, and execution-channel references")
	}
	expectedPlanHash := strings.TrimSpace(command.ExpectedPlanHash)
	if !stackKitExpectedSpecHashPattern.MatchString(expectedPlanHash) {
		return nil, fmt.Errorf("StackKit apply expected_plan_hash is required and must be a lowercase sha256:<64-hex> digest")
	}
	return []string{
		"apply",
		"--auto-approve",
		"--json",
		"--expected-plan-hash", expectedPlanHash,
		"--local-site", siteRef,
		"--local-node", nodeRef,
		"--local-execution-channel", channelRef,
	}, nil
}

func stackKitVerifyArgs(command *agentpb.StackKitCommand) ([]string, error) {
	args := []string{"verify", "--json"}
	if command.ExpectedPlanHash != "" {
		args = append(args, "--expected-plan-hash", command.ExpectedPlanHash)
	}
	hashArgs, err := stackKitRILPrimitiveHashArgs(command)
	if err != nil {
		return nil, err
	}
	args = append(args, hashArgs...)
	if command.Offline {
		args = append(args, "--offline")
	}
	return args, nil
}

func stackKitUpgradeArgs(command *agentpb.StackKitCommand) ([]string, error) {
	target := strings.TrimSpace(command.TargetRelease)
	if target == "" {
		target = "latest"
	}
	if !stackKitTargetReleasePattern.MatchString(target) {
		return nil, fmt.Errorf("StackKit upgrade target_release is invalid")
	}
	// A verified RIL proof is the approval of the governed update: its
	// equipment-answered receipt binds this exact service and target release.
	if !command.DryRun && !command.OwnerApproved && command.RilExecutionProof == nil {
		return nil, fmt.Errorf("StackKit upgrade requires explicit Owner approval")
	}
	args := []string{"upgrade", "--to", target, "--json"}
	if command.DryRun {
		args = append(args, "--dry-run")
	} else if command.Release != nil &&
		stackkitcommand.ReleaseAtLeast(command.Release.Version, stackkitcommand.MinUpgradeOwnerApprovalRelease) {
		args = append(args, "--owner-approve")
	}
	hashArgs, err := stackKitRILPrimitiveHashArgs(command)
	if err != nil {
		return nil, err
	}
	return append(args, hashArgs...), nil
}

// requireInstalledRestartRelease measures the guarantees of a governed restart
// in the executable that is about to run it: it checks the applied plan,
// declares exactly the approved restart contract and respects a recorded stop.
// The installed release can be older than the one Homelab runs.
func requireInstalledRestartRelease(command *agentpb.StackKitCommand, release stackkitrelease.Release) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART || command.RilExecutionProof == nil {
		return nil
	}
	profile, hash, err := nodeproof.PrimitiveContract(command)
	if err != nil {
		return err
	}
	if !release.ManagedRestartSupported() || release.RILPrimitiveHash(profile.ID) != hash {
		return fmt.Errorf("the installed StackKits release %s does not qualify for this restart", release.Receipt().Version)
	}
	return nil
}

// stackKitRILPrimitiveHashArgs passes the pinned CLI the contract hash of the
// proof's own primitive, only for that primitive's Guard operation; the CLI
// refuses unless its embedded hash for that primitive is equal. The proof was
// authenticated by nodeproof.Verify before arguments are built. A command
// without a proof gets no argument.
func stackKitRILPrimitiveHashArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if command.RilExecutionProof == nil {
		return nil, nil
	}
	_, hash, err := nodeproof.PrimitiveContract(command)
	if err != nil {
		return nil, err
	}
	return []string{"--expected-ril-primitive-hash", hash}, nil
}

func stackKitServiceMutationArgs(command *agentpb.StackKitCommand) ([]string, error) {
	// A verified start-service, stop-service or restart-service proof is the
	// approval of the governed service mutation.
	if !command.OwnerApproved && command.RilExecutionProof == nil {
		return nil, fmt.Errorf("StackKit service mutation requires explicit Owner approval")
	}
	serviceKey := strings.TrimSpace(command.ServiceKey)
	if !stackKitServiceKeyPattern.MatchString(serviceKey) {
		return nil, fmt.Errorf("StackKit service_key is invalid")
	}
	action := strings.TrimPrefix(strings.ToLower(command.Operation.String()), "stackkit_operation_service_")
	args := []string{"service", action, serviceKey, "--json", "--owner-approve"}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART && command.ExpectedPlanHash != "" {
		if !stackKitExpectedSpecHashPattern.MatchString(command.ExpectedPlanHash) {
			return nil, fmt.Errorf("StackKit service restart expected_plan_hash is invalid")
		}
		args = append(args, "--expected-plan-hash", command.ExpectedPlanHash)
	}
	hashArgs, err := stackKitRILPrimitiveHashArgs(command)
	if err != nil {
		return nil, err
	}
	return append(args, hashArgs...), nil
}

func stackKitServiceLogsArgs(command *agentpb.StackKitCommand) ([]string, error) {
	serviceKey := strings.TrimSpace(command.ServiceKey)
	if !stackKitServiceKeyPattern.MatchString(serviceKey) {
		return nil, fmt.Errorf("StackKit service_key is invalid")
	}
	tail := command.LogTail
	if tail == 0 {
		tail = 100
	}
	if tail < 1 || tail > 200 {
		return nil, fmt.Errorf("StackKit service log_tail must be between 1 and 200")
	}
	args := []string{"service", "logs", serviceKey, "--tail", fmt.Sprint(tail), "--json"}
	if cursor := strings.TrimSpace(command.LogCursor); cursor != "" {
		args = append(args, "--cursor", cursor)
	}
	return args, nil
}

func stackKitServicePilotLogSeedArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if !command.OwnerApproved {
		return nil, fmt.Errorf("StackKit service pilot log seed requires explicit Owner approval")
	}
	serviceKey := strings.TrimSpace(command.ServiceKey)
	if !stackKitServiceKeyPattern.MatchString(serviceKey) {
		return nil, fmt.Errorf("StackKit service_key is invalid")
	}
	if !stackkitcommand.ValidPilotSeedID(command.PilotSeedId) {
		return nil, fmt.Errorf("StackKit pilot_seed_id is invalid")
	}
	return []string{"service", "pilot-log-seed", serviceKey, "--seed-id", command.PilotSeedId, "--owner-approve", "--json"}, nil
}

func stackKitServicePilotLogClearArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if !command.OwnerApproved {
		return nil, fmt.Errorf("StackKit service pilot log clear requires explicit Owner approval")
	}
	serviceKey := strings.TrimSpace(command.ServiceKey)
	if !stackKitServiceKeyPattern.MatchString(serviceKey) {
		return nil, fmt.Errorf("StackKit service_key is invalid")
	}
	return []string{"service", "pilot-log-clear", serviceKey, "--owner-approve", "--json"}, nil
}

func stackKitRemoveArgs(command *agentpb.StackKitCommand) ([]string, error) {
	if !command.OwnerApproved {
		return nil, fmt.Errorf("StackKit remove requires explicit Owner approval")
	}
	workloadRef := strings.TrimSpace(command.WorkloadRef)
	if workloadRef == "" || workloadRef != strings.ToLower(workloadRef) {
		return nil, fmt.Errorf("StackKit remove requires one canonical workload_ref")
	}
	siteRef := strings.TrimSpace(command.LocalSiteRef)
	nodeRef := strings.TrimSpace(command.LocalNodeRef)
	channelRef := strings.TrimSpace(command.LocalExecutionChannelRef)
	if siteRef == "" || nodeRef == "" || channelRef == "" {
		return nil, fmt.Errorf("StackKit remove requires local Site, node, and execution-channel references")
	}
	return []string{
		"remove", "--auto-approve", "--terminal-evidence-json", "--workload", workloadRef,
		"--local-site", siteRef, "--local-node", nodeRef, "--local-execution-channel", channelRef,
	}, nil
}

func requireMatchingStackKitRelease(expected *agentpb.StackKitReleasePin, actual stackkitrelease.Receipt) error {
	if expected == nil {
		return fmt.Errorf("StackKit command release pin is required")
	}
	if strings.TrimSpace(expected.Version) != actual.Version ||
		strings.TrimSpace(expected.PlatformOs) != actual.Platform.OS ||
		strings.TrimSpace(expected.PlatformArch) != actual.Platform.Arch ||
		strings.TrimSpace(expected.ArchiveSha256) != actual.ArchiveSHA256 ||
		strings.TrimSpace(expected.ReleaseIndexSha256) != actual.IndexSHA256 {
		return fmt.Errorf("StackKit command release does not match the locally verified release")
	}
	return nil
}

func cleanStackKitWorkDir(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("StackKit working_directory is required")
	}
	absolute, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("resolve StackKit working_directory: %w", err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return "", fmt.Errorf("inspect StackKit working_directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("StackKit working_directory must be a real directory")
	}
	return absolute, nil
}

// confineStackKitWorkDir admits a command's working_directory only when it is
// the node's StackKits workspace or a real directory below it. The executor
// runs as root, so a control-plane command must not be able to point it at an
// arbitrary directory, and no component below the workspace may be a symlink
// that could redirect the later .stackkit writes elsewhere. The workspace root
// is operator configuration (HOMELAB_STACKKIT_WORKSPACE, default
// /opt/stackkit) and trusted as given, or the folder of a home the public
// installer left on this server, which requireSafeFolder checked on this node.
func confineStackKitWorkDir(path string) (string, error) {
	absolute, err := cleanStackKitWorkDir(path)
	if err != nil {
		return "", err
	}
	root, err := filepath.Abs(filepath.Clean(commandWorkspaceRoot(absolute)))
	if err != nil {
		return "", fmt.Errorf("resolve StackKits workspace root: %w", err)
	}
	relative, err := filepath.Rel(root, absolute)
	if err != nil || !insideFolder(root, absolute) {
		return "", fmt.Errorf("StackKit working_directory must be inside the StackKits workspace")
	}
	current := root
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		if part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("inspect StackKit working_directory: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("StackKit working_directory must not pass through a symlink or non-directory")
		}
	}
	return current, nil
}

// requireStackKitStateDir refuses a .stackkit entry that is a symlink or a
// non-directory, so the root-owned inventory and trust-bundle writes stay in
// the confined workspace. A missing entry is created by the caller.
func requireStackKitStateDir(workDir string) error {
	info, err := os.Lstat(filepath.Join(workDir, ".stackkit"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect StackKits state directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("StackKits state directory must be a real directory")
	}
	return nil
}

func cleanStackKitRelativePath(value, fallback, field string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = fallback
	}
	if value == "" {
		return "", nil
	}
	if filepath.IsAbs(value) {
		return "", fmt.Errorf("StackKit %s must be relative to working_directory", field)
	}
	clean := filepath.Clean(value)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("StackKit %s escapes working_directory", field)
	}
	return clean, nil
}
