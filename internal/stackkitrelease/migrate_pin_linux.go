package stackkitrelease

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/kombifyio/homelab/internal/privatefs"
)

func MigrateInstalledPublicPin(path string) error {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return err
	}
	runtimeRoot := filepath.Dir(absPath)
	root, err := os.OpenRoot(runtimeRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := privatefs.CheckRoot(root); err != nil {
		return err
	}
	name := filepath.Base(absPath)
	info, err := installedPublicFile(root, name)
	if err != nil {
		return err
	}
	data, err := readBoundedRootRegularFile(root, info, name, maxPinBytes)
	if err != nil {
		return err
	}
	var pin Pin
	if err := decodeStrict(data, &pin); err != nil {
		return err
	}
	if pin.SchemaVersion != preRenamePublicPinSchema {
		return pin.validate()
	}
	pin.SchemaVersion = PinSchemaVersion
	if err := pin.validate(); err != nil {
		return err
	}
	binary := filepath.Join("bin", "stackkit")
	if filepath.Clean(pin.BinaryPath) != filepath.Join(runtimeRoot, binary) {
		return fmt.Errorf("installed StackKits pin points outside the runtime root")
	}
	if _, err := installedPublicFile(root, binary); err != nil {
		return err
	}
	if _, err := resolveArtifactPin(pin, absPath); err != nil {
		return err
	}
	updated, err := json.MarshalIndent(pin, "", "  ")
	if err != nil {
		return err
	}
	return privatefs.Replace(root, name, append(updated, '\n'), info.Mode().Perm())
}

func readBoundedRootRegularFile(root *os.Root, expected os.FileInfo, name string, limit int64) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(expected, opened) || opened.Size() != expected.Size() {
		return nil, fmt.Errorf("%s changed before it was read", name)
	}
	return readBoundedOpenedRegularFile(file, opened, name, limit)
}

func installedPublicFile(root *os.Root, name string) (os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || int64(stat.Uid) != int64(os.Geteuid()) || stat.Nlink != 1 || info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("installed StackKits file %s must be a protected regular file owned by the executor user", name)
	}
	return info, nil
}
