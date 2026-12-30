package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// InstallRuntimeBundle installs a downloaded bundle whose sha256 the caller
// has already established, then revalidates the pinned release.
func (executor *StackKitExecutor) InstallRuntimeBundle(bundlePath, digest string) (StackKitRuntimeConvergenceResult, error) {
	return executor.InstallRuntimeBundleChecked(bundlePath, digest, nil)
}

// InstallRuntimeBundleChecked installs a bundle after check approved its
// extracted tree. The privileged executor uses it to require that the
// executables about to run as root are the ones a signed release names.
func (executor *StackKitExecutor) InstallRuntimeBundleChecked(bundlePath, digest string, check func(stageDir string) error) (StackKitRuntimeConvergenceResult, error) {
	return executor.InstallRuntimeBundleCheckedContext(context.Background(), bundlePath, digest, check)
}

// InstallRuntimeBundleCheckedContext preserves the installed public artifact
// before the verified replacement can remove its runtime tree.
func (executor *StackKitExecutor) InstallRuntimeBundleCheckedContext(ctx context.Context, bundlePath, digest string, check func(stageDir string) error) (StackKitRuntimeConvergenceResult, error) {
	if executor == nil {
		return StackKitRuntimeConvergenceResult{}, fmt.Errorf("StackKits executor is required")
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	if !executor.Available() {
		return StackKitRuntimeConvergenceResult{}, fmt.Errorf("StackKits runtime paths are not configured")
	}
	unlock, err := executor.lockRuntime(ctx, true)
	if err != nil {
		return StackKitRuntimeConvergenceResult{}, err
	}
	defer unlock()
	runtimeRoot := filepath.Dir(filepath.Clean(executor.pinPath))
	prepare := func(stage string) error {
		if check != nil {
			if err := check(stage); err != nil {
				return err
			}
		}
		if err := executor.retainInstalledRelease(ctx, stage, check != nil); err != nil {
			return fmt.Errorf("retain installed StackKits public artifact before replacement: %w", err)
		}
		return ctx.Err()
	}
	// The host commands follow the tree only once it is in place and valid; a
	// link failure rolls the tree back, so the next convergence retries both.
	validate := func() error {
		if err := executor.validate(); err != nil {
			return err
		}
		return executor.linkRuntimeCommands(runtimeRoot)
	}
	if err := installStackKitRuntimeBundleChecked(bundlePath, runtimeRoot, digest, prepare, validate); err != nil {
		return StackKitRuntimeConvergenceResult{}, err
	}
	return executor.currentStackKitRuntimeEvidence()
}

// installStackKitRuntimeBundleChecked extracts the bundle into a staging
// directory, lets check inspect it, and only then activates it.
func installStackKitRuntimeBundleChecked(bundlePath, targetRoot, bundleDigest string, check func(stageDir string) error, validate func() error) error {
	parent := filepath.Dir(targetRoot)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	RemoveAbandonedRuntimeFiles(parent, ".stackkit-stage-*")
	stage, err := os.MkdirTemp(parent, ".stackkit-stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	// The logins an agent uses over SSH start the CLI in this folder under their
	// own accounts. It holds releases of StackKits and no credential.
	if err := os.Chmod(stage, 0o755); err != nil { // #nosec G302 -- see above.
		return err
	}
	file, err := os.Open(bundlePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	for {
		header, nextErr := reader.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return nextErr
		}
		name := filepath.Clean(filepath.FromSlash(header.Name))
		if name == ".stackkit" {
			continue
		}
		prefix := ".stackkit" + string(filepath.Separator)
		if !strings.HasPrefix(name, prefix) {
			return fmt.Errorf("unsafe StackKits bundle path %q", header.Name)
		}
		rel := strings.TrimPrefix(name, prefix)
		if rel == "" || rel == "." || filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("unsafe StackKits bundle path %q", header.Name)
		}
		destination := filepath.Join(stage, rel)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destination, 0755); err != nil {
				return err
			}
		case tar.TypeReg, legacyTarRegularFileType:
			if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
				return err
			}
			mode := header.FileInfo().Mode().Perm() & 0755
			out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, io.LimitReader(reader, header.Size+1))
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			return fmt.Errorf("unsupported StackKits bundle entry %q", header.Name)
		}
	}
	if check != nil {
		if err := check(stage); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(stage, stackKitRuntimeBundleDigestFile), []byte(bundleDigest+"\n"), 0600); err != nil {
		return err
	}
	// The previous tree goes only after this one is really on the disk: a power
	// cut in between must not leave a server with neither.
	if err := syncRuntimeTree(stage); err != nil {
		return err
	}
	backup := targetRoot + ".previous"
	_ = os.RemoveAll(backup)
	if _, err := os.Stat(targetRoot); err == nil {
		if err := os.Rename(targetRoot, backup); err != nil {
			return err
		}
	}
	if err := os.Rename(stage, targetRoot); err != nil {
		_ = os.Rename(backup, targetRoot)
		return err
	}
	if validate != nil {
		if err := validate(); err != nil {
			_ = os.RemoveAll(targetRoot)
			_ = os.Rename(backup, targetRoot)
			return fmt.Errorf("validate installed StackKits runtime: %w", err)
		}
	}
	if err := syncRuntimePath(parent); err != nil {
		return err
	}
	_ = os.RemoveAll(backup)
	return nil
}

// syncRuntimeTree flushes every file and directory below root.
func syncRuntimeTree(root string) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || (!entry.IsDir() && !entry.Type().IsRegular()) {
			return err
		}
		return syncRuntimePath(path)
	})
}

func syncRuntimePath(path string) error {
	if runtime.GOOS == "windows" {
		return nil // Windows flushes only through a writable handle.
	}
	file, err := os.Open(path) // #nosec G304 -- a path below the runtime root the installer wrote.
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := file.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}
