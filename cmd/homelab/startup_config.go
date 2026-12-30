package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/enrollment"
	"github.com/kombifyio/homelab/pkg/instance"
	"github.com/kombifyio/homelab/pkg/logger"
)

// homelabPBDataDirFromEnv returns the runtime state directory (agent CA,
// agent gRPC TLS): an existing legacy pb_data directory is kept, a fresh
// install uses the neutral state directory and never creates pb_data.
func homelabPBDataDirFromEnv() string {
	return config.StateDirFromEnv()
}

func homelabSentryEnvironment() string {
	if env := strings.TrimSpace(os.Getenv("SENTRY_ENVIRONMENT")); env != "" {
		return env
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HOMELAB_ENV"))) {
	case "development", "dev", "local":
		return "dev"
	default:
		return "prod"
	}
}

func homelabSentryRelease() string {
	if release := v2FirstEnv("SENTRY_RELEASE", "HOMELAB_RELEASE", "HOMELAB_BUILD_REVISION", "RENDER_GIT_COMMIT", "GIT_COMMIT"); release != "" {
		return release
	}
	if revision := strings.TrimSpace(buildRevision); revision != "" && revision != "dev" {
		return revision
	}
	return ""
}

// validateHostedEphemeralState is the preventing control for the
// disk-independent hosted runtime (platform-fl2jyt): the primary hosted
// (Stable) runtime keeps durable custody in Postgres, so its state
// directory must be ephemeral and its instance identity explicitly pinned.
// A configuration that points state back at the persistent /data mount, or
// that omits HOMELAB_INSTANCE_ID (which would mint a fresh identity on
// every ephemeral boot), fails closed here instead of silently depending
// on the disk again. Secondary channels keep their own posture.
func validateHostedEphemeralState(cfg *config.Config) error {
	if !hostedRuntime(cfg) || config.SecondaryChannel() {
		return nil
	}
	if strings.TrimSpace(os.Getenv(instance.PinEnv)) == "" {
		return fmt.Errorf("hosted runtime requires %s: instance identity must be stable and explicit without a persistent data directory", instance.PinEnv)
	}
	// The image default for the data root is the self-host volume, and the
	// entrypoint falls back to it while this process would fall back to a
	// relative "state": a hosted boot must take the root the environment
	// contract pins, never a default.
	if strings.TrimSpace(os.Getenv("HOMELAB_DATA_DIR")) == "" {
		return fmt.Errorf("hosted runtime requires HOMELAB_DATA_DIR: the ephemeral state root must be pinned by the environment contract, not left to an image default")
	}
	// Every path the hosted runtime writes counts, not only the data root: a
	// HOMELAB_STATE_DIR/HOMELAB_TSDB_DIR/HOMELAB_RUNTIME_LOG_PATH override
	// pointing at the mount would reintroduce the dependence while the data
	// directory itself looks ephemeral. HOMELAB_SPEC_BASE_DIR is the base of
	// the stack work directories and spec files a provision or deploy writes,
	// STACKKITS_LOG_DIR the log root the entrypoint creates and repairs, and
	// the temporary directory stages every job's work. The effective values
	// are checked, defaults included: a descendant of an ephemeral root that is
	// itself a link onto the mount is the same dependence.
	stateDir := config.StateDirFromEnv()
	runtimeLog := orDefault(cfg.Server.RuntimeLogPath, joinStatePath(cfg.Server.DataDir, "runtime-logs.jsonl"))
	specBase := orDefault(os.Getenv("HOMELAB_SPEC_BASE_DIR"), joinStatePath(cfg.Server.DataDir, "stacks"))
	logRoot := orDefault(os.Getenv("STACKKITS_LOG_DIR"), joinStatePath(stateDir, "stackkits", "logs"))
	paths := []struct{ name, path string }{
		{"data directory", cfg.Server.DataDir},
		{"data directory override", os.Getenv("HOMELAB_DATA_DIR")},
		{"state directory", stateDir},
		// The helpers trim these two; the entrypoint does not, so the raw
		// spelling is checked as well.
		{"state directory override", os.Getenv("HOMELAB_STATE_DIR")},
		{"legacy state directory override", os.Getenv("HOMELAB_PB_DATA_DIR")},
		{"TSDB directory", cfg.Monitoring.TSDBDir},
		{"runtime log path", runtimeLog},
		{"stack spec base directory", specBase},
		{"StackKits log directory", logRoot},
		{"temporary directory", os.TempDir()},
	}
	for _, p := range paths {
		if p.path == "" {
			continue
		}
		// Refused rather than reinterpreted: some writers trim a configured
		// value before using it (the state directory, the runtime-log spool,
		// the job spec base) while the entrypoint keeps it verbatim, so a
		// padded value is two different directories and neither is a hosted
		// state path to guess about.
		if trimmed := strings.TrimSpace(p.path); trimmed != p.path {
			return fmt.Errorf("hosted runtime %s %q carries surrounding whitespace; a hosted state path must name its directory exactly", p.name, p.path)
		}
		resolved, err := resolveHostedStatePath(p.path)
		if err != nil {
			return fmt.Errorf("hosted runtime %s %q cannot be resolved against %s: %w", p.name, p.path, hostedStateMount, err)
		}
		if resolved == hostedStateMount || strings.HasPrefix(resolved, hostedStateMount+"/") {
			return fmt.Errorf("hosted runtime %s %q depends on the persistent %s mount; use the ephemeral state directory pinned by the environment contract", p.name, p.path, hostedStateMount)
		}
	}
	return nil
}

