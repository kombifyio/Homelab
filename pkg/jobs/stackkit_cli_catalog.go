package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func cleanRequiredDir(path, label string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("%s is required", label)
	}
	cleaned, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", label, err)
	}
	return cleaned, nil
}

// stackKitSharedSchemaDirs names the shared CUE schema package in preference
// order. StackKits renamed it from `base` to `foundation` (StackKits 300b5e6b);
// the Windows client's bundled catalog ships only `foundation`, while older
// source checkouts still carry `base`.
var stackKitSharedSchemaDirs = []string{"foundation", "base"}

func ensureStackKitCLIWorkspace(workDir, stackKitsDir, stackKit string) error {
	required := []string{stackKit, "modules"}
	shared := ""
	for _, name := range stackKitSharedSchemaDirs {
		if _, err := os.Stat(filepath.Join(stackKitsDir, name)); err == nil {
			shared = name
			break
		}
	}
	if shared == "" {
		return fmt.Errorf("StackKits workspace source %s missing: no shared schema package (%s)",
			stackKitsDir, strings.Join(stackKitSharedSchemaDirs, " or "))
	}
	required = append(required, shared)
	for _, name := range append(required, "cue.mod", "addons") {
		target := filepath.Join(stackKitsDir, name)
		if _, err := os.Stat(target); err != nil {
			if slices.Contains(required, name) {
				return fmt.Errorf("StackKits workspace source %s missing: %w", target, err)
			}
			continue
		}
		if err := ensureWorkspaceSymlink(workDir, name, target); err != nil {
			return err
		}
	}
	return nil
}

func ensureWorkspaceSymlink(workDir, name, target string) error {
	link := filepath.Join(workDir, name)
	if existing, err := os.Lstat(link); err == nil {
		if existing.Mode()&os.ModeSymlink == 0 {
			return nil
		}
		current, readErr := os.Readlink(link)
		if readErr == nil && filepath.Clean(current) == filepath.Clean(target) {
			return nil
		}
		if removeErr := os.Remove(link); removeErr != nil {
			return fmt.Errorf("replace StackKits workspace link %s: %w", link, removeErr)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect StackKits workspace link %s: %w", link, err)
	}
	if err := os.Symlink(target, link); err != nil {
		copyErr := copyStackKitWorkspaceEntry(target, link)
		if copyErr == nil {
			return nil
		}
		return fmt.Errorf("create StackKits workspace link %s -> %s: %w; copy fallback failed: %v", link, target, err, copyErr)
	}
	return nil
}

func copyStackKitWorkspaceEntry(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return copyStackKitWorkspaceDir(src, dst, src, dst)
	}
	return copyStackKitWorkspaceFile(src, dst, filepath.Dir(src), filepath.Dir(dst), info.Mode())
}

func copyStackKitWorkspaceDir(src, dst, srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := copyStackKitWorkspaceDir(srcPath, dstPath, srcRoot, dstRoot); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			// Symlinks and other irregular entries could escape the
			// workspace roots when followed; the copy fallback only
			// materializes regular files.
			continue
		}
		if err := copyStackKitWorkspaceFile(srcPath, dstPath, srcRoot, dstRoot, info.Mode()); err != nil {
			return err
		}
	}
	return nil
}

func copyStackKitWorkspaceFile(src, dst, srcRoot, dstRoot string, mode os.FileMode) error {
	if !isPathWithinDir(src, srcRoot) || !isPathWithinDir(dst, dstRoot) {
		return fmt.Errorf("stackkits workspace copy escapes its root: %s -> %s", src, dst)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	dstRel, err := filepath.Rel(dstRoot, dst)
	if err != nil {
		return err
	}
	dstFS, err := os.OpenRoot(dstRoot)
	if err != nil {
		return err
	}
	defer dstFS.Close()
	out, err := dstFS.OpenFile(dstRel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	_, writeErr := out.Write(data)
	closeErr := out.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func isPathWithinDir(path, dir string) bool {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (!filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
