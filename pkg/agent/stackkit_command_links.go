package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// runtimeTreeCommands are the executables of the StackKits runtime tree that a
// host runs by name. kombify-connect is the homelab host connector: the Guard
// release carries it in the signed tree (guard-release.yml), and the Gateway's
// pairing command starts it as `kombify-connect bootstrap ...`.
var runtimeTreeCommands = []string{"kombify-connect"}

// WithCommandLinks returns a separate executor that links each host command
// the runtime tree carries into dir whenever it installs a runtime bundle, so a
// tree update also updates the command. The privileged Guard executor sets
// /usr/local/bin; an empty dir links nothing.
func (executor *StackKitExecutor) WithCommandLinks(dir string) *StackKitExecutor {
	return &StackKitExecutor{
		pinPath: executor.pinPath, cacheRoot: executor.cacheRoot,
		preinstalledManifestPath: executor.preinstalledManifestPath, silenceLimit: executor.silenceLimit,
		commandDir:         strings.TrimSpace(dir),
		operationsPath:     executor.operationsPath,
		candidateAdmission: executor.candidateAdmission, automaticAdmission: executor.automaticAdmission,
	}
}

// linkRuntimeCommands points <commandDir>/<name> at <runtimeRoot>/bin/<name>
// for every command the installed tree carries. The install runs it once the
// new tree is in place and validated (installStackKitRuntimeBundleChecked's
// validate step), so a host command only ever names a tree that is installed;
// a failure rolls the tree back and fails the install, so the next convergence
// retries both. A tree without the command removes a link that points into the
// runtime root, so no dangling command stays behind. Anything else at the
// command path is replaced, except a directory. Each change is one atomic
// rename: the previous command stays until the new link replaces it.
func (executor *StackKitExecutor) linkRuntimeCommands(runtimeRoot string) error {
	if executor.commandDir == "" {
		return nil
	}
	if !filepath.IsAbs(runtimeRoot) || !filepath.IsAbs(executor.commandDir) {
		return fmt.Errorf("host command links need absolute paths (runtime %q, commands %q)", runtimeRoot, executor.commandDir)
	}
	for _, name := range runtimeTreeCommands {
		target := filepath.Join(runtimeRoot, "bin", name)
		link := filepath.Join(executor.commandDir, name)
		installed, err := os.Lstat(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read installed %s: %w", name, err)
		}
		if err == nil && (!installed.Mode().IsRegular() || installed.Mode().Perm()&0o111 == 0) {
			return fmt.Errorf("runtime tree carries %s as a non-executable or non-regular file", name)
		}
		current, readErr := os.Readlink(link)
		linked := readErr == nil && filepath.Clean(current) == target
		if err != nil {
			if linked {
				if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("remove %s: %w", link, err)
				}
			}
			continue
		}
		if linked {
			continue
		}
		if existing, err := os.Lstat(link); err == nil && existing.IsDir() {
			return fmt.Errorf("%s is a directory; it cannot carry the %s command", link, name)
		}
		if err := os.MkdirAll(executor.commandDir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", executor.commandDir, err)
		}
		// Rename replaces a file or link atomically: the command is never absent.
		temp := filepath.Join(executor.commandDir, "."+name+".link-"+strconv.Itoa(os.Getpid())+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
		if err := os.Symlink(target, temp); err != nil {
			return fmt.Errorf("link %s: %w", name, err)
		}
		if err := os.Rename(temp, link); err != nil {
			_ = os.Remove(temp)
			return fmt.Errorf("link %s: %w", link, err)
		}
	}
	return nil
}
