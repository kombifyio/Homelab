package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerpackages"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The container package read copies a fixed set of files out of one container
// (`docker cp <id>:<constant path> -`, the engine's archive API: nothing runs
// inside the container, and a symbolic link is copied as a link, never
// followed; /etc/os-release falls back to /usr/lib/os-release) and parses them here. Before it copies anything
// it admits the container on this node: running, the Compose project of an own
// application in the node's StackKits custody, and the owner chose
// security observability for that application.
const (
	containerPackagesCopyLimit   = 16 << 20
	containerPackagesCopyTimeout = 30 * time.Second
	ownApplicationCustodyPath    = ".stackkit/own-applications/state.json"
	ownApplicationCustodyLimit   = 1 << 20
)

const (
	hostCodeContainerNotRunning  = "container_not_running"
	hostCodeContainerNotStacked  = "container_not_stacked"
	hostCodeObservabilityNotOpt  = "security_observability_not_chosen"
	hostCodeWorkspaceMissing     = "stackkits_workspace_missing"
	hostCodePackageReadFailed    = "package_read_failed"
	ownApplicationComposePrefix  = "stackkit-own-"
	composeProjectLabel          = "com.docker.compose.project"
	ownApplicationRemovedState   = "removed"
	containerPackagesRefusalHint = "only a running container of an own application whose owner chose security observability is read"
)

