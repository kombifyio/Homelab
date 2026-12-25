package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// WithOperationsPath returns a separate executor bound to the privileged
// operations executable path this Guard manages. An empty path disables
// operations digest refresh.
func (executor *StackKitExecutor) WithOperationsPath(path string) *StackKitExecutor {
	return &StackKitExecutor{
		pinPath: executor.pinPath, cacheRoot: executor.cacheRoot,
		preinstalledManifestPath: executor.preinstalledManifestPath, silenceLimit: executor.silenceLimit,
		commandDir:         executor.commandDir,
		operationsPath:     strings.TrimSpace(path),
		candidateAdmission: executor.candidateAdmission, automaticAdmission: executor.automaticAdmission,
	}
}

// lastFixedOperationsDigestRelease is the last StackKits release that knows only
// the operations executable its plan was generated with: Backup, Plan and Apply
// refuse a home whose Inventory names a newer one, and an upgrade or a return
// runs with the digest from before the Guard's update. Later releases take the
// digest from the workspace Inventory and keep the plan.
const lastFixedOperationsDigestRelease = "v0.70.14"

var errStaleOperationsDigest = errors.New("the server's StackKits command is too old for this update, because the Homelab Guard on the server was updated since the last one; nothing was changed. Homelab installs a newer command with a later StackKits release; start the update again then")

// stackKitReadsCurrentOperationsDigest reports whether the release accepts a
// workspace Inventory whose operations executable is newer than the plan.
func stackKitReadsCurrentOperationsDigest(release string) bool {
	release = "v" + strings.TrimPrefix(strings.TrimSpace(release), "v")
	return semver.IsValid(release) && semver.Compare(release, lastFixedOperationsDigestRelease) > 0
}

