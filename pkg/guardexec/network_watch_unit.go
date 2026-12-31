package guardexec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/nodehome"
)

// The network watcher of StackKits brings a new address of the server into its
// plan by itself. An update left it, like the backup (backup_unit.go), with the
// path of a copy of the command that is gone once the update ends. The plan of a
// server whose address changed since is refused, the next update included, so
// only the Guard can bring the watcher back.
const (
	networkWatchService = "kombify-stackkit-network-watch.service"
	networkWatchTimer   = "kombify-stackkit-network-watch.timer"
	networkWatchMarker  = "# Managed by `stackkit network watch`.\n"
	// networkWatchOff is there when a person switched the watcher off.
	networkWatchOff = ".stackkit/network-watch.disabled"
)

// Why the watcher of the home does not run and was not repaired
// (Observation.NetworkWatch).
const (
	// NetworkWatchChanged: a file is not exactly what StackKits writes for this
	// home, or systemd runs another one. It belongs to the person who changed it.
	NetworkWatchChanged = "network_watch_changed"
	NetworkWatchOff     = "network_watch_off"
	// NetworkWatchHomeUnproven: nothing shows right now that the core of this home
	// runs on this server, for example because it is stopped.
	NetworkWatchHomeUnproven = "network_watch_home_unproven"
	// NetworkWatchBusy: an update or another command works on the home, or this
	// server must not change now.
	NetworkWatchBusy = "network_watch_busy"
	// NetworkWatchCommandUnproven: the installed command is not the released one,
	// or not root alone can change it.
	NetworkWatchCommandUnproven = "network_watch_command_unproven"
	// NetworkWatchUnsupported: the installed StackKits has no command for it.
	NetworkWatchUnsupported = "network_watch_unsupported"
	NetworkWatchFailed      = "network_watch_repair_failed"
)

// networkWatchRepair is the repair the Guard began. It is written before the
// service is, so the next look knows its own work again, and stays until systemd
// starts the repaired service.
type networkWatchRepair struct {
	At   time.Time     `json:"at"`
	Wait time.Duration `json:"wait"`
	// Failed says that this try came to its end, so the next one waits.
	Failed    bool   `json:"failed,omitempty"`
	Workspace string `json:"workspace"`
	// Binary is the digest of the command that was there. Another one tries at once.
	Binary string `json:"binary"`
	// Repaired is the digest of the service as the repair writes it.
	Repaired string `json:"repaired"`
}