// runHostedStateCheck runs the ephemeral-state rule alone, before this
// process opens a server, a worker or the database. The unified entrypoint
// calls it before it creates or repairs any state directory, so a hosted
// configuration that points state at the persistent mount refuses before the
// first byte lands on it (platform-fl2jyt).
//
// Exit statuses are the contract the entrypoint reads: 0 admits the boot (also
// for a self-hosted edition, which this rule does not cover), 2 means a state
// path resolves onto the persistent mount and the boot must stop before the
// first directory is created, and 1 means the rule could not be evaluated.
func runHostedStateCheck() error {
	cfg, err := config.Load("")
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := validateHostedEphemeralState(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "hosted_state_mount_dependence: %v\n", err)
		os.Exit(hostedStateDependentStatus)
	}
	fmt.Println("hosted_state_ephemeral_ok")
	return nil
}

// hostedStateDependentStatus is the exit status that refuses the boot.
const hostedStateDependentStatus = 2

// hostedStateMount is the persistent disk mount the hosted runtime must not
// depend on (platform-fl2jyt).
const hostedStateMount = "/data"

// resolveHostedStatePath returns the absolute path a configured state path
// denotes, with the links the kernel would follow when the file is opened. The
// rule stays sound by refusing the one thing a hosted state path never needs: a
// ".." component, which is the only way a lexical reading and the kernel can
// disagree once links are involved. Every existing component is then inspected,
// a link is followed in place, and the first missing component ends the walk —
// nothing below it exists, so a later create only makes plain directories. A
// dangling link is followed to its target, where a create would land. The
// configured value is used exactly as its writer uses it: surrounding
// whitespace is a real pathname character to the writers that keep it, so
// trimming here would check a different directory than the one written.
func resolveHostedStatePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil
	}
	trimmed := path
	if !filepath.IsAbs(trimmed) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		trimmed = wd + string(filepath.Separator) + trimmed
	}
	for followed := 0; followed <= maxHostedStateLinks; followed++ {
		// Checked on every round: a link target may introduce a ".." of its own.
		if err := rejectParentComponents(trimmed); err != nil {
			return "", err
		}
		next, linked, err := resolveFirstSymlink(trimmed)
		if err != nil {
			return "", err
		}
		if !linked {
			return filepath.Clean(trimmed), nil
		}
		trimmed = next
	}
	return "", fmt.Errorf("%q resolves through more than %d symlinks", path, maxHostedStateLinks)
}

// rejectParentComponents refuses a ".." component. A hosted state path is
// configured, never relative, so this costs nothing real and removes the one
// case where a lexical reading and the kernel disagree once links are involved.
func rejectParentComponents(path string) error {
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".." {
			return fmt.Errorf("%q carries a parent component; a hosted state path must name its directory directly", path)
		}
	}
	return nil
}

// maxHostedStateLinks bounds resolution the way the kernel bounds symlink
// following; past it the path is refused instead of guessed.
const maxHostedStateLinks = 255

// resolveFirstSymlink replaces the first symlinked component of an absolute
// path with its link target and keeps every component after it, so the caller
// can resolve a chain one link at a time. A ".." component is refused, and the
// walk stops at the first missing component. It reports false when the path
// holds no link to follow.
func resolveFirstSymlink(path string) (string, bool, error) {
	parts := strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator))
	var resolved []string
	for index, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", false, fmt.Errorf("%q carries a \"..\" component; a hosted state path must be absolute and direct", path)
		}
		resolved = append(resolved, part)
		current := string(filepath.Separator) + strings.Join(resolved, string(filepath.Separator))
		info, err := os.Lstat(current)
		if err != nil {
			// The first missing component ends the walk: nothing deeper
			// exists, so nothing deeper can be a link, and a create below it
			// makes plain directories. Any other error (permission, I/O) is
			// not proof of absence and never admits the path.
			if errors.Is(err, fs.ErrNotExist) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("inspect %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(current)
		if err != nil {
			return "", false, err
		}
		if !filepath.IsAbs(target) {
			parent := string(filepath.Separator) + strings.Join(resolved[:len(resolved)-1], string(filepath.Separator))
			target = parent + string(filepath.Separator) + target
		}
		if rest := parts[index+1:]; len(rest) > 0 {
			target = target + string(filepath.Separator) + strings.Join(rest, string(filepath.Separator))
		}
		return target, true, nil
	}
	return "", false, nil
}

// joinStatePath joins a state path without cleaning its components, so a link
// followed by ".." keeps the meaning the kernel gives it.
func joinStatePath(base string, leaves ...string) string {
	joined := strings.TrimSuffix(base, string(filepath.Separator))
	for _, leaf := range leaves {
		joined += string(filepath.Separator) + leaf
	}
	return joined
}

// orDefault returns the override exactly as its writer uses it, or the value it
// defaults to when the override is empty.
func orDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func loadStartupContext(log *logger.Logger) (*startupContext, error) {
	cfg, err := config.Load("")
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if err := cfg.ValidateLocalPosture(); err != nil {
		return nil, err
	}
	if err := validateHostedEphemeralState(cfg); err != nil {
		return nil, err
	}
	identity, err := instance.NewResolver(cfg.Server.DataDir).Load()
	if err != nil {
		return nil, fmt.Errorf("load instance identity: %w", err)
	}
	log.Info("instance_identity_loaded", "instance_id", identity.ID, "created_at", identity.CreatedAt.Format(time.RFC3339))

	resolver := enrollment.NewResolver(cfg.Server.DataDir, identity.ID)
	record, err := resolver.Load()
	if err != nil {
		return nil, fmt.Errorf("load enrollment record: %w", err)
	}
	log.Info("enrollment_loaded", "instance_id", record.InstanceID, "mode", string(record.Mode))

	return &startupContext{
		cfg:                cfg,
		identity:           identity,
		enrollmentResolver: resolver,
		enrollment:         record,
	}, nil
}
