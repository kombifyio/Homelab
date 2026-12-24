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

// stackKitRefreshesOperationsDigest reports the removals. They run against the
// setup the server already has and carry no Inventory from Core, so after a
// Guard update the Inventory still names the digest of the previous operations
// executable and the removal is refused. Every other command either brings a
// fresh Inventory or must read the one its plan was generated from unchanged.
func stackKitRefreshesOperationsDigest(command *agentpb.StackKitCommand) bool {
	if command == nil || len(command.InventoryJson) != 0 {
		return false
	}
	return command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE ||
		command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF &&
			command.HandoffStep == stackkitcommand.HandoffMemberWorkloadRemove
}

// refreshOperationsExecutableDigest updates only
// executionChannels.*.operationsProcess.executableSha256 in the workspace's
// .stackkit/inventory.json, and only for channels whose executable is exactly
// this Guard's managed OperationsPath. Nothing else in the document changes,
// and no file write happens when the digest already matches.
func (executor *StackKitExecutor) refreshOperationsExecutableDigest(workDir string) error {
	if executor == nil {
		return nil
	}
	opsPath := strings.TrimSpace(executor.operationsPath)
	if opsPath == "" || !filepath.IsAbs(opsPath) {
		return nil
	}
	opsPath = filepath.Clean(opsPath)
	raw, err := nodehome.ReadFile(workDir, ".stackkit/inventory.json", maxStackKitInventoryBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read StackKits Inventory to refresh operations executable digest: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var inventory map[string]any
	if err := decoder.Decode(&inventory); err != nil {
		return fmt.Errorf("decode StackKits Inventory to refresh operations executable digest: %w", err)
	}
	channels, _ := inventory["executionChannels"].(map[string]any)
	if len(channels) == 0 {
		return nil
	}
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
		return nil
	}
	digest, err := digestManagedOperationsExecutable(opsPath)
	if err != nil {
		return fmt.Errorf("verify Guard operations executable before refreshing Inventory: %w", err)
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
		return nil
	}
	encoded, err := json.Marshal(inventory)
	if err != nil {
		return fmt.Errorf("encode StackKits Inventory after refreshing operations executable digest: %w", err)
	}
	encoded = append(encoded, '\n')
	if err := publishStackKitStateFile(workDir, ".stackkit/inventory.json", encoded); err != nil {
		return fmt.Errorf("publish StackKits Inventory with refreshed operations executable digest: %w", err)
	}
	return nil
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
