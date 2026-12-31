package guardexec

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// An update to StackKits 0.72.2 up to 0.72.61 left the nightly backup with the
// path of its own copy of the command. That copy is gone once the update ends, so
// systemd cannot start the backup, while its timer still runs. The pinned CLI's
// `backup ensure` writes its own path into the service, the owner's signed
// approval included. This file finds exactly that fault and no other.

const (
	backupUnitDir     = "/etc/systemd/system"
	maxBackupUnit     = 64 << 10
	unitCommandLimit  = 30 * time.Second
	upgradeCopyFolder = "/stackkit-upgrade-target-"
	// memberCustody marks a server that belongs to a home elsewhere, such as the
	// Cloud server of a Modern Homelab.
	memberCustody = ".stackkit/custody/member.json"
)

// lostProgram is what the Guard knows about the program of the backup service.
type lostProgram int

const (
	// programPresent leaves the backup to its other rules.
	programPresent lostProgram = iota
	// programLost is the fault above and nothing else.
	programLost
	// programWaits says that the program is gone and the Guard must not repair it:
	// nothing may change the home now, a person stopped the backup, or something
	// else about it is wrong or uncertain. The next look decides again.
	programWaits
)

// backupRepair is the broken backup the Guard began to repair. `backup ensure`
// renews the signed schedule before it writes the service, so a repair that was
// cut off leaves the broken service with a schedule that is only prepared. This
// is how the next look knows its own work again.
type backupRepair struct {
	Workspace string `json:"workspace"`
	// Units is the digest of the broken service and timer files.
	Units string `json:"units"`
	// Binary is the digest of the CLI that repairs them.
	Binary string `json:"binary"`
}

// backupUnit names the service and the timer of the backup of one home as
// StackKits derives them from its folder.
func backupUnit(workspace string) (service, timer, digest string) {
	digest = fmt.Sprintf("%x", sha256.Sum256([]byte(workspace)))
	return "stackkit-local-backup-" + digest + ".service", "stackkit-local-backup-" + digest + ".timer", digest
}

// backupProgramGone reports whether the backup service of the home names a
// program that is not there, by its file alone.
func backupProgramGone(workspace string) bool {
	if runtime.GOOS != "linux" || workspace == "" {
		return false
	}
	service, _, digest := backupUnit(workspace)
	content, err := readBackupUnit(service, digest)
	return err == nil && programGone(unitProgram(content, workspace))
}

// programGone reports that nothing exists at the path. The copy of an update
// that is still there can mean that the update still runs, and works meanwhile.
func programGone(program string) bool {
	if program == "" {
		return false
	}
	_, err := os.Lstat(program)
	return errors.Is(err, os.ErrNotExist)
}

// readBackupUnit reads one unit file StackKits wrote for the backup of this home.
func readBackupUnit(name, digest string) (string, error) {
	return readStackKitUnit(name, "# Managed-By=stackkit-local-backup-schedule/v1\n# Workspace-Digest=sha256:"+digest+"\n# Unit-Name="+name+"\n")
}

// readStackKitUnit reads one unit file that begins with the marker of StackKits,
// never through a link.
func readStackKitUnit(name, marker string) (string, error) {
	directory, err := os.OpenRoot(backupUnitDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = directory.Close() }()
	before, err := directory.Lstat(name)
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", errors.New("the unit is not a regular file")
	}
	file, err := directory.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0) // never waits for a pipe put there meanwhile
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return "", errors.New("the unit is not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxBackupUnit+1))
	if err != nil || len(raw) > maxBackupUnit {
		return "", errors.New("the unit cannot be read")
	}
	if !strings.HasPrefix(string(raw), marker) {
		return "", errors.New("the unit is not the one StackKits wrote")
	}
	return string(raw), nil
}

// unitProgram is the program of a service that starts the scheduled backup of
// the home and nothing else, or "". A path StackKits had to quote is left out.
func unitProgram(service, workspace string) string {
	var command string
	for line := range strings.Lines(service) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart="); ok {
			if command != "" {
				return ""
			}
			command = value
		}
	}
	program, args, _ := strings.Cut(command, " ")
	spec, ok := strings.CutPrefix(args, "--chdir "+workspace+" --spec ")
	spec, ends := strings.CutSuffix(spec, " backup run --scheduled --json")
	if !ok || !ends || spec == "" || strings.ContainsAny(program+spec, " \t\"'\\%$") ||
		!filepath.IsAbs(program) || filepath.Clean(program) != program || filepath.Base(program) != "stackkit" {
		return ""
	}
	return program
}

// unitsDigest is the digest the owner's signed schedule holds of both files
// (localbackupschedule.RenderedUnits.Digest).
func unitsDigest(service, timer string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(service+"\x00"+timer)))
}

// backupProgram decides whether the backup of the home has lost its program and
// nothing else is wrong with it: the repository of this home server answers for
// the last Apply, the owner's signed schedule is on, it names this release of the
// CLI and exactly the files that are there, and systemd itself says that the
// timer is enabled and runs without an override. A file anyone changed is left
// alone. A schedule that is only prepared counts when the Guard's own repair of
// these same files was cut off. It holds the home meanwhile, so no StackKits
// command changes what it reads, and returns the repair to remember.
func (o *Observer) backupProgram(ctx context.Context, workspace string, status []byte, signed stackkitcommand.SignedBackupSchedule) (lostProgram, backupRepair) {
	if !backupProgramGone(workspace) {
		return programPresent, backupRepair{}
	}
	repair, ok := o.lostBackup(ctx, workspace, status, signed)
	if !ok {
		return programWaits, backupRepair{}
	}
	return programLost, repair
}

