package guardlayout

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func restoreLayoutOwnership(opts *Options, trial layoutTrial) error {
	anchor, err := layoutRoot(opts)
	if err != nil {
		return err
	}
	defer anchor.Close()
	original := map[string]layoutOwnership{}
	for _, entry := range trial.Ownership {
		original[entry.Path] = entry
	}
	restore := func(root *os.Root, rel, path string, info fs.FileInfo) error {
		entry, captured := original[path]
		found := captured
		if !found {
			for parent := filepath.ToSlash(filepath.Dir(path)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
				if inherited, ok := original[parent]; ok {
					entry = layoutOwnership{UID: inherited.UID, GID: inherited.GID, Mode: info.Mode() &^ (os.ModeSetuid | os.ModeSetgid)}
					found = true
					break
				}
			}
		}
		if !found {
			return fmt.Errorf("no original custody authority for %s", path)
		}
		if captured && entry.Mode.Type() != info.Mode().Type() {
			return fmt.Errorf("custody inode type changed for %s", path)
		}
		if info.Mode().IsRegular() && linkCount(info) > 1 {
			uid, gid, err := ownershipIDs(info)
			if err != nil {
				return err
			}
			if uid != entry.UID || gid != entry.GID {
				return fmt.Errorf("cannot restore shared-link custody %s without changing an external inode", path)
			}
			return nil // Neither transfer nor rollback may mutate a shared inode.
		}
		mode := entry.Mode & (os.ModePerm | os.ModeSticky | os.ModeSetuid | os.ModeSetgid)
		device, inode, err := ownershipIdentity(info)
		if err != nil {
			return err
		}
		if !captured || device != entry.Device || inode != entry.Inode {
			mode &^= os.ModeSetuid | os.ModeSetgid
		}
		return restoreOwnershipAt(root, rel, info, entry.UID, entry.GID, mode, opts.ChownBeneath)
	}
	for _, path := range []string{"etc/homelab", "var/lib/homelab", "usr/local/libexec", "etc/homelab/agent-enrollment.json", "var/lib/homelab/guard", "var/lib/homelab/guard-handoff"} {
		info, err := anchor.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if path != "var/lib/homelab/guard" && path != "var/lib/homelab/guard-handoff" {
			parent, err := anchor.OpenRoot(filepath.Dir(path))
			if err != nil {
				return err
			}
			err = restore(parent, filepath.Base(path), path, info)
			_ = parent.Close()
			if err != nil {
				return err
			}
			continue
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("custody root %s was replaced", path)
		}
		tree, err := anchor.OpenRoot(path)
		if err != nil {
			return err
		}
		// Keep every directory private to the restoring process until its
		// children are restored. A second daemon-UID process cannot redirect
		// traversal; each chmod/chown is also bound to a no-follow inode handle.
		var directories []string
		err = fs.WalkDir(tree.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			info, err := tree.Lstat(rel)
			if err != nil {
				return err
			}
			full := path
			if rel != "." {
				full += "/" + filepath.ToSlash(rel)
			}
			if entry.IsDir() {
				if err := restoreOwnershipAt(tree, rel, info, os.Geteuid(), os.Getegid(), 0o700, opts.ChownBeneath); err != nil {
					return err
				}
				directories = append(directories, rel)
				return nil
			}
			return restore(tree, rel, full, info)
		})
		if err == nil {
			for index := len(directories) - 1; index >= 0; index-- {
				rel := directories[index]
				full := path
				if rel != "." {
					full += "/" + filepath.ToSlash(rel)
				}
				info, statErr := tree.Lstat(rel)
				if statErr != nil {
					err = statErr
					break
				}
				if restoreErr := restore(tree, rel, full, info); restoreErr != nil {
					err = restoreErr
					break
				}
			}
		}
		_ = tree.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// chownTree re-owns everything below dir for the Guard user. The tree is
// writable by the daemon, so it is never walked and re-owned by path: a daemon
// that swaps a subdirectory for a symlink between the walk and the chown would
// move the ownership of a root-owned file. The walk and every chown go through
// an os.Root opened on dir, which resolves each component beneath the open
// directory and refuses to leave it, and Lchown never follows the last
// component. A regular file with more than one link is skipped: re-owning it
// would re-own the other path of the same inode (a hard link planted to a
// root-owned file).
func chownTree(opts *Options, dir string, uid, gid int) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." {
			return nil // the directory itself is re-owned by the caller, by its root-owned path
		}
		if !entry.IsDir() {
			info, statErr := root.Lstat(rel)
			if statErr != nil {
				return statErr
			}
			if info.Mode().IsRegular() && linkCount(info) > 1 {
				opts.Log.Warn("guard_layout_hardlink_not_reowned", "path", rel)
				return nil
			}
		}
		return opts.chownBeneath(root, rel, uid, gid)
	})
}
