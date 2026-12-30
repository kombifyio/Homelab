package guardlayout

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/internal/privatefs"
)

func discardPreparedTrial(opts *Options, id string) error {
	trial, err := readLayoutTrial(opts)
	if err != nil {
		return err
	}
	if trial.ID != id || trial.Phase != "prepared" {
		return errors.New("layout preparation authority changed")
	}
	root, err := privatefs.Open(opts.path(ExecutorStateDir))
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(layoutTrialFile)
}

// layoutTrial is protected lifecycle metadata, never a copy of key/journal
// bytes. The shared handoff marker cannot authorize an ownership change.
type layoutTrial struct {
	ID             string `json:"id"`
	Root           string `json:"root"`
	UID, GID       int
	Legacy         bool              `json:"legacy"`
	Phase          string            `json:"phase"`
	CustodyStarted bool              `json:"custody_started"`
	StartAttempted bool              `json:"start_attempted"`
	Params         UnitParams        `json:"params"`
	Ownership      []layoutOwnership `json:"ownership"`
}

type layoutOwnership struct {
	Path     string `json:"path"`
	UID, GID int
	Mode     os.FileMode `json:"mode"`
	Device   uint64      `json:"device"`
	Inode    uint64      `json:"inode"`
}

func layoutRoot(opts *Options) (*os.Root, error) {
	path := opts.Root
	if path == "" {
		path = "/"
	}
	return os.OpenRoot(path)
}

func validCustodyPath(path string) bool {
	return path == "etc/homelab" || path == "etc/homelab/agent-enrollment.json" || path == "var/lib/homelab" ||
		path == "usr/local/libexec" || path == "var/lib/homelab/guard" || path == "var/lib/homelab/guard-handoff" ||
		strings.HasPrefix(path, "var/lib/homelab/guard/") || strings.HasPrefix(path, "var/lib/homelab/guard-handoff/")
}

func captureLayoutTrial(opts *Options, id string, uid, gid int, params UnitParams, legacy bool) (layoutTrial, error) {
	root, err := layoutRoot(opts)
	if err != nil {
		return layoutTrial{}, err
	}
	defer root.Close()
	trial := layoutTrial{ID: id, Root: root.Name(), UID: uid, GID: gid, Legacy: legacy, Phase: "prepared", Params: params}
	appendEntry := func(path string, info fs.FileInfo) error {
		if info.Mode().IsRegular() && info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			return fmt.Errorf("custody data %s must not carry executable privilege bits", path)
		}
		owner, group, err := ownershipIDs(info)
		if err != nil {
			return err
		}
		device, inode, err := ownershipIdentity(info)
		if err != nil {
			return err
		}
		trial.Ownership = append(trial.Ownership, layoutOwnership{Path: path, UID: owner, GID: group, Mode: info.Mode(), Device: device, Inode: inode})
		return nil
	}
	for _, path := range []string{"etc/homelab", "var/lib/homelab", "usr/local/libexec", "etc/homelab/agent-enrollment.json", "var/lib/homelab/guard", "var/lib/homelab/guard-handoff"} {
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return layoutTrial{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 || (path == "etc/homelab/agent-enrollment.json" && (!info.Mode().IsRegular() || linkCount(info) > 1)) {
			return layoutTrial{}, fmt.Errorf("unsafe custody root %s", path)
		}
		if err := appendEntry(path, info); err != nil {
			return layoutTrial{}, err
		}
		if path != "var/lib/homelab/guard" && path != "var/lib/homelab/guard-handoff" {
			continue
		}
		if err := fs.WalkDir(root.FS(), path, func(entryPath string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entryPath == path {
				return nil
			}
			info, err := root.Lstat(entryPath)
			if err != nil {
				return err
			}
			return appendEntry(entryPath, info)
		}); err != nil {
			return layoutTrial{}, err
		}
	}
	return trial, nil
}

func writeLayoutTrial(opts *Options, trial layoutTrial) error {
	root, err := privatefs.Open(opts.path(ExecutorStateDir))
	if err != nil {
		return err
	}
	defer root.Close()
	previous, err := readLayoutTrial(opts)
	if err != nil {
		return err
	}
	if previous.ID != trial.ID {
		return errors.New("layout trial authority changed")
	}
	data, err := json.Marshal(trial)
	if err != nil {
		return err
	}
	return privatefs.Replace(root, layoutTrialFile, data, 0o600)
}

func reserveLayoutTrial(opts *Options, trial layoutTrial) error {
	data, err := json.Marshal(trial)
	if err != nil {
		return err
	}
	root, err := privatefs.Open(opts.path(ExecutorStateDir))
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := privatefs.OpenFile(root, layoutTrialFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := func(cause error) error { return errors.Join(cause, file.Close(), root.Remove(layoutTrialFile)) }
	if _, err := file.Write(data); err != nil {
		return cleanup(err)
	}
	if err := file.Sync(); err != nil {
		return cleanup(err)
	}
	if err := file.Close(); err != nil {
		return errors.Join(err, root.Remove(layoutTrialFile))
	}
	return nil
}

func readLayoutTrial(opts *Options) (layoutTrial, error) {
	root, err := privatefs.Open(opts.path(ExecutorStateDir))
	if err != nil {
		return layoutTrial{}, err
	}
	defer root.Close()
	data, err := privatefs.ReadFile(root, layoutTrialFile)
	if err != nil {
		return layoutTrial{}, err
	}
	var trial layoutTrial
	if err := json.Unmarshal(data, &trial); err != nil {
		return trial, err
	}
	anchor, err := layoutRoot(opts)
	if err != nil {
		return trial, err
	}
	defer anchor.Close()
	if trial.Root != anchor.Name() || trial.ID == "" || (trial.Phase != "prepared" && trial.Phase != "transferring" && trial.Phase != "trial" && trial.Phase != "committed" && trial.Phase != "rolled_back") {
		return trial, errors.New("layout trial does not bind this installation")
	}
	for _, entry := range trial.Ownership {
		if !validCustodyPath(entry.Path) || filepath.ToSlash(filepath.Clean(entry.Path)) != entry.Path || entry.UID < 0 || entry.GID < 0 {
			return trial, errors.New("layout ownership metadata escapes its installation custody")
		}
	}
	return trial, nil
}
