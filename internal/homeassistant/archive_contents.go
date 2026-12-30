package homeassistant

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
)

const (
	archiveYAMLLimit     = 4 * 1024 * 1024
	archiveYAMLTotal     = 64 * 1024 * 1024
	archiveRegistryLimit = 128 * 1024 * 1024
	archiveMemberLimit   = 2_000_000
	archiveManifestLimit = 1024 * 1024
)

// archiveContents is what the encrypted copy itself says. It is read in memory
// away from the source; nothing decrypted is written to disk or returned.
type archiveContents struct {
	CoreVersion    string
	ExcludesDB     bool
	files          map[string]int64
	yaml           map[string][]byte
	storage        map[string][]byte
	sqlite         map[string]bool
	links          map[string]string
	skippedYAML    []string
	yamlTotalBytes int64
	access         httpAccess
}

// readContainerArchive opens a native Core backup with the separately held key
// and reads it to the last authenticated byte.
func readContainerArchive(source io.Reader, password string) (*archiveContents, error) {
	outer := tar.NewReader(source)
	var out *archiveContents
	var opened bool
	for {
		header, err := outer.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errArchiveDamaged
		}
		switch path.Clean(header.Name) {
		case "backup.json":
			if out != nil {
				return nil, errArchiveDamaged
			}
			if out, err = readArchiveManifest(outer); err != nil {
				return nil, err
			}
		case "homeassistant.tar.gz":
			// Core writes the manifest first, so its absence here is damage.
			if out == nil || opened {
				return nil, errArchiveDamaged
			}
			opened = true
			if err = out.readConfiguration(outer, password); err != nil {
				return nil, err
			}
		default:
			// Add-ons and folders exist only in Supervisor backups.
			return nil, errArchiveFormat
		}
	}
	if out == nil || !opened {
		return nil, errArchiveDamaged
	}
	return out, nil
}

func readArchiveManifest(r io.Reader) (*archiveContents, error) {
	raw, err := io.ReadAll(io.LimitReader(r, archiveManifestLimit+1))
	if err != nil || len(raw) > archiveManifestLimit {
		return nil, errArchiveDamaged
	}
	var manifest struct {
		Compressed    bool `json:"compressed"`
		Protected     bool `json:"protected"`
		HomeAssistant struct {
			Version         string `json:"version"`
			ExcludeDatabase bool   `json:"exclude_database"`
		} `json:"homeassistant"`
	}
	if json.Unmarshal(raw, &manifest) != nil || manifest.HomeAssistant.Version == "" {
		return nil, errArchiveDamaged
	}
	if !manifest.Protected || !manifest.Compressed {
		return nil, errArchiveFormat
	}
	return &archiveContents{CoreVersion: manifest.HomeAssistant.Version, ExcludesDB: manifest.HomeAssistant.ExcludeDatabase,
		files: map[string]int64{}, yaml: map[string][]byte{}, storage: map[string][]byte{}, sqlite: map[string]bool{}, links: map[string]string{}}, nil
}

func (a *archiveContents) readConfiguration(r io.Reader, password string) error {
	plain, err := openSecureTar(r, password)
	if err != nil {
		return err
	}
	compressed := bufio.NewReader(plain)
	unzipped, err := gzip.NewReader(compressed)
	if err != nil {
		return errArchiveDamaged
	}
	if err = a.readMembers(tar.NewReader(unzipped)); err != nil {
		return err
	}
	// The tar ends before the gzip checksum and the final authenticated chunk.
	if _, err = io.Copy(io.Discard, unzipped); err != nil { //nolint:gosec // Discarded; the archive is bounded by its 32 GiB store limit and the request context.
		return errArchiveDamaged
	}
	if _, err = io.Copy(io.Discard, compressed); err != nil {
		return errArchiveDamaged
	}
	return nil
}

func (a *archiveContents) readMembers(inner *tar.Reader) error {
	for members := 0; ; members++ {
		header, err := inner.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil || members > archiveMemberLimit {
			return errArchiveDamaged
		}
		name, inside := strings.CutPrefix(path.Clean(header.Name), "data/")
		if !inside {
			continue
		}
		switch header.Typeflag {
		case tar.TypeReg:
			if err = a.readFile(inner, name, header.Size); err != nil {
				return err
			}
		case tar.TypeSymlink:
			a.links[name] = header.Linkname
		case tar.TypeLink:
			// A hard link carries no bytes of its own; Core restores it from its
			// target, which has to be in the same archive.
			target, ok := strings.CutPrefix(path.Clean(header.Linkname), "data/")
			size, present := a.files[target]
			if !ok || !present {
				return errArchiveDamaged
			}
			a.linkFile(name, target, size)
		}
	}
}

func (a *archiveContents) linkFile(name, target string, size int64) {
	a.files[name] = size
	if raw, ok := a.yaml[target]; ok {
		a.yaml[name] = raw
	}
	if raw, ok := a.storage[target]; ok {
		a.storage[name] = raw
	}
	a.sqlite[name] = a.sqlite[target]
}

// wantedStorage is the native state a restored instance cannot do without, plus
// what names the external parts.
var wantedStorage = []string{
	".storage/auth", ".storage/core.area_registry", ".storage/core.config_entries", ".storage/core.device_registry",
	".storage/core.entity_registry", ".storage/core.floor_registry", ".storage/http", restoreStateFile,
}

const restoreStateFile = ".storage/core.restore_state"

func (a *archiveContents) readFile(r io.Reader, name string, size int64) error {
	a.files[name] = size
	if slices.Contains(wantedStorage, name) {
		if size > archiveRegistryLimit {
			return errArchiveDamaged
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			return errArchiveDamaged
		}
		a.storage[name] = raw
		return nil
	}
	if strings.HasSuffix(name, ".yaml") && !strings.HasPrefix(name, "custom_components/") && !strings.HasPrefix(name, "blueprints/") {
		if size > archiveYAMLLimit || a.yamlTotalBytes+size > archiveYAMLTotal {
			a.skippedYAML = append(a.skippedYAML, name)
			return nil
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			return errArchiveDamaged
		}
		a.yamlTotalBytes += size
		a.yaml[name] = raw
		return nil
	}
	head := make([]byte, 16)
	if n, _ := io.ReadFull(r, head); n == len(head) {
		a.sqlite[name] = bytes.Equal(head, []byte("SQLite format 3\x00"))
	}
	return nil
}
