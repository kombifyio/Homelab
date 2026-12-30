package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

func (executor *StackKitExecutor) retainInstalledRelease(ctx context.Context, stage string, authenticated bool) error {
	if authenticated && executor.installedReleaseLost() {
		// A power cut took the installed runtime: there is no original left to
		// retain, and only the signed replacement repairs the server.
		return nil
	}
	installed, err := stackkitrelease.LoadPin(executor.pinPath)
	if errors.Is(err, stackkitrelease.ErrPreRenamePublicPin) {
		if err := executor.migrateInstalledRuntimePin(); err != nil {
			return err
		}
		installed, err = stackkitrelease.LoadPin(executor.pinPath)
	}
	if errors.Is(err, os.ErrNotExist) {
		entries, rootErr := os.ReadDir(executor.RuntimeRoot())
		if errors.Is(rootErr, os.ErrNotExist) || (rootErr == nil && len(entries) == 0) {
			return nil // A fresh installation has no original runtime to retain.
		}
		return fmt.Errorf("existing StackKits runtime has no valid installed release pin")
	}
	if err != nil {
		return err
	}
	if filepath.Clean(installed.BinaryPath) != filepath.Join(executor.RuntimeRoot(), "bin", "stackkit") {
		return fmt.Errorf("installed StackKits pin points outside the runtime root")
	}
	release, err := executor.releaseCache().ResolvePin(executor.pinPath)
	if err != nil {
		return err
	}
	next, err := stackkitrelease.LoadPin(filepath.Join(stage, "stackkits-release-pin.json"))
	if err != nil {
		return err
	}
	if installed.Kit == next.Kit && installed.Version == next.Version && installed.Platform == next.Platform &&
		installed.ArchiveSHA256 == next.ArchiveSHA256 && installed.IndexSHA256 == next.IndexSHA256 && installed.BinarySHA256 == next.BinarySHA256 {
		// Refreshing the same immutable CLI cannot strand a different original.
		return nil
	}
	if !authenticated {
		return fmt.Errorf("replacement CLI requires authenticated staged runtime evidence")
	}
	cache, err := executor.persistentReleaseCache()
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(stage, cache); err != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)) {
		return fmt.Errorf("StackKits public artifact cache must be outside the staging tree")
	}
	cliDigest, err := stackKitRegularDigest(release.BinaryPath())
	if err != nil {
		return err
	}
	stagedCLI := filepath.Join(stage, "bin", "stackkit")
	stagedDigest, err := stackKitRegularDigest(stagedCLI)
	if err != nil || stagedDigest != next.BinarySHA256 {
		return fmt.Errorf("staged StackKits CLI differs from its verified pin")
	}
	ctx, cancel := context.WithTimeout(ctx, defaultStackKitCommandTimeout)
	defer cancel()
	if installed.Candidate != nil {
		material, err := executor.installedCandidateSource(installed)
		if err != nil {
			return err
		}
		return retainStackKitSourceCandidate(ctx, stagedCLI, cache, installed, cliDigest, material)
	}
	// Runtime bundles built before the pin named the kit of its own archive
	// label the bootstrap archive with the image's catalog kit. The CLI binds
	// archive, index and CLI digests exactly and verifies attestations, so the
	// kit is only a lookup key: try the pinned kit, then the other product
	// kits, and accept only an exact attested match.
	var refusal error
	for _, kit := range stackKitRetentionKits(installed.Kit) {
		mismatch, err := retainStackKitSourceRelease(ctx, stagedCLI, cache, kit, installed, cliDigest)
		if err == nil {
			return nil
		}
		if !mismatch {
			return err
		}
		if refusal == nil {
			refusal = err
		}
	}
	return refusal
}

// installedReleaseLost reports that the installed CLI or its pin is missing,
// empty, cut short or no longer the file that was installed.
func (executor *StackKitExecutor) installedReleaseLost() bool {
	cli := filepath.Join(executor.RuntimeRoot(), "bin", "stackkit")
	if lostRuntimeFile(executor.pinPath) || lostRuntimeFile(cli) {
		return true
	}
	if raw, err := os.ReadFile(executor.pinPath); err == nil && !json.Valid(raw) {
		return true
	}
	pin, err := stackkitrelease.LoadPin(executor.pinPath)
	if err != nil || filepath.Clean(pin.BinaryPath) != cli {
		return false
	}
	digest, err := stackKitRegularDigest(cli)
	return err == nil && digest != pin.BinarySHA256
}

func stackKitRetentionKits(pinned string) []string {
	kits := []string{pinned}
	for _, kit := range stackKitRetentionProductKits {
		if kit != pinned {
			kits = append(kits, kit)
		}
	}
	return kits
}

