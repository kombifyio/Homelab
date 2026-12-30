package guardlayout

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"
)

// Options configure Apply.
type Options struct {
	BinaryPath     string
	OperationsPath string
	GuardUser      string
	SocketPath     string
	// Root prefixes every absolute path; tests point it at a temporary tree.
	Root   string
	Runner Runner
	// Lookup resolves the Guard user; nil uses os/user.
	Lookup func(name string) (uid, gid int, err error)
	// Chown changes the ownership of a directory the caller names by its
	// root-owned path; nil uses os.Lchown.
	Chown func(path string, uid, gid int) error
	// ChownBeneath changes the ownership of one entry inside a daemon-writable
	// tree, confined to root; nil uses (*os.Root).Lchown.
	ChownBeneath func(root *os.Root, rel string, uid, gid int) error
	// VerifyExecutor proves the executor answers through its socket as root
	// before the daemon is switched to it.
	VerifyExecutor func(ctx context.Context, socket string) error
	// NotifyReady is whether this binary signals readiness to systemd.
	NotifyReady bool
	// PowerEnabled admits the UPS-aware ordered shutdown on the executor.
	PowerEnabled bool
	// PowerServices and PowerStorageUnits are the root-owned admission lists.
	PowerServices     []string
	PowerStorageUnits []string
	// Activate restarts the daemon onto the new layout. A migration of a
	// running Guard instead defers to a supervised trial.
	Activate bool
	// Trial makes the switch reversible: the supervisor restores the legacy unit
	// unless the new daemon reports an authenticated round trip.
	Trial func(ctx context.Context, id string) error
	Log   *slog.Logger
	Now   func() time.Time
}

func (o *Options) defaults() {
	if o.BinaryPath == "" {
		o.BinaryPath = DefaultBinaryPath
	}
	if o.OperationsPath == "" {
		o.OperationsPath = DefaultOperationsPath
	}
	if o.GuardUser == "" {
		o.GuardUser = DefaultUser
	}
	if o.SocketPath == "" {
		o.SocketPath = DefaultSocketPath
	}
	if o.Runner == nil {
		o.Runner = execRunner{}
	}
	if o.Lookup == nil {
		o.Lookup = lookupUser
	}
	if o.Chown == nil {
		o.Chown = os.Lchown
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = func() time.Time { return time.Now().UTC() }
	}
}

func (o *Options) path(p string) string { return filepath.Join(o.Root, p) }

// installTerminalUnits writes and enables the terminal units on a fresh or an
// already split installation, from the constants convergence writes (design
// 8.2, fresh installs). A migration from the legacy root layout leaves them
// to the split daemon's convergence, so a migration that rolls back leaves
// none behind. A failure does not fail the install: the units stay stale and
// the daemon's convergence retries them.
func installTerminalUnits(ctx context.Context, opts *Options) {
	if _, err := ConvergeTerminalUnits(ctx, *opts); err != nil {
		opts.Log.Warn("guard_terminal_units_pending", "error", err.Error())
	}
}

func lookupUser(name string) (int, int, error) {
	account, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return 0, 0, err
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}
func ensureUser(ctx context.Context, opts *Options) error {
	if _, _, err := opts.Lookup(opts.GuardUser); err == nil {
		return nil
	}
	home := GuardStateDir
	shell := "/usr/sbin/nologin"
	if _, err := os.Stat(opts.path(shell)); err != nil {
		shell = "/sbin/nologin"
	}
	if err := opts.Runner.Run(ctx, "useradd", "--system", "--user-group", "--home-dir", home, "--no-create-home", "--shell", shell, opts.GuardUser); err != nil {
		return fmt.Errorf("create the %s system user: %w", opts.GuardUser, err)
	}
	return nil
}
func (o *Options) chownBeneath(root *os.Root, rel string, uid, gid int) error {
	if o.ChownBeneath != nil {
		return o.ChownBeneath(root, rel, uid, gid)
	}
	return root.Lchown(rel, uid, gid)
}