// repairNetworkWatch points the watcher of the home to the installed command
// when the program it names does not exist and nothing else is wrong with it. It
// returns why a watcher without a program was left as it is.
func (o *Observer) repairNetworkWatch(ctx context.Context, workspace string) string {
	if runtime.GOOS != "linux" || workspace == "" || o.watchFile == "" {
		return ""
	}
	service, err := readStackKitUnit(networkWatchService, networkWatchMarker)
	if err != nil {
		return ""
	}
	// Two questions at once can come from two processes.
	one, err := os.OpenFile(o.watchFile+".lock", os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- below the root-only state directory.
	if err != nil {
		slog.Warn("network_watch_not_looked_at", "error", err.Error())
		return ""
	}
	defer func() { _ = one.Close() }()
	if tryLock(one) != nil {
		return ""
	}
	var begun networkWatchRepair
	if raw, err := readBounded(o.watchFile, 4096); err == nil {
		_ = json.Unmarshal(raw, &begun)
	}
	cutOff := begun.Workspace == workspace && begun.Repaired == textDigest(service)
	if !cutOff && !programGone(execProgram(service)) {
		if begun != (networkWatchRepair{}) {
			o.forgetNetworkWatch()
		}
		return ""
	}
	reason, err := o.pointNetworkWatch(ctx, workspace, begun)
	if reason != "" {
		slog.Warn("network_watch_program_gone_not_repaired", "reason", reason, "error", err)
	}
	return reason
}

// pointNetworkWatch writes the installed command into the service, or finishes a
// repair that was cut off after that, or says why it did not. It holds the
// installed release and the home from its checks to its end.
func (o *Observer) pointNetworkWatch(ctx context.Context, workspace string, begun networkWatchRepair) (string, error) {
	command, supported, letGo, err := o.stackKit.HoldNetworkRebind(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return NetworkWatchBusy, err // StackKits is being installed
	}
	if err != nil {
		return NetworkWatchCommandUnproven, err
	}
	defer letGo()
	if !supported {
		return NetworkWatchUnsupported, nil
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return NetworkWatchHomeUnproven, err
	}
	defer func() { _ = root.Close() }()
	release, err := lockStackKitCommands(root)
	if err != nil {
		return NetworkWatchBusy, err
	}
	defer release()
	if o.mayChange != nil && !o.mayChange() {
		return NetworkWatchBusy, nil
	}
	change, err := readStackKitChange(root)
	if updates, unread := stackKitUpdateRuns(); err != nil || change != nil && change.Status == StackKitChangeActive || updates {
		return NetworkWatchBusy, errors.Join(err, unread)
	}
	// A plan that was made and not applied yet, as after an update that did not
	// finish, takes no address either, so the watcher is needed there as well.
	home := agentpkg.ObserveStackKitHome(ctx)
	if home.Workspace != workspace || home.State != nodehome.StateFound && home.Reason != nodehome.ReasonNotInstalled {
		return NetworkWatchHomeUnproven, nil
	}
	if err := agentpkg.HomeRunsHere(ctx, workspace); err != nil {
		return NetworkWatchHomeUnproven, err
	}
	if _, err := root.Lstat(memberCustody); !errors.Is(err, os.ErrNotExist) {
		return NetworkWatchHomeUnproven, errors.New("this server belongs to a home elsewhere")
	}
	if _, err := root.Lstat(networkWatchOff); !errors.Is(err, os.ErrNotExist) {
		return NetworkWatchOff, nil
	}

	spec := nodehome.ProvenSpecPath(workspace)
	if spec == "" {
		return NetworkWatchHomeUnproven, errors.New("no record shows which StackSpec was applied")
	}
	service, lost, ok := readNetworkWatch(workspace, spec)
	if !ok {
		return NetworkWatchChanged, nil
	}
	repaired := strings.Replace(service, `ExecStart="`+lost+`"`, `ExecStart="`+command+`"`, 1)
	cutOff := begun.Workspace == workspace && begun.Repaired == textDigest(service) && service == repaired
	if !cutOff && !programGone(lost) {
		return "", nil // the program is there again
	}
	for _, unit := range []string{networkWatchService, networkWatchTimer} {
		shown, err := showUnit(ctx, unit)
		if err != nil || shown["LoadState"] != "loaded" || shown["FragmentPath"] != filepath.Join(backupUnitDir, unit) || shown["DropInPaths"] != "" ||
			shown["NeedDaemonReload"] != "no" && !(cutOff && unit == networkWatchService) {
			return NetworkWatchChanged, err
		}
		if unit == networkWatchTimer && (shown["UnitFileState"] != "enabled" || shown["ActiveState"] != "active") {
			return NetworkWatchOff, nil
		}
	}

	binary := o.stackKit.PinnedBinarySHA256()
	try := networkWatchRepair{At: time.Now(), Wait: setupPause(0), Workspace: workspace, Binary: binary, Repaired: textDigest(repaired)}
	if begun.Workspace == workspace && begun.Binary == binary {
		// A try that was cut off after it wrote the service goes on at once.
		if since := time.Since(begun.At); since >= 0 && since < begun.Wait && (begun.Failed || !cutOff) {
			return NetworkWatchFailed, nil
		}
		try.Wait = setupPause(begun.Wait)
	}
	if err := writeJSONAtomic(o.watchFile, try, 0o600); err != nil {
		return NetworkWatchFailed, fmt.Errorf("the repair cannot be recorded: %w", err)
	}
	if err := takeNetworkWatch(ctx, workspace, spec, service, repaired, command); err != nil {
		try.Failed = true
		return NetworkWatchFailed, errors.Join(err, writeJSONAtomic(o.watchFile, try, 0o600))
	}
	o.forgetNetworkWatch()
	// Its timer runs it within a minute.
	slog.Info("network_watch_repaired")
	return "", nil
}

// takeNetworkWatch writes the repaired service, unless a person changed a file
// or the lost program came back since it was read, and reads back that systemd starts the installed command.
func takeNetworkWatch(ctx context.Context, workspace, spec, service, repaired, command string) error {
	now, lost, ok := readNetworkWatch(workspace, spec)
	if !ok || now != service {
		return errors.New("the service changed meanwhile")
	}
	if repaired != service {
		if !programGone(lost) {
			return errors.New("the program of the service is there again")
		}
		if err := writeFileAtomic(filepath.Join(backupUnitDir, networkWatchService), []byte(repaired), 0o644); err != nil {
			return err
		}
	}
	if err := runFixed(ctx, unitCommandLimit, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	shown, err := showUnit(ctx, networkWatchService)
	if err != nil {
		return err
	}
	if shown["NeedDaemonReload"] != "no" || !strings.Contains(shown["ExecStart"], "{ path="+command+" ; ") {
		return errors.New("systemd did not take the repaired service")
	}
	return nil
}

func (o *Observer) forgetNetworkWatch() {
	if err := os.Remove(o.watchFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("network_watch_repair_not_forgotten", "error", err.Error())
	}
}

// readNetworkWatch reads the service and says which program it starts. ok is
// false unless both files are, word for word, what StackKits writes for this home
// (RenderWatchService and RenderWatchTimer in internal/netmove) and name the
// StackSpec it was applied with.
func readNetworkWatch(workspace, applied string) (service, program string, ok bool) {
	service, serviceErr := readStackKitUnit(networkWatchService, networkWatchMarker)
	timer, timerErr := readStackKitUnit(networkWatchTimer, networkWatchMarker)
	if serviceErr != nil || timerErr != nil || timer != networkWatchTimerFile || unquotable(workspace) {
		return "", "", false
	}
	program = execProgram(service)
	if unquotable(program) || !cleanPath(program) || filepath.Base(program) != "stackkit" {
		return "", "", false
	}
	// HOME and PATH are those of the command that installed the watcher. StackKits
	// records them nowhere else, so only values that give nobody else a say count.
	home, path := unitVariable(service, "HOME"), unitVariable(service, "PATH")
	if home != "" && !agentpkg.HomeAccountFolder(workspace, home) || path != "" && slices.ContainsFunc(strings.Split(path, ":"), othersChange) {
		return "", "", false
	}
	specs := []string{applied}
	if inside, err := filepath.Rel(workspace, applied); err == nil && filepath.IsLocal(inside) {
		specs = append(specs, inside)
	}
	for _, spec := range specs {
		if !unquotable(spec) && service == networkWatchServiceFile(program, workspace, spec, home, path) {
			return service, program, true
		}
	}
	return "", "", false
}

func networkWatchServiceFile(program, workspace, spec, home, path string) string {
	command := `"` + program + `" --chdir "` + workspace + `" --spec "` + spec + `"`
	environment := ""
	if home != "" {
		environment += `Environment="HOME=` + home + "\"\n"
	}
	if path != "" {
		environment += `Environment="PATH=` + path + "\"\n"
	}
	return networkWatchMarker + "[Unit]\nDescription=StackKits network move watcher\nConditionPathIsDirectory=" + workspace +
		"\n\n[Service]\nType=oneshot\nWorkingDirectory=" + workspace + "\n" + environment +
		"ExecStart=" + command + " network rebind --yes --auto\nTimeoutStartSec=30min\n"
}

const networkWatchTimerFile = networkWatchMarker + "[Unit]\nDescription=StackKits network move watcher schedule\n\n" +
	"[Timer]\nOnBootSec=30s\nOnUnitActiveSec=60s\nAccuracySec=5s\nUnit=" + networkWatchService + "\n\n[Install]\nWantedBy=timers.target\n"

// execProgram is the quoted program of the first command of a service, or "".
func execProgram(service string) string {
	_, command, _ := strings.Cut(service, "\nExecStart=\"")
	program, _, _ := strings.Cut(command, `"`)
	return program
}

func unitVariable(service, name string) string {
	_, value, _ := strings.Cut(service, "\nEnvironment=\""+name+"=")
	value, _, _ = strings.Cut(value, "\"\n")
	if unquotable(value) {
		return ""
	}
	return value
}

// othersChange reports a folder that somebody other than root can change, or put
// there when it does not exist.
func othersChange(folder string) bool {
	if !cleanPath(folder) {
		return true
	}
	for {
		step, err := filepath.EvalSymlinks(folder)
		if err == nil {
			folder = step
			break
		}
		if _, exists := os.Lstat(folder); exists == nil || !errors.Is(err, os.ErrNotExist) || filepath.Dir(folder) == folder {
			return true
		}
		folder = filepath.Dir(folder)
	}
	for ; ; folder = filepath.Dir(folder) {
		if info, err := os.Lstat(folder); err != nil || !info.IsDir() || !agentpkg.RootOnlyChanges(info) {
			return true
		}
		if filepath.Dir(folder) == folder {
			return false
		}
	}
}

func cleanPath(path string) bool { return filepath.IsAbs(path) && filepath.Clean(path) == path }

// unquotable reports a value that systemd would not read as it stands between
// quotes.
func unquotable(path string) bool {
	return strings.ContainsAny(path, "\"\\%$\n")
}

func textDigest(text string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text)))
}
