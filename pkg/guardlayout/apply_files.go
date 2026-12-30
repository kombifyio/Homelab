package guardlayout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ConvergeRILKeysUnit brings the key refresh unit of an installed Guard to this
// release's text. Only that unit is written, and only when it differs.
func ConvergeRILKeysUnit(ctx context.Context, opts Options) error {
	opts.defaults()
	path := filepath.Join(opts.path(systemdDir), RILKeysUnit)
	installed, err := os.ReadFile(path) // #nosec G304 -- a fixed systemd unit path.
	if err != nil {
		return err
	}
	text := RILKeysUnitText(UnitParams{BinaryPath: opts.BinaryPath})
	if string(installed) == text {
		return nil
	}
	if err := writeFile(path, text, 0o644, true); err != nil {
		return err
	}
	return opts.Runner.Run(ctx, "systemctl", "daemon-reload")
}

// writeExecutorEnv writes the executor's environment. The root service of
// install.sh sees /etc/homelab read-only, so a Guard that moves itself out of
// that service lets systemd place the file from outside its sandbox.
func writeExecutorEnv(ctx context.Context, opts *Options, text string) error {
	target := opts.path(ExecutorEnvFile)
	err := writeFile(target, text, 0o600, false)
	if !errors.Is(err, syscall.EROFS) {
		return err
	}
	staged := filepath.Join(opts.path(ExecutorStateDir), "executor.env.staged")
	if err := writeFile(staged, text, 0o600, true); err != nil {
		return err
	}
	defer func() { _ = os.Remove(staged) }()
	if err := opts.Runner.Run(ctx, "systemd-run", "--wait", "--collect", "--quiet", "--service-type=oneshot",
		"--description=kombify Guard executor environment", "--",
		"install", "-m", "0600", staged, target); err != nil {
		return fmt.Errorf("write %s from outside the service sandbox: %w", ExecutorEnvFile, err)
	}
	return nil
}

// writeFile writes text atomically. Without overwrite an existing file is kept,
// so an operator's edits survive a repeated apply.
func writeFile(path, text string, mode os.FileMode, overwrite bool) error {
	if !overwrite {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(cause error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return cause
	}
	if _, err := tmp.WriteString(text); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}
