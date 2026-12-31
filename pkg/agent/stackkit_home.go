package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/nodehome"
)

// A person can install a home with the public StackKits installer and connect
// the server to kombify later. That home does not live in /opt/stackkit, the
// folder Homelab installs into. This file finds it. Nothing a request carries
// takes part: the candidates are the installer's own folder names in the homes
// of accounts that administer this server, and the folder the running StackKits
// core containers were started from.

// stackKitCoreProjects are the Compose projects of the StackKits core; one of
// them exists on every server that holds an installed home.
var stackKitCoreProjects = []string{"stackkit-basement-core", "stackkit-cloud-core", "stackkit-cloud-core-standalone", "stackkit-cloud-core-joined"}

// installerFolders are the workspaces the public installer creates in $HOME.
var installerFolders = []string{"my-homelab", "my-cloud-homelab"}

// administratorGroups make an account root in effect.
var administratorGroups = []string{"docker", "sudo", "wheel", "admin"}

const (
	homeObservationTTL = 30 * time.Second
	homeDockerTimeout  = 10 * time.Second
)

type hostAccount struct {
	name     string
	uid, gid uint32
	home     string
	// privateGroup is true when gid belongs to this account alone.
	privateGroup bool
}

// homeFinder resolves the installed home of one host. The paths and the
// container query are fields so a test can point them at a scratch host.
type homeFinder struct {
	defaultRoot string
	unitDir     string
	passwdFile  string
	groupFile   string
	// folders lists the working directories of the StackKits core
	// containers, running or stopped.
	folders func(context.Context) ([]string, error)
	owner   func(os.FileInfo) (uid, gid uint32, ok bool)
}

var hostHome = &homeFinder{
	defaultRoot: nodehome.DefaultWorkspace, unitDir: "/etc/systemd/system", passwdFile: "/etc/passwd", groupFile: "/etc/group",
	folders: coreContainerFolders, owner: fileOwner,
}

var homeObservation struct {
	sync.Mutex
	at    time.Time
	value nodehome.Observation
}

// ObserveStackKitHome reports the StackKits home installed on this host. It
// reads and changes nothing.
func ObserveStackKitHome(ctx context.Context) nodehome.Observation {
	homeObservation.Lock()
	defer homeObservation.Unlock()
	if !homeObservation.at.IsZero() && time.Since(homeObservation.at) < homeObservationTTL {
		return homeObservation.value
	}
	homeObservation.value = hostHome.observe(ctx)
	homeObservation.at = time.Now()
	return homeObservation.value
}

// forgetStackKitHome makes the next observation read the host again.
func forgetStackKitHome() {
	homeObservation.Lock()
	homeObservation.at = time.Time{}
	homeObservation.Unlock()
}

// installedHomeFolder is the folder of the one home installed on this host,
// also while an apply in it is unfinished; empty when there is none.
func installedHomeFolder(ctx context.Context) string {
	home := ObserveStackKitHome(ctx)
	if home.State == nodehome.StateFound || home.Reason == nodehome.ReasonNotInstalled {
		return home.Workspace
	}
	return ""
}

// ReadInstalledHomeManifest reads the access manifest of that home when path
// names it. ok is false for any other path.
func ReadInstalledHomeManifest(ctx context.Context, path string, limit int64) (content []byte, ok bool, err error) {
	folder := installedHomeFolder(ctx)
	if folder == "" || path != filepath.Join(folder, filepath.FromSlash(nodehome.AccessManifest)) {
		return nil, false, nil
	}
	content, err = nodehome.ReadFile(folder, nodehome.AccessManifest, limit)
	return content, true, err
}

// ObservationFolder reports whether an observation that no control plane
// signed for may read directory: the configured workspace, or the folder of the
// one home installed on this host. Every other folder needs a signed command.
func ObservationFolder(ctx context.Context, directory string) bool {
	if strings.TrimSpace(directory) == "" {
		return true
	}
	absolute, err := cleanStackKitWorkDir(directory)
	if err != nil {
		return false
	}
	root, err := filepath.Abs(filepath.Clean(configuredWorkspaceRoot()))
	return err == nil && insideFolder(root, absolute) || absolute == installedHomeFolder(ctx)
}

