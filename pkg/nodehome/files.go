package nodehome

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ResolvedPlan is the plan a home was last generated from, relative to its
// folder.
const ResolvedPlan = "deploy/.stackkit/resolved-plan.json"

// MaxRecordBytes bounds one record StackKits keeps in a home.
const MaxRecordBytes = 32 << 20

// ReadFile reads one bounded regular file of a home. It follows no link and
// never leaves the folder, whatever an account that can change the folder
// swaps in meanwhile.
func ReadFile(folder, relative string, limit int64) ([]byte, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return ReadFileIn(root, relative, limit)
}

// ReadFileIn is ReadFile inside a folder that is already open.
func ReadFileIn(root *os.Root, relative string, limit int64) ([]byte, error) {
	parts := strings.Split(filepath.ToSlash(relative), "/")
	var named os.FileInfo
	for i := range parts {
		info, err := root.Lstat(filepath.Join(parts[:i+1]...))
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a link", relative)
		}
		named = info
	}
	file, err := root.Open(filepath.Join(parts...))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(named, info) || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, fmt.Errorf("%s is not a bounded regular file", relative)
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

// OpenFolder opens a home's folder by walking down from the root of the disk.
// No step may be a link, so a folder that was swapped for a link to a saved
// copy of the home is not opened.
func OpenFolder(folder string) (*os.Root, error) {
	if !filepath.IsAbs(folder) || filepath.Clean(folder) != folder {
		return nil, errors.New("invalid home folder")
	}
	volume := filepath.VolumeName(folder) + string(filepath.Separator)
	root, err := os.OpenRoot(volume)
	if err != nil {
		return nil, err
	}
	for step := range strings.SplitSeq(strings.TrimPrefix(folder, volume), string(filepath.Separator)) {
		if step == "" {
			continue
		}
		next, err := openStep(root, step)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		root = next
	}
	return root, nil
}

func openStep(parent *os.Root, name string) (*os.Root, error) {
	named, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	next, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if opened, err := next.Stat("."); err != nil || !os.SameFile(named, opened) {
		_ = next.Close()
		return nil, fmt.Errorf("%s is not a real folder", name)
	}
	return next, nil
}