func (o *Observer) lostBackup(ctx context.Context, workspace string, status []byte, signed stackkitcommand.SignedBackupSchedule) (repair backupRepair, ok bool) {
	home := agentpkg.ObserveStackKitHome(ctx)
	if home.State != nodehome.StateFound || home.Workspace != workspace || o.mayChange != nil && !o.mayChange() ||
		!stackkitcommand.HomeBackupReady(status) {
		return repair, false
	}
	command, err := o.stackKit.InstalledCommand(ctx)
	if err != nil {
		return repair, false
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return repair, false
	}
	defer func() { _ = root.Close() }()
	release, err := lockStackKitCommands(root)
	if err != nil {
		return repair, false
	}
	defer release()
	if _, err := root.Lstat(memberCustody); !errors.Is(err, os.ErrNotExist) || agentpkg.HomeRunsHere(ctx, workspace) != nil {
		return repair, false
	}
	change, err := readStackKitChange(root)
	if updates, _ := stackKitUpdateRuns(); err != nil || change != nil && change.Status == StackKitChangeActive || updates {
		return repair, false
	}
	service, timer, digest := backupUnit(workspace)
	serviceFile, serviceErr := readBackupUnit(service, digest)
	timerFile, timerErr := readBackupUnit(timer, digest)
	program := unitProgram(serviceFile, workspace)
	if serviceErr != nil || timerErr != nil || !programGone(program) {
		return repair, false
	}
	binary := "sha256:" + strings.TrimPrefix(o.stackKit.PinnedBinarySHA256(), "sha256:")
	repair = backupRepair{Workspace: workspace, Units: unitsDigest(serviceFile, timerFile), Binary: binary}
	if signed.Binary != binary {
		return repair, false
	}
	switch signed.State {
	case "enabled":
		ok = signed.UnitDigest == repair.Units && signed.Program == program
	case "prepared":
		ok = o.keptBackupRepair() == repair && signed.Program == command
	}
	if !ok {
		return repair, false
	}
	for _, unit := range []string{service, timer} {
		shown, err := showUnit(ctx, unit)
		if err != nil || shown["LoadState"] != "loaded" || shown["FragmentPath"] != filepath.Join(backupUnitDir, unit) || shown["DropInPaths"] != "" {
			return repair, false
		}
		if shown["NeedDaemonReload"] != "no" && signed.State != "prepared" {
			return repair, false // a repair that was cut off can leave the same file written anew
		}
		if unit == timer && (shown["UnitFileState"] != "enabled" || shown["ActiveState"] != "active") {
			return repair, false // a person stopped it
		}
	}
	return repair, true
}

// backupProgramRestored reads back from systemd that the backup service starts
// the program the owner's approval names. systemd holds a service back that
// failed three times within the hour, also after its repair, so this clears its
// count: the first backup runs ten minutes later.
func (o *Observer) backupProgramRestored(ctx context.Context, workspace, program string) bool {
	if command, err := o.stackKit.InstalledCommand(ctx); err != nil || program != command {
		return false
	}
	service, _, _ := backupUnit(workspace)
	shown, err := showUnit(ctx, service)
	if err != nil || shown["NeedDaemonReload"] != "no" ||
		!strings.Contains(shown["ExecStart"], "{ path="+program+" ; ") {
		return false
	}
	if err := runFixed(ctx, unitCommandLimit, "systemctl", "reset-failed", service); err != nil {
		slog.Warn("backup_unit_not_reset", "error", err.Error())
	}
	return true
}

func showUnit(ctx context.Context, unit string) (map[string]string, error) {
	runCtx, cancel := context.WithTimeout(ctx, unitCommandLimit)
	defer cancel()
	output, err := exec.CommandContext(runCtx, "systemctl", "show",
		"--property=LoadState,FragmentPath,DropInPaths,NeedDaemonReload,UnitFileState,ActiveState,ExecStart", unit).Output() // #nosec G204 -- fixed argv and a derived unit name.
	if err != nil {
		return nil, err
	}
	shown := map[string]string{}
	for line := range strings.Lines(string(output)) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			shown[key] = value
		}
	}
	return shown, nil
}

// stackKitUpdateRuns reports whether an update of the home runs right now. It
// holds the locks of the home only step by step, and its last step runs the copy
// of the new command after the change itself is closed. What cannot be read
// counts as an update, and unread says why.
func stackKitUpdateRuns() (runs bool, unread error) {
	commands, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil || len(commands) == 0 {
		return true, errors.Join(errors.New("the process list is empty"), err)
	}
	for _, path := range commands {
		content, err := os.ReadFile(path) // #nosec G304 -- the process list of this host.
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // it ended meanwhile
		}
		if err != nil {
			return true, err
		}
		args := strings.Split(string(content), "\x00")
		if strings.Contains(args[0], upgradeCopyFolder) ||
			filepath.Base(args[0]) == "stackkit" && slices.Contains(args[1:], "upgrade") {
			return true, nil
		}
	}
	return false, nil
}