func (f *homeFinder) observe(ctx context.Context) nodehome.Observation {
	accounts, err := f.administrators()
	if err != nil {
		accounts = nil
	}
	installed, containersErr := f.folders(ctx)
	if containersErr == nil {
		switch len(installed) {
		case 0:
			// A folder can outlive `stackkit remove`. Without its core
			// containers no home is installed here, unless a change that was cut
			// off had taken them away.
			if home, ok := f.unfinished(accounts); ok {
				return home
			}
			return nodehome.Observation{State: nodehome.StateNone}
		case 1:
			return f.inspect(installed[0], accounts)
		default:
			return nodehome.Observation{State: nodehome.StateBlocked, Reason: nodehome.ReasonSeveralHomes}
		}
	}
	// The container engine does not answer. The folders alone still name the
	// home, so a home that kombify manages stays addressable.
	var found []nodehome.Observation
	for _, folder := range f.conventional(accounts) {
		if home := f.inspect(folder, accounts); home.State == nodehome.StateFound {
			found = append(found, home)
		}
	}
	switch len(found) {
	case 0:
		if home, ok := f.unfinished(accounts); ok {
			return home
		}
		return nodehome.Observation{State: nodehome.StateNone}
	case 1:
		return found[0]
	default:
		return nodehome.Observation{State: nodehome.StateBlocked, Reason: nodehome.ReasonSeveralHomes}
	}
}

// unfinished finds the one home whose own record holds a change that has not
// ended. An update can replace the core, so a power cut can leave a home without
// any core container, and right after a start the container engine may not
// answer. The candidates are the installer's folder names and the folders the
// units name that StackKits installs for a home. Only root writes those, and the
// folder has to pass the same rule as any other home.
func (f *homeFinder) unfinished(accounts []hostAccount) (nodehome.Observation, bool) {
	folders := f.conventional(accounts)
	for _, pattern := range stackKitHomeUnits {
		units, _ := filepath.Glob(filepath.Join(f.unitDir, pattern))
		for _, unit := range units {
			if folder := unitFolder(unit); folder != "" && !slices.Contains(folders, folder) {
				folders = append(folders, folder)
			}
		}
	}
	var found []nodehome.Observation
	for _, folder := range folders {
		var change struct {
			Status string `json:"status"`
		}
		if !nodehome.ValidWorkspace(folder) || f.requireSafeFolder(folder, accounts) != nil ||
			readHomeRecord(folder, stackKitLifecycleJournal+"/active.json", &change) != nil || change.Status != "active" {
			continue
		}
		if home := f.inspect(folder, accounts); home.State == nodehome.StateFound || home.Reason == nodehome.ReasonNotInstalled {
			found = append(found, home)
		}
	}
	switch len(found) {
	case 0:
		return nodehome.Observation{}, false
	case 1:
		return found[0], true
	}
	return nodehome.Observation{State: nodehome.StateBlocked, Reason: nodehome.ReasonSeveralHomes}, true
}

// stackKitHomeUnits are the units StackKits installs for one home: its backup
// and the watcher that follows the server into another network.
var stackKitHomeUnits = []string{"stackkit-local-backup-*.service", "kombify-stackkit-network-watch.service"}

// unitFolder is the folder such a unit runs in, or "".
func unitFolder(unit string) string {
	info, err := os.Lstat(unit)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return ""
	}
	content, err := os.ReadFile(unit)
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(content)) {
		if folder, ok := strings.CutPrefix(strings.TrimSpace(line), "ConditionPathIsDirectory="); ok {
			return strings.ReplaceAll(folder, "%%", "%")
		}
	}
	return ""
}

// folderHolds reports whether folder is one a command may run in: a safe
// folder that carries a StackSpec identity. Its core containers and its last
// apply do not matter, so a home that broke can still be repaired in place.
func (f *homeFinder) folderHolds(folder string) bool {
	accounts, err := f.administrators()
	if err != nil || !nodehome.ValidWorkspace(folder) || f.requireSafeFolder(folder, accounts) != nil {
		return false
	}
	_, err = WorkspaceStackKitInstanceID(folder, nodehome.AppliedSpecPath(folder))
	return err == nil
}

// rootOwned reports whether root alone can change folder and every folder
// above it.
func (f *homeFinder) rootOwned(folder string) bool {
	return f.requireSafeFolder(folder, nil) == nil
}

func (f *homeFinder) conventional(accounts []hostAccount) []string {
	folders := []string{f.defaultRoot}
	for _, account := range accounts {
		for _, name := range installerFolders {
			folder := filepath.Join(account.home, name)
			if !slices.Contains(folders, folder) {
				folders = append(folders, folder)
			}
		}
	}
	return folders
}

