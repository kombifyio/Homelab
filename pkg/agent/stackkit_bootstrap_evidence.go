package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// RuntimeRoot is the directory the StackKits runtime is installed into.
func (executor *StackKitExecutor) RuntimeRoot() string {
	if executor == nil || !executor.Available() {
		return ""
	}
	return filepath.Dir(filepath.Clean(executor.pinPath))
}

// RuntimePresent reports that the runtime directory holds anything at all: a
// server on which nothing was ever installed has none.
func (executor *StackKitExecutor) RuntimePresent() bool {
	root := executor.RuntimeRoot()
	if root == "" {
		return false
	}
	entries, err := os.ReadDir(root)
	return err == nil && len(entries) != 0
}

// DamagedRuntimeRelease names a damaged runtime for the control plane by the
// release its pin still carries.
func (executor *StackKitExecutor) DamagedRuntimeRelease() string {
	if pin, err := stackkitrelease.LoadPin(executor.pinPath); err == nil {
		return pin.Version
	}
	return StackKitRuntimeDamagedUnknown
}

// InstalledRuntimeBundleDigest returns the digest of the installed StackKits
// bundle, which names the bundle the control plane may answer 304 for.
func (executor *StackKitExecutor) InstalledRuntimeBundleDigest() (string, error) {
	if executor == nil || !executor.Available() {
		return "", fmt.Errorf("StackKits runtime paths are not configured")
	}
	executor.mu.RLock()
	defer executor.mu.RUnlock()
	ctx, cancel := context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
	defer cancel()
	unlock, err := executor.lockRuntime(ctx, false)
	if err != nil {
		return "", err
	}
	defer unlock()
	return readInstalledStackKitBundleDigest(filepath.Dir(filepath.Clean(executor.pinPath)))
}

// ConfirmInstalledRuntime revalidates the installed runtime for convergence.
func (executor *StackKitExecutor) ConfirmInstalledRuntime() (StackKitRuntimeConvergenceResult, error) {
	if executor == nil {
		return StackKitRuntimeConvergenceResult{}, fmt.Errorf("StackKits executor is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
	defer cancel()
	release, err := executor.resolveInstalledRelease(ctx)
	if err != nil {
		return StackKitRuntimeConvergenceResult{}, err
	}
	return convergenceResultFromRelease(release), nil
}

// MigrateInstalledPublicPin validates and atomically forward-rewrites a
// pre-rename public StackKits pin under the runtime lock when present.
func (executor *StackKitExecutor) MigrateInstalledPublicPin(ctx context.Context) error {
	if executor == nil {
		return fmt.Errorf("StackKits executor is required")
	}
	if !executor.Available() {
		return fmt.Errorf("StackKits runtime paths are not configured")
	}
	if _, err := os.Lstat(executor.pinPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	_, err := executor.resolveInstalledRelease(ctx)
	return err
}

func (executor *StackKitExecutor) resolveInstalledRelease(ctx context.Context) (stackkitrelease.Release, error) {
	if executor == nil || !executor.Available() {
		return stackkitrelease.Release{}, fmt.Errorf("StackKits runtime paths are not configured")
	}
	release, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if !errors.Is(err, stackkitrelease.ErrPreRenamePublicPin) {
		return release, err
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), hostSecurityHelpTimeout)
		defer cancel()
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	unlock, lockErr := executor.lockRuntime(ctx, true)
	if lockErr != nil {
		return stackkitrelease.Release{}, lockErr
	}
	defer unlock()
	if migErr := executor.migrateInstalledRuntimePin(); migErr != nil {
		return stackkitrelease.Release{}, migErr
	}
	return executor.releaseCache().ResolvePin(executor.pinPath)
}

func (executor *StackKitExecutor) migrateInstalledRuntimePin() error {
	if err := stackKitTrustedDirectoryPath(filepath.Join(executor.RuntimeRoot(), "bin")); err != nil {
		return err
	}
	if err := stackkitrelease.MigrateInstalledPublicPin(executor.pinPath); err != nil {
		return fmt.Errorf("migrate installed StackKits pin: %w", err)
	}
	return nil
}

func (executor *StackKitExecutor) currentStackKitRuntimeEvidence() (StackKitRuntimeConvergenceResult, error) {
	release, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if err != nil {
		return StackKitRuntimeConvergenceResult{}, err
	}
	return convergenceResultFromRelease(release), nil
}

func convergenceResultFromRelease(release stackkitrelease.Release) StackKitRuntimeConvergenceResult {
	receipt := release.Receipt()
	return StackKitRuntimeConvergenceResult{
		Version: receipt.Version, SHA256: receipt.ArchiveSHA256,
		IndexSHA256: receipt.IndexSHA256, OS: receipt.Platform.OS, Arch: receipt.Platform.Arch,
	}
}

// InstalledStackKitRuntimeBundleDigestAt reads the installer's existing
// root-owned activation marker without acquiring another executor lock. The
// privileged admission loader calls it while its caller holds that lock.
func InstalledStackKitRuntimeBundleDigestAt(targetRoot string) (string, error) {
	return readInstalledStackKitBundleDigest(targetRoot)
}

func readInstalledStackKitBundleDigest(targetRoot string) (string, error) {
	data, err := os.ReadFile(filepath.Join(targetRoot, stackKitRuntimeBundleDigestFile))
	if err != nil {
		return "", err
	}
	if lostRuntimeFile(filepath.Join(targetRoot, stackKitRuntimeBundleDigestFile)) {
		// The marker never reached the disk, so nothing is known to be installed.
		return "", fmt.Errorf("installed StackKits bundle digest is empty: %w", os.ErrNotExist)
	}
	digest := strings.ToLower(strings.TrimSpace(string(data)))
	if _, err := hex.DecodeString(digest); err != nil || len(digest) != sha256.Size*2 {
		// Cut short: as good as no marker, and no reason to stop the repair.
		return "", fmt.Errorf("installed StackKits bundle digest is invalid: %w", os.ErrNotExist)
	}
	return digest, nil
}