// retainStackKitSourceRelease reports mismatch when the CLI refused only
// because the published release of kit carries a different archive.
func retainStackKitSourceRelease(ctx context.Context, stagedCLI, cache, kit string, installed stackkitrelease.Pin, cliDigest string) (bool, error) {
	process := newStackKitProcess(ctx, stagedCLI, "--no-log", "kit", "prepare-source-generation", "--cache-only", "--release-cache", cache,
		"--source-kit", kit, "--source-release", installed.Version,
		"--source-os", installed.Platform.OS, "--source-arch", installed.Platform.Arch,
		"--source-archive-sha256", installed.ArchiveSHA256, "--source-index-sha256", installed.IndexSHA256,
		"--source-cli-sha256", cliDigest, "--json") // #nosec G204 -- fixed CLI beneath the authenticated private stage; arguments bind the installed pin and host cache.
	process.Env = stackKitChildEnvironment(os.Environ())
	stdout, stderr := newBoundedStackKitBuffer(maxStackKitCommandOutputBytes), newBoundedStackKitBuffer(maxStackKitCommandOutputBytes)
	process.Stdout, process.Stderr = stdout, stderr
	if err := process.Run(); err != nil {
		return strings.Contains(stderr.String(), "published source release differs from the installed admission"),
			fmt.Errorf("public artifact retention failed: %w: %s", err, errorString(fmt.Errorf("%s", stderr.String())))
	}
	var result struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			Prepared      bool                    `json:"prepared"`
			SourceRelease stackkitrelease.Receipt `json:"sourceRelease"`
			CLISHA256     string                  `json:"cliSha256"`
		} `json:"data"`
	}
	if stdout.truncated || json.Unmarshal(stdout.buffer.Bytes(), &result) != nil {
		return false, fmt.Errorf("public artifact retention returned invalid evidence")
	}
	proof := result.Data.SourceRelease
	if result.SchemaVersion != stackKitCommandResultVersion || result.Command != "stackkit kit prepare-source-generation" || result.Status != "success" ||
		!result.Data.Prepared || result.Data.CLISHA256 != cliDigest || proof.SchemaVersion != stackkitrelease.ReceiptSchemaVersion ||
		proof.Kit != kit || proof.Version != installed.Version || proof.Platform != installed.Platform ||
		proof.ArchiveSHA256 != installed.ArchiveSHA256 || proof.IndexSHA256 != installed.IndexSHA256 ||
		!stackKitSHA256HexPattern.MatchString(proof.AttestationSHA256) || !stackKitSHA256HexPattern.MatchString(proof.IndexAttestationSHA256) ||
		!stackKitSHA256HexPattern.MatchString(proof.TrustedRootSHA256) {
		return false, fmt.Errorf("public artifact retention does not bind the installed StackKits artifact and CLI")
	}
	return false, nil
}

func stackKitRegularDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 512<<20 {
		return "", fmt.Errorf("StackKits CLI must be a bounded regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", fmt.Errorf("StackKits CLI changed before hashing")
	}
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(file, info.Size()+1))
	after, statErr := file.Stat()
	if err != nil || statErr != nil || written != info.Size() || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return "", fmt.Errorf("StackKits CLI changed while hashing")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// persistentReleaseCache is host configuration, independent of child env and
// outside both trees that runtime replacement may delete. Refuse symlink routes.
func (executor *StackKitExecutor) persistentReleaseCache() (string, error) {
	if !filepath.IsAbs(executor.cacheRoot) {
		return "", fmt.Errorf("StackKits public artifact cache must be absolute")
	}
	cache := filepath.Clean(executor.cacheRoot)
	root, err := filepath.Abs(executor.RuntimeRoot())
	if err != nil {
		return "", err
	}
	if !outsideReplacedStackKitRuntime(root, cache) {
		// Guards laid out before the persistent cache existed keep the cache
		// inside the runtime tree, and executor.env is written only at layout
		// time. Their runtime could never converge again, so they retain into
		// the host default the current layout configures.
		if runtime.GOOS != "linux" || !outsideReplacedStackKitRuntime(root, defaultStackKitPersistentReleaseCache) {
			return "", fmt.Errorf("StackKits public artifact cache must be outside the replaced runtime")
		}
		cache = defaultStackKitPersistentReleaseCache
	}
	if err := stackKitTrustedDirectoryPath(cache); err != nil {
		return "", err
	}
	return cache, nil
}

func outsideReplacedStackKitRuntime(root, cache string) bool {
	for _, replaced := range []string{root, root + ".previous"} {
		rel, err := filepath.Rel(replaced, cache)
		if err != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)) {
			return false
		}
	}
	return true
}

func stackKitTrustedDirectoryPath(leaf string) error {
	protectedChild := false
	for path := leaf; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			return fmt.Errorf("StackKits host path must use only directories without symlinks")
		}
		if err == nil && !(path != leaf && trustedStackKitTempAncestor(path, info)) {
			anchor, openErr := os.OpenRoot(path)
			if openErr != nil {
				return openErr
			}
			ownerErr := checkStackKitRuntimeAncestor(anchor, path != leaf && filepath.Dir(path) == path && protectedChild)
			_ = anchor.Close()
			if ownerErr != nil {
				return fmt.Errorf("StackKits host path ancestor %s is writable by another principal: %w", path, ownerErr)
			}
		}
		protectedChild = err == nil
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if filepath.Dir(path) == path {
			break
		}
	}
	return nil
}