func (f *homeFinder) inspect(folder string, accounts []hostAccount) nodehome.Observation {
	blocked := func(reason string) nodehome.Observation {
		out, _ := nodehome.Observation{State: nodehome.StateBlocked, Reason: reason, Workspace: folder}.Normalize()
		return out
	}
	if !nodehome.ValidWorkspace(folder) || f.requireSafeFolder(folder, accounts) != nil {
		return blocked(nodehome.ReasonFolderUnreadable)
	}
	spec := nodehome.AppliedSpecPath(folder)
	instance, err := WorkspaceStackKitInstanceID(folder, spec)
	if err != nil {
		return blocked(nodehome.ReasonFolderUnreadable)
	}
	var manifest struct {
		StackKit string `json:"stackkit"`
		PlanHash string `json:"planHash"`
	}
	if err := readHomeRecord(folder, nodehome.AccessManifest, &manifest); errors.Is(err, os.ErrNotExist) {
		return blocked(nodehome.ReasonNotInstalled)
	} else if err != nil {
		return blocked(nodehome.ReasonFolderUnreadable)
	}
	// The compiler of the plan is the StackKits release that made it. It is the
	// installed release only while that plan is the one that was applied.
	var plan struct {
		CompilerVersion string `json:"compilerVersion"`
		PlanHash        string `json:"planHash"`
	}
	if err := readHomeRecord(folder, nodehome.ResolvedPlan, &plan); errors.Is(err, os.ErrNotExist) || err == nil && plan.PlanHash != manifest.PlanHash {
		return blocked(nodehome.ReasonNotInstalled)
	} else if err != nil {
		return blocked(nodehome.ReasonFolderUnreadable)
	}
	home, ok := nodehome.Observation{
		State: nodehome.StateFound, Workspace: folder, InstanceID: instance,
		StackKit: strings.TrimSpace(manifest.StackKit), Version: strings.TrimPrefix(plan.CompilerVersion, "stackkits-resolver/"),
		PlanHash: manifest.PlanHash, SpecPath: spec,
	}.Normalize()
	if !ok {
		return blocked(nodehome.ReasonFolderUnreadable)
	}
	return home
}

// readHomeRecord decodes one bounded JSON record StackKits keeps in the home.
func readHomeRecord(folder, record string, into any) error {
	content, err := nodehome.ReadFile(folder, record, nodehome.MaxRecordBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(content, into)
}

// requireSafeFolder admits a folder root may run StackKits in: every step of
// the path is a real directory that only root or an account that administers
// this server can change. Such an account is root already, so its folder adds
// no authority.
func (f *homeFinder) requireSafeFolder(folder string, accounts []hostAccount) error {
	steps := []string{folder}
	for parent := filepath.Dir(folder); parent != steps[len(steps)-1]; parent = filepath.Dir(parent) {
		steps = append(steps, parent)
	}
	document := filepath.Join(folder, nodehome.AppliedSpecPath(folder))
	for _, step := range append(steps, document) {
		info, err := os.Lstat(step)
		if err != nil {
			return err
		}
		spec := step == document
		if spec != info.Mode().IsRegular() || !spec && !info.IsDir() {
			return fmt.Errorf("%s is not a real folder", step)
		}
		uid, gid, ok := f.owner(info)
		if !ok {
			return fmt.Errorf("the owner of %s is unknown", step)
		}
		index := slices.IndexFunc(accounts, func(account hostAccount) bool { return account.uid == uid })
		if uid != 0 && index < 0 {
			return fmt.Errorf("%s belongs to an account that does not administer this server", step)
		}
		mode := info.Mode().Perm()
		if mode&0o002 != 0 {
			return fmt.Errorf("everyone can change %s", step)
		}
		if mode&0o020 != 0 && gid != 0 && (index < 0 || accounts[index].gid != gid || !accounts[index].privateGroup) {
			return fmt.Errorf("a shared group can change %s", step)
		}
	}
	return nil
}

// administrators lists root and every local account in a group that makes it
// root in effect.
func (f *homeFinder) administrators() ([]hostAccount, error) {
	groups, err := colonRecords(f.groupFile, 4)
	if err != nil {
		return nil, err
	}
	members := map[string]bool{}
	primary := map[string]bool{}
	crowded := map[string]bool{}
	for _, group := range groups {
		listed := strings.FieldsFunc(group[3], func(r rune) bool { return r == ',' })
		for _, member := range listed {
			if member != group[0] {
				crowded[group[2]] = true
			}
		}
		if !slices.Contains(administratorGroups, group[0]) {
			continue
		}
		primary[group[2]] = true
		for _, member := range listed {
			members[member] = true
		}
	}
	records, err := colonRecords(f.passwdFile, 7)
	if err != nil {
		return nil, err
	}
	shared := map[string]int{}
	for _, record := range records {
		shared[record[3]]++
	}
	var accounts []hostAccount
	for _, record := range records {
		uid, uidErr := strconv.ParseUint(record[2], 10, 32)
		gid, gidErr := strconv.ParseUint(record[3], 10, 32)
		if uidErr != nil || gidErr != nil || !filepath.IsAbs(record[5]) || filepath.Clean(record[5]) == "/" {
			continue
		}
		if uid != 0 && !members[record[0]] && !primary[record[3]] {
			continue
		}
		accounts = append(accounts, hostAccount{
			name: record[0], uid: uint32(uid), gid: uint32(gid), home: filepath.Clean(record[5]),
			privateGroup: shared[record[3]] == 1 && !crowded[record[3]],
		})
	}
	return accounts, nil
}

func colonRecords(path string, fields int) ([][]string, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a constant account database, overridden only by tests.
	if err != nil {
		return nil, err
	}
	var records [][]string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		if record := strings.Split(scanner.Text(), ":"); len(record) == fields {
			records = append(records, record)
		}
	}
	return records, scanner.Err()
}