type containerPackagesInspect struct {
	ID     string `json:"Id"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
}

// ownApplicationCustody mirrors the fields of the StackKits own-application
// custody (stackkit.own-application-custody/v1, the bundle of
// contracts/ownapplication) this check reads. The contract version Homelab
// pins predates integrationOptions, so the JSON names are mirrored here.
type ownApplicationCustody struct {
	Applications map[string]struct {
		State  string `json:"state"`
		Bundle struct {
			Application struct {
				Name               string `json:"name"`
				IntegrationOptions *struct {
					SecurityObservability bool `json:"securityObservability"`
				} `json:"integrationOptions"`
			} `json:"application"`
			Installation struct {
				NodeRef string `json:"nodeRef"`
			} `json:"installation"`
		} `json:"bundle"`
	} `json:"applications"`
}

func readContainerPackages(ctx context.Context, command *agentpb.StackKitCommand) (stackkitcommand.HostOperationData, error) {
	id := strings.TrimSpace(command.HostTarget)
	if !stackkitcommand.ValidHostContainerID(id) {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeContainerNotFound, message: "a full container ID is required"}
	}
	raw, err := runHostTool(ctx, "docker", "inspect", "--type", "container", "--", id)
	if err != nil {
		var failure *hostOperationFailure
		if errors.As(err, &failure) {
			return stackkitcommand.HostOperationData{}, err
		}
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeContainerNotFound, message: "no container with this ID runs on the node"}
	}
	var docs []containerPackagesInspect
	if json.Unmarshal(raw, &docs) != nil || len(docs) != 1 || docs[0].ID != id {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeContainerNotFound, message: "no container with this ID runs on the node"}
	}
	if !docs[0].State.Running {
		return stackkitcommand.HostOperationData{}, &hostOperationRefusal{code: hostCodeContainerNotRunning, message: "the container is not running"}
	}
	if refusal := admitStackedOwnApplication(HostSecurityWorkspace(), docs[0].Config.Labels[composeProjectLabel]); refusal != nil {
		return stackkitcommand.HostOperationData{}, refusal
	}
	inventory, err := copyContainerPackageFiles(ctx, id)
	if err != nil {
		return stackkitcommand.HostOperationData{}, err
	}
	return stackkitcommand.HostOperationData{Packages: &inventory}, nil
}

// admitStackedOwnApplication accepts a Compose project only when it is exactly
// stackkit-own-<name>-<nodeRef> of an own application, adopted or created and
// not removed, whose owner chose security observability in its signed document.
func admitStackedOwnApplication(workspace, project string) error {
	if workspace == "" {
		return &hostOperationRefusal{code: hostCodeWorkspaceMissing, message: "this node has no StackKits workspace"}
	}
	if !strings.HasPrefix(project, ownApplicationComposePrefix) {
		return &hostOperationRefusal{code: hostCodeContainerNotStacked, message: containerPackagesRefusalHint}
	}
	custody, err := readOwnApplicationCustody(workspace)
	if err != nil {
		return &hostOperationRefusal{code: hostCodeContainerNotStacked, message: "the own-application custody cannot be read"}
	}
	for name, record := range custody.Applications {
		app := record.Bundle.Application
		if app.Name != name || record.Bundle.Installation.NodeRef == "" ||
			project != ownApplicationComposePrefix+name+"-"+record.Bundle.Installation.NodeRef {
			continue
		}
		if record.State == ownApplicationRemovedState {
			return &hostOperationRefusal{code: hostCodeContainerNotStacked, message: containerPackagesRefusalHint}
		}
		if app.IntegrationOptions == nil || !app.IntegrationOptions.SecurityObservability {
			return &hostOperationRefusal{code: hostCodeObservabilityNotOpt, message: containerPackagesRefusalHint}
		}
		return nil
	}
	return &hostOperationRefusal{code: hostCodeContainerNotStacked, message: containerPackagesRefusalHint}
}

// readOwnApplicationCustody reads the custody file through a root confined to
// the workspace, refusing a symbolic link at every step and, when the Guard
// runs as root, any step root does not own. The file's signature is not
// verified here: its integrity rests on the root-owned path.
func readOwnApplicationCustody(workspace string) (ownApplicationCustody, error) {
	var custody ownApplicationCustody
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return custody, err
	}
	defer func() { _ = root.Close() }()
	if pathErr := checkCustodyPath(root); pathErr != nil {
		return custody, pathErr
	}
	file, err := root.OpenFile(ownApplicationCustodyPath, custodyOpenFlags, 0)
	if err != nil {
		return custody, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > ownApplicationCustodyLimit || !ownedByRootWhenRoot(info) {
		return custody, errors.New("own-application custody is not a bounded regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, ownApplicationCustodyLimit+1))
	if err != nil || len(raw) > ownApplicationCustodyLimit {
		return custody, errors.New("own-application custody is unreadable")
	}
	return custody, json.Unmarshal(raw, &custody)
}

// checkCustodyPath refuses a workspace or any step to the custody file that
// is a symbolic link, not a directory where one is expected, or (when the
// Guard runs as root) not owned by root alone.
func checkCustodyPath(root *os.Root) error {
	if info, err := root.Stat("."); err != nil || !ownedByRootWhenRoot(info) {
		return errors.New("the StackKits workspace is not root-owned")
	}
	step := ""
	for _, part := range strings.Split(ownApplicationCustodyPath, "/") {
		step = path.Join(step, part)
		info, err := root.Lstat(step)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !ownedByRootWhenRoot(info) {
			return errors.New("own-application custody path is not a root-owned path without links")
		}
		if step != ownApplicationCustodyPath && !info.IsDir() {
			return errors.New("own-application custody path is not a directory chain")
		}
	}
	return nil
}

// copyContainerPackageFiles reads the constant file set and parses it.
func copyContainerPackageFiles(ctx context.Context, id string) (containerpackages.Inventory, error) {
	files, unreadable, err := collectContainerPackageFiles(ctx, id)
	if err != nil {
		return containerpackages.Inventory{}, err
	}
	return buildContainerInventory(files, unreadable), nil
}

// collectContainerPackageFiles copies each constant path once; an oversized
// package database is marked unreadable.
func collectContainerPackageFiles(ctx context.Context, id string) (map[string][][]byte, map[string]bool, error) {
	files := map[string][][]byte{}
	unreadable := map[string]bool{}
	for _, source := range containerpackages.Files {
		if source == "/usr/lib/os-release" && len(files["/etc/os-release"]) > 0 {
			continue
		}
		contents, found, overflow, err := copyFromContainer(ctx, id, source)
		if err != nil {
			return nil, nil, &hostOperationFailure{code: hostCodePackageReadFailed, err: err}
		}
		switch {
		case overflow:
			unreadable[packageManagerOf(source)] = true
		case found:
			files[source] = contents
		}
	}
	delete(unreadable, "")
	return files, unreadable, nil
}

func packageManagerOf(source string) string {
	switch {
	case strings.Contains(source, "/dpkg/"):
		return containerpackages.ManagerDpkg
	case strings.Contains(source, "/apk/"):
		return containerpackages.ManagerApk
	default:
		return ""
	}
}

func buildContainerInventory(files map[string][][]byte, unreadable map[string]bool) containerpackages.Inventory {
	inventory := containerpackages.Inventory{Schema: containerpackages.Schema, Sets: []containerpackages.PackageSet{}}
	for _, source := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		if len(files[source]) > 0 {
			inventory.OS = containerpackages.ParseOSRelease(files[source][0])
			break
		}
	}
	var dpkg []containerpackages.Package
	dpkgFound := false
	if len(files["/var/lib/dpkg/status"]) > 1 {
		unreadable[containerpackages.ManagerDpkg] = true
	}
	for _, source := range []string{"/var/lib/dpkg/status", "/var/lib/dpkg/status.d"} {
		for _, content := range files[source] {
			dpkgFound = true
			packages, valid := containerpackages.ParseDpkgStatus(content)
			unreadable[containerpackages.ManagerDpkg] = unreadable[containerpackages.ManagerDpkg] || !valid
			dpkg = append(dpkg, packages...)
		}
	}
	if dpkgFound && !unreadable[containerpackages.ManagerDpkg] {
		inventory.Sets = append(inventory.Sets, containerpackages.NewSet(containerpackages.ManagerDpkg, dpkg))
	}
	// The apk database is one file; anything else at its path is unreadable.
	if apk := files["/lib/apk/db/installed"]; len(apk) > 1 {
		unreadable[containerpackages.ManagerApk] = true
	} else if len(apk) == 1 {
		packages, valid := containerpackages.ParseApkInstalled(apk[0])
		if valid {
			inventory.Sets = append(inventory.Sets, containerpackages.NewSet(containerpackages.ManagerApk, packages))
		} else {
			unreadable[containerpackages.ManagerApk] = true
		}
	}
	for _, manager := range []string{containerpackages.ManagerDpkg, containerpackages.ManagerApk} {
		if unreadable[manager] {
			inventory.Unreadable = append(inventory.Unreadable, manager)
		}
	}
	return inventory
}

// copyFromContainer streams one path out of the container as a tar archive and
// returns the regular files in it. A path the container does not have is not
// found; an archive above the bound is an overflow (its content is unknown).
func copyFromContainer(ctx context.Context, id, source string) ([][]byte, bool, bool, error) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		return nil, false, false, errors.New("docker is not available on this node")
	}
	if err := containerruntime.EngineMayBeAsked(ctx); err != nil {
		return nil, false, false, err
	}
	runCtx, cancel := context.WithTimeout(ctx, containerPackagesCopyTimeout)
	defer cancel()
	process := exec.CommandContext(runCtx, docker, "cp", id+":"+source, "-") // #nosec G204 -- fixed executable, validated ID and a constant path.
	process.Env = []string{"LC_ALL=C", "LANG=C", "PATH=" + os.Getenv("PATH")}
	var stdout, stderr bytes.Buffer
	// The copy stops the moment the archive passes the bound.
	writer := &cappedWriter{buffer: &stdout, limit: containerPackagesCopyLimit, stop: cancel}
	process.Stdout = writer
	process.Stderr = &limitedWriter{buffer: &stderr, remaining: 16 << 10}
	runErr := process.Run()
	if writer.overflow {
		return nil, true, true, nil
	}
	if runErr != nil {
		message := strings.ToLower(stderr.String())
		if strings.Contains(message, "could not find") || strings.Contains(message, "no such file") || strings.Contains(message, "not found") {
			return nil, false, false, nil
		}
		return nil, false, false, fmt.Errorf("copy %s from the container: %s", source, strings.TrimSpace(stderr.String()))
	}
	files, complete := readTarFiles(&stdout)
	return files, true, !complete, nil
}

// readTarFiles returns the regular files of an archive; links, directories
// and anything above the bound are skipped. complete is false for a broken
// archive, whose contents are then unknown.
func readTarFiles(archive io.Reader) ([][]byte, bool) {
	var out [][]byte
	reader := tar.NewReader(archive)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return out, true
		}
		if err != nil {
			return nil, false
		}
		if header.Typeflag != tar.TypeReg || header.Size > containerPackagesCopyLimit || strings.Contains(path.Clean(header.Name), "..") {
			continue
		}
		content, err := io.ReadAll(io.LimitReader(reader, header.Size))
		if err != nil || int64(len(content)) != header.Size {
			return nil, false
		}
		out = append(out, content)
	}
}

// cappedWriter keeps at most limit bytes and calls stop once more arrive.
type cappedWriter struct {
	buffer   *bytes.Buffer
	limit    int
	stop     func()
	overflow bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if w.overflow {
		return 0, errors.New("copy bound reached")
	}
	if w.buffer.Len()+len(p) > w.limit {
		w.overflow = true
		w.stop()
		return 0, errors.New("copy bound reached")
	}
	return w.buffer.Write(p)
}