// settleOperationsDigest brings the operations executable digest in the
// workspace Inventory up to this Guard before the pinned release runs command.
// Every update of the Guard replaces that executable, and StackKits refuses to
// bind one the Inventory does not name.
//
// It holds for every operation on a workspace, whatever it is: an operation
// that only reads leaves the home with the digest the next one needs. Left out
// are the two that install an Inventory of their own (InventoryJson, and the
// admitted one of a member's join, which refuses any other), and the check of
// the home's address, which runs nothing. Host operations have no workspace.
func (executor *StackKitExecutor) settleOperationsDigest(workDir, release string, command *agentpb.StackKitCommand) error {
	if command == nil || len(command.InventoryJson) != 0 || command.HomeReach == stackkitcommand.HomeReachCheck ||
		command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF &&
			command.HandoffStep == stackkitcommand.HandoffMemberJoin {
		return nil
	}
	if stackKitReadsCurrentOperationsDigest(release) || stackKitRefreshesFixedOperationsDigest(command) {
		return executor.refreshOperationsExecutableDigest(workDir)
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE || command.DryRun {
		return nil
	}
	resume, err := approvedStackKitUpgradeResume(workDir, command)
	if err != nil {
		return err
	}
	if resume.forward != nil && stackKitReadsCurrentOperationsDigest(resume.release) {
		// The newer release generates and applies from the refreshed Inventory.
		return executor.refreshOperationsExecutableDigest(workDir)
	}
	refreshed, err := executor.inventoryWithCurrentOperationsDigest(workDir)
	if err != nil {
		return err
	}
	if refreshed != nil {
		// Its Apply, or the one of the return, would be refused after the
		// applications were stopped for it, and leave the home unfinished.
		return errStaleOperationsDigest
	}
	return nil
}

// stackKitRefreshesFixedOperationsDigest reports the operations that run with a
// refreshed digest on every release: the removals read past the plan's one, and
// the change of the home's address generates its setup anew.
func stackKitRefreshesFixedOperationsDigest(command *agentpb.StackKitCommand) bool {
	return stackkitcommand.IsHomeReachOperation(command.Operation) ||
		command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE ||
		command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF &&
			command.HandoffStep == stackkitcommand.HandoffMemberWorkloadRemove
}

// OperationsPath is the privileged operations executable this Guard manages, or
// empty.
func (executor *StackKitExecutor) OperationsPath() string {
	if executor == nil {
		return ""
	}
	return executor.operationsPath
}

// RefreshHomeOperationsDigest brings the digest in the home at workDir up to
// this Guard without a StackKits command, for what runs there on its own, such
// as the backup timer. Only a release that keeps the plan for it gets that
// (stackKitReadsCurrentOperationsDigest). hold must keep StackKits commands off
// the home until its release; it is asked only when there is something to write.
func (executor *StackKitExecutor) RefreshHomeOperationsDigest(workDir string, hold func() (release func(), err error)) error {
	if executor.OperationsPath() == "" || !stackKitReadsCurrentOperationsDigest(executor.InstalledReleaseVersion()) {
		return nil
	}
	if refreshed, err := executor.inventoryWithCurrentOperationsDigest(workDir); err != nil || refreshed == nil {
		return err
	}
	release, err := hold()
	if err != nil {
		return err
	}
	defer release()
	return executor.refreshOperationsExecutableDigest(workDir)
}

// refreshOperationsExecutableDigest updates only
// executionChannels.*.operationsProcess.executableSha256 in the workspace's
// .stackkit/inventory.json, and only for channels whose executable is exactly
// this Guard's managed OperationsPath. Nothing else in the document changes,
// and no file write happens when the digest already matches. The file stays the
// one of the account the home's folder belongs to.
func (executor *StackKitExecutor) refreshOperationsExecutableDigest(workDir string) error {
	refreshed, err := executor.inventoryWithCurrentOperationsDigest(workDir)
	if err != nil || refreshed == nil {
		return err
	}
	if err := publishStackKitStateFile(workDir, ".stackkit/inventory.json", refreshed); err != nil {
		return fmt.Errorf("publish StackKits Inventory with refreshed operations executable digest: %w", err)
	}
	returnHomeToOwner(workDir)
	return nil
}

// inventoryWithCurrentOperationsDigest returns the workspace Inventory with the
// digest of this Guard's operations executable, or nil when it already names
// that one or no channel uses it.
func (executor *StackKitExecutor) inventoryWithCurrentOperationsDigest(workDir string) ([]byte, error) {
	if executor == nil {
		return nil, nil
	}
	opsPath := strings.TrimSpace(executor.operationsPath)
	if opsPath == "" || !filepath.IsAbs(opsPath) {
		return nil, nil
	}
	opsPath = filepath.Clean(opsPath)
	raw, err := nodehome.ReadFile(workDir, ".stackkit/inventory.json", maxStackKitInventoryBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read StackKits Inventory to refresh operations executable digest: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var inventory map[string]any
	if err := decoder.Decode(&inventory); err != nil {
		return nil, fmt.Errorf("decode StackKits Inventory to refresh operations executable digest: %w", err)
	}
	channels, _ := inventory["executionChannels"].(map[string]any)
	var matched []map[string]any
	for _, entry := range channels {
		channel, _ := entry.(map[string]any)
		proc, _ := channel["operationsProcess"].(map[string]any)
		executable, _ := proc["executable"].(string)
		if executable == "" || !filepath.IsAbs(executable) {
			continue
		}
		if filepath.Clean(executable) == opsPath {
			matched = append(matched, proc)
		}
	}
	if len(matched) == 0 {
		return nil, nil
	}
	digest, err := digestManagedOperationsExecutable(opsPath)
	if err != nil {
		return nil, fmt.Errorf("verify Guard operations executable before refreshing Inventory: %w", err)
	}
	changed := false
	for _, proc := range matched {
		current, _ := proc["executableSha256"].(string)
		if current != digest {
			proc["executableSha256"] = digest
			changed = true
		}
	}
	if !changed {
		return nil, nil
	}
	encoded, err := json.Marshal(inventory)
	if err != nil {
		return nil, fmt.Errorf("encode StackKits Inventory after refreshing operations executable digest: %w", err)
	}
	return append(encoded, '\n'), nil
}

func digestManagedOperationsExecutable(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > maxHomelabRuntimeBinaryBytes {
		return "", fmt.Errorf("operations executable must be a bounded regular file")
	}
	if err := requireRootOwnedOperationsExecutable(info); err != nil {
		return "", err
	}
	file, err := os.Open(path) // #nosec G304 -- Guard's own configured operations executable path.
	if err != nil {
		return "", err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", fmt.Errorf("operations executable changed while opening")
	}
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(file, maxHomelabRuntimeBinaryBytes+1))
	if err != nil {
		return "", err
	}
	if written <= 0 || written > maxHomelabRuntimeBinaryBytes {
		return "", fmt.Errorf("operations executable exceeds size limit")
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}