// localEngine is the socket of the container engine of this server.
const localEngine = "unix:///var/run/docker.sock"

// HomeAccountFolder reports whether folder is the home folder of root or of the
// account that owns workspace: StackKits was applied there as one of the two.
func HomeAccountFolder(workspace, folder string) bool {
	info, err := os.Lstat(workspace)
	if err != nil {
		return false
	}
	accounts, err := hostHome.administrators()
	uid, _, ok := fileOwner(info)
	return err == nil && ok && slices.ContainsFunc(accounts, func(account hostAccount) bool {
		return (account.uid == 0 || account.uid == uid) && account.home == folder
	})
}

// HomeRunsHere reads from the container engine right now that the core of the
// home in workspace runs on this server, and no other one. The folder alone does
// not prove it: a stopped home and a copy of one have the same records.
func HomeRunsHere(ctx context.Context, workspace string) error {
	folders, err := coreFolders(ctx, "--filter", "status=running")
	if err != nil {
		return err
	}
	if len(folders) != 1 || folders[0] != workspace {
		return errors.New("the core of this home does not run on this server")
	}
	return nil
}

// coreContainerFolders reads which folders the StackKits core containers of
// this host were started from, running or stopped.
func coreContainerFolders(ctx context.Context) ([]string, error) {
	return coreFolders(ctx, "--all")
}

// coreFolders lists them for one of the two constant selections above.
func coreFolders(ctx context.Context, selection ...string) ([]string, error) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		return nil, err
	}
	if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, homeDockerTimeout)
	defer cancel()
	// Only the engine of this server counts. The option wins over a context that
	// the configuration of root or DOCKER_HOST names.
	command := exec.CommandContext(ctx, docker, slices.Concat([]string{"--host", localEngine, "ps"}, selection, []string{"--format", // #nosec G204 -- constant argv.
		`{{.Label "com.docker.compose.project"}}` + "\t" + `{{.Label "com.docker.compose.project.working_dir"}}`})...)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "HOME=/root"}
	output := newBoundedStackKitBuffer(1 << 20)
	command.Stdout, command.Stderr = output, io.Discard
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("list the StackKits core containers: %w", err)
	}
	var folders []string
	for _, line := range strings.Split(output.String(), "\n") {
		project, directory, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok || !slices.Contains(stackKitCoreProjects, project) {
			continue
		}
		// StackKits starts them below <workspace>/.stackkit/runtime.
		if folder, _, ok := strings.Cut(directory, "/.stackkit/"); ok && folder != "" && !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	return folders, nil
}

// returnHomeToOwner gives what root created in a home back to the account the
// home belongs to, exactly as the public installer does after its own apply.
// Files of a service account stay with that account.
func returnHomeToOwner(workDir string) {
	info, err := os.Lstat(workDir)
	if err != nil || !info.IsDir() || os.Geteuid() != 0 {
		return
	}
	uid, gid, ok := fileOwner(info)
	if !ok || uid == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// #nosec G204 -- numeric ids of the folder's own owner and the admitted folder.
	command := exec.CommandContext(ctx, "chown", "-Rh", "--from=0", fmt.Sprintf("%d:%d", uid, gid), "--", workDir)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
	_ = command.Run()
}
