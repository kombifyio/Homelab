package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// maxStackKitChangeSetRecordBytes bounds the stored change-set record the
// Agent digests after a create.
const maxStackKitChangeSetRecordBytes = 16 << 20

// stackKitAdvancedOperationArgs renders an Advanced operation's argv from the
// stackkit.advanced-operations/v1 catalog of the exact pinned release. The
// capability, and a candidate StackSpec when Core sent one, are written to
// 0600 files inside the workspace's .stackkit directory; the caller removes
// the returned files after the command. No flag is hand-written here.
func stackKitAdvancedOperationArgs(release stackkitrelease.Release, workDir, specPath string, command *agentpb.StackKitCommand) ([]string, []string, error) {
	operation := stackkitcommand.AdvancedCommandOperation(command)
	catalog, err := release.AdvancedOperations()
	if err != nil {
		return nil, nil, err
	}
	if dispatchErr := catalog.Dispatchable(operation); dispatchErr != nil {
		return nil, nil, dispatchErr
	}
	// The restore test of a Cloud server runs on Home's approval instead.
	authority, authorityName := command.AdvancedCapability, "capabilityFile"
	if stackkitcommand.IsMemberRestoreDrill(command) {
		authority, authorityName = command.HandoffDocument, stackkitcommand.MemberRestoreDrillPlaceholder
	}
	if len(authority) == 0 || len(authority) > stackkitcommand.MaxAdvancedCapabilityBytes {
		return nil, nil, fmt.Errorf("StackKit %s requires one bounded capability", operation)
	}
	var files []string
	fail := func(err error) ([]string, []string, error) {
		removeStackKitTempFiles(files)
		return nil, nil, err
	}
	authorityPath, err := writeStackKitPrivateFile(workDir, ".homelab-capability-*.json", authority)
	if err != nil {
		return fail(fmt.Errorf("write Advanced capability: %w", err))
	}
	files = append(files, authorityPath)
	values := map[string]string{
		authorityName:       relativeStackKitPath(workDir, authorityPath),
		"candidateSpecFile": filepath.ToSlash(specPath),
		"changeSetId":       strings.TrimSpace(command.ChangeSetId),
		"changeSetSha256":   strings.TrimSpace(command.ChangeSetSha256),
		"targetRef":         strings.TrimSpace(command.RollbackTargetRef),
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL {
		values["anchorId"] = strings.TrimSpace(command.SnapshotAnchorId)
		values["operationId"] = strings.TrimSpace(command.CommandId)
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST:
		values["hostsCsv"] = strings.Join(command.OriginHosts, ",")
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL:
		// The certificate is public data; the key never leaves the node.
		certificatePath, writeErr := writeStackKitPrivateFile(workDir, ".homelab-origin-certificate-*.pem", command.OriginCertificatePem)
		if writeErr != nil {
			return fail(fmt.Errorf("write origin certificate: %w", writeErr))
		}
		files = append(files, certificatePath)
		values["certificateFile"] = relativeStackKitPath(workDir, certificatePath)
	}
	if len(command.CandidateSpecJson) > 0 {
		candidatePath, writeErr := writeStackKitPrivateFile(workDir, ".homelab-candidate-*.json", command.CandidateSpecJson)
		if writeErr != nil {
			return fail(fmt.Errorf("write Advanced candidate StackSpec: %w", writeErr))
		}
		files = append(files, candidatePath)
		values["candidateSpecFile"] = relativeStackKitPath(workDir, candidatePath)
	}
	argv, err := catalog.RenderArgv(operation, values)
	if err != nil {
		return fail(err)
	}
	return argv, files, nil
}

// writeStackKitPrivateFile writes data to a new 0600 file below
// <workDir>/.stackkit and returns its absolute path.
func writeStackKitPrivateFile(workDir, pattern string, data []byte) (string, error) {
	directory := filepath.Join(workDir, ".stackkit")
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(directory, pattern)
	if err != nil {
		return "", err
	}
	name := file.Name()
	if err := file.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		_ = file.Close()
		_ = os.Remove(name)
		return "", err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func relativeStackKitPath(workDir, path string) string {
	relative, err := filepath.Rel(workDir, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(relative)
}

func removeStackKitTempFiles(files []string) {
	for _, file := range files {
		_ = os.Remove(file)
	}
}

// stackKitChangeSetRecordDigest returns the sha256 of the stored change-set
// record a successful create names in data.path, which apply and Advanced
// reconcile pin with --expect-sha256.
func stackKitChangeSetRecordDigest(workDir string, commandResult []byte) (string, error) {
	var envelope struct {
		Data struct {
			Path string `json:"path"`
		} `json:"data"`
	}
	if err := json.Unmarshal(commandResult, &envelope); err != nil {
		return "", fmt.Errorf("decode StackKits change-set create result: %w", err)
	}
	relative, err := cleanStackKitRelativePath(envelope.Data.Path, "", "change-set path")
	if err != nil || relative == "" {
		return "", fmt.Errorf("StackKits change-set create result names no workspace record")
	}
	path := filepath.Join(workDir, relative)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxStackKitChangeSetRecordBytes {
		return "", fmt.Errorf("StackKits change-set record must be a bounded regular file")
	}
	file, err := os.Open(path) // #nosec G304 -- path is confined to the validated StackKit workspace.
	if err != nil {
		return "", fmt.Errorf("open StackKits change-set record: %w", err)
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	if _, err := io.Copy(digest, io.LimitReader(file, maxStackKitChangeSetRecordBytes+1)); err != nil {
		return "", fmt.Errorf("digest StackKits change-set record: %w", err)
	}
	return "sha256:" + hex.EncodeToString(digest.Sum(nil)), nil
}
