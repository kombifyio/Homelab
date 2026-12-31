package nodehome

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ResolvedPlan is the plan a home was last generated from, relative to its
// folder.
const ResolvedPlan = "deploy/.stackkit/resolved-plan.json"

// MaxRecordBytes bounds one record StackKits keeps in a home.
const MaxRecordBytes = 32 << 20

// maxSpecBytes bounds one StackSpec.
const maxSpecBytes = 2 << 20

// AppliedSpecPath is the name of the StackSpec the home in folder was applied
// from. The CLI's own default names it only on a home its owner installed; a
// question under that name about a home Homelab installed is answered from a
// description that was never applied, or from none.
//
// The address binding, a rollout that ended early and a later change of the
// address each leave a StackSpec behind. Of several, the plan of the last
// completed Apply decides: it carries the hash of the document StackKits wrote.
// A document its owner wrote by hand has another hash, and so has every one
// while a new plan is generated and not yet applied; then the address decides.
func AppliedSpecPath(folder string) string {
	present := slices.DeleteFunc([]string{AddressBoundSpecPath, CanonicalSpecPath, SpecPath}, func(name string) bool {
		info, err := os.Lstat(filepath.Join(folder, name))
		return err != nil || !info.Mode().IsRegular()
	})
	switch len(present) {
	case 0:
		return SpecPath
	case 1:
		return present[0]
	}
	type address struct {
		Base   string `json:"base" yaml:"base"`
		Prefix string `json:"subdomainPrefix" yaml:"subdomainPrefix"`
	}
	var access struct {
		PlanHash string `json:"planHash"`
		Domain   string `json:"domain"`
	}
	var plan struct {
		PlanHash string `json:"planHash"`
		SpecHash string `json:"specHash"`
		Network  struct {
			Configuration struct {
				Domain address `json:"domain"`
			} `json:"configuration"`
		} `json:"network"`
	}
	if raw, err := ReadFile(folder, AccessManifest, MaxRecordBytes); err != nil || json.Unmarshal(raw, &access) != nil {
		return present[0]
	}
	raw, err := ReadFile(folder, ResolvedPlan, MaxRecordBytes)
	applied := err == nil && json.Unmarshal(raw, &plan) == nil && plan.PlanHash != "" && plan.PlanHash == access.PlanHash
	atAddress := ""
	for _, name := range present {
		var spec struct {
			Network struct {
				Domain address `yaml:"domain"`
			} `yaml:"network"`
		}
		raw, err := ReadFile(folder, name, maxSpecBytes)
		if err != nil {
			continue
		}
		if applied && fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) == plan.SpecHash {
			return name
		}
		if atAddress != "" || yaml.Unmarshal(raw, &spec) != nil {
			continue
		}
		// access.json does not carry the prefix.
		domain := spec.Network.Domain
		base := strings.TrimSpace(domain.Base)
		if applied && domain == plan.Network.Configuration.Domain || !applied && base != "" && strings.EqualFold(base, strings.TrimSpace(access.Domain)) {
			atAddress = name
		}
	}
	if atAddress != "" {
		return atAddress
	}
	return present[0]
}

// backupAuthorization is the record of the scheduled backup, which StackKits
// writes with every Apply, relative to the folder.
const backupAuthorization = ".stackkit/backups/schedule/authorization.json"

// ProvenSpecPath is the absolute path of the StackSpec the last completed Apply
// of the home in folder really read, or "" when no record of StackKits shows it.
// Unlike AppliedSpecPath it never takes the most likely one.
func ProvenSpecPath(folder string) string {
	var access, plan struct {
		PlanHash string `json:"planHash"`
		SpecHash string `json:"specHash"`
	}
	raw, err := ReadFile(folder, AccessManifest, MaxRecordBytes)
	if err != nil || json.Unmarshal(raw, &access) != nil || access.PlanHash == "" {
		return ""
	}
	var backup struct {
		Binding struct {
			SpecPath string `json:"specPath"`
			Lineage  struct {
				Binding struct {
					PlanHash string `json:"planHash"`
				} `json:"binding"`
			} `json:"lineage"`
		} `json:"binding"`
	}
	raw, err = ReadFile(folder, backupAuthorization, MaxRecordBytes)
	if err == nil && json.Unmarshal(raw, &backup) == nil && backup.Binding.Lineage.Binding.PlanHash == access.PlanHash && filepath.IsAbs(backup.Binding.SpecPath) {
		return filepath.Clean(backup.Binding.SpecPath)
	}
	raw, err = ReadFile(folder, ResolvedPlan, MaxRecordBytes)
	if err != nil || json.Unmarshal(raw, &plan) != nil || plan.PlanHash != access.PlanHash {
		return ""
	}
	name := AppliedSpecPath(folder)
	raw, err = ReadFile(folder, name, maxSpecBytes)
	if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != plan.SpecHash {
		return ""
	}
	return filepath.Join(folder, name)
}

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
