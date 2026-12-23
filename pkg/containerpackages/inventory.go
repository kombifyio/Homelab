// Package containerpackages reads the operating-system package inventory of a
// container image from the files its package managers keep: os-release, the
// dpkg status database (Debian, Ubuntu) and the apk database (Alpine). It
// parses bytes only; it never runs anything from the image.
package containerpackages

import (
	"bufio"
	"bytes"
	"regexp"
	"sort"
	"strings"
)

// Schema names the inventory document.
const Schema = "kombify.container-packages/v1"

// Package managers an inventory can carry.
const (
	ManagerDpkg = "dpkg"
	ManagerApk  = "apk"
)

// Bounds of one inventory. A cut set is reported Truncated and is never
// treated as complete.
const (
	MaxPackages    = 4000
	maxFieldLength = 128
)

// Files is the fixed set of paths the Guard copies out of a container, in the
// order it reads them. Nothing else is ever read.
var Files = []string{
	"/etc/os-release",
	"/usr/lib/os-release",
	"/var/lib/dpkg/status",
	"/var/lib/dpkg/status.d",
	"/lib/apk/db/installed",
}

// OS is the identity os-release declares.
type OS struct {
	ID              string `json:"id,omitempty"`
	IDLike          string `json:"id_like,omitempty"`
	VersionID       string `json:"version_id,omitempty"`
	VersionCodename string `json:"version_codename,omitempty"`
	// LTS is true when VERSION names a long-term support release (Ubuntu).
	LTS bool `json:"lts,omitempty"`
}

// Package is one installed package. Source and SourceVersion name the source
// package (dpkg Source:, apk origin) advisories are published for.
type Package struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	Source        string `json:"source,omitempty"`
	SourceVersion string `json:"source_version,omitempty"`
}

// PackageSet is the inventory of one package manager.
type PackageSet struct {
	Manager   string    `json:"manager"`
	Packages  []Package `json:"packages"`
	Truncated bool      `json:"truncated,omitempty"`
}

// Inventory is what one container's files say about its packages.
type Inventory struct {
	Schema string       `json:"schema"`
	OS     OS           `json:"os"`
	Sets   []PackageSet `json:"sets"`
	// Unreadable names package databases that exist but could not be read in
	// full (too large, malformed): their packages are unknown, not absent.
	Unreadable []string `json:"unreadable,omitempty"`
}

var safeField = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+~:_@-]*$`)

func clean(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > maxFieldLength || !safeField.MatchString(value) {
		return ""
	}
	return value
}

// ParseOSRelease reads an os-release file. Every kept value is
// character-checked; anything else is dropped.
func ParseOSRelease(raw []byte) OS {
	var out OS
	_ = scanLines(raw, func(line string) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			return
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch key {
		case "ID":
			out.ID = strings.ToLower(clean(value))
		case "ID_LIKE":
			var tokens []string
			for _, token := range strings.Fields(strings.ToLower(value)) {
				if clean(token) == token && len(tokens) < 8 {
					tokens = append(tokens, token)
				}
			}
			out.IDLike = strings.Join(tokens, " ")
		case "VERSION_ID":
			out.VersionID = clean(value)
		case "VERSION_CODENAME":
			out.VersionCodename = clean(value)
		case "VERSION":
			out.LTS = strings.Contains(value, "LTS")
		}
	})
	return out
}

// maxLineLength bounds one database line; a longer line makes the database
// unreadable rather than silently short.
const maxLineLength = 64 << 10

// scanLines calls each for every line and reports whether the whole input was
// read (no line above the bound, no read error).
func scanLines(raw []byte, each func(string)) bool {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4<<10), maxLineLength)
	for scanner.Scan() {
		each(strings.TrimRight(scanner.Text(), "\r"))
	}
	return scanner.Err() == nil
}

// ParseDpkgStatus reads a dpkg status database (or one status.d file) line by
// line, keeping only Package, Status, Version and Source of installed
// packages. valid is false when the input was not read completely or a
// package lacks its name or version. At most MaxPackages+1 packages are kept,
// so a longer list is reported truncated.
func ParseDpkgStatus(raw []byte) ([]Package, bool) {
	var out []Package
	valid := true
	var name, status, version, source string
	var seen bool
	flush := func() {
		defer func() { name, status, version, source, seen = "", "", "", "", false }()
		if !seen || len(out) > MaxPackages {
			return
		}
		pkg, installed, ok := dpkgPackage(name, status, version, source)
		valid = valid && ok
		if installed && ok {
			out = append(out, pkg)
		}
	}
	complete := scanLines(raw, func(line string) {
		if strings.TrimSpace(line) == "" {
			flush()
			return
		}
		if line[0] == ' ' || line[0] == '\t' {
			return
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Package":
			name, seen = value, true
		case "Status":
			status = value
		case "Version":
			version = value
		case "Source":
			source = value
		}
	})
	flush()
	return out, valid && complete
}

// dpkgPackage builds one package of a paragraph. installed is false for a
// package that is not installed; ok is false for an installed package without
// a usable name or version.
func dpkgPackage(name, status, version, source string) (Package, bool, bool) {
	fields := strings.Fields(status)
	// status.d files carry no Status: they list installed packages only.
	if len(fields) > 0 && (len(fields) != 3 || fields[2] != "installed") {
		return Package{}, false, true
	}
	pkg := Package{Name: clean(name), Version: clean(version)}
	if pkg.Name == "" || pkg.Version == "" {
		return Package{}, true, false
	}
	if source != "" {
		sourceName, sourceVersion, _ := strings.Cut(source, " ")
		pkg.Source = clean(sourceName)
		pkg.SourceVersion = clean(strings.Trim(strings.TrimSpace(sourceVersion), "()"))
	}
	return pkg, true, true
}

// ParseApkInstalled reads the apk installed database line by line, keeping
// only P (name), V (version) and o (origin). Same validity and bound as
// ParseDpkgStatus.
func ParseApkInstalled(raw []byte) ([]Package, bool) {
	var out []Package
	valid := true
	var pkg Package
	var seen bool
	flush := func() {
		defer func() { pkg, seen = Package{}, false }()
		if !seen || len(out) > MaxPackages {
			return
		}
		if pkg.Name == "" || pkg.Version == "" {
			valid = false
			return
		}
		out = append(out, pkg)
	}
	complete := scanLines(raw, func(line string) {
		if strings.TrimSpace(line) == "" {
			flush()
			return
		}
		if len(line) < 2 || line[1] != ':' {
			return
		}
		switch line[0] {
		case 'P':
			seen = true
			pkg.Name = clean(line[2:])
		case 'V':
			pkg.Version = clean(line[2:])
		case 'o':
			pkg.Source = clean(line[2:])
		}
	})
	flush()
	return out, valid && complete
}

// NewSet returns a sorted, bounded package set.
func NewSet(manager string, packages []Package) PackageSet {
	sort.Slice(packages, func(i, j int) bool {
		if packages[i].Name != packages[j].Name {
			return packages[i].Name < packages[j].Name
		}
		return packages[i].Version < packages[j].Version
	})
	set := PackageSet{Manager: manager, Packages: packages}
	if len(set.Packages) > MaxPackages {
		set.Packages, set.Truncated = set.Packages[:MaxPackages], true
	}
	if set.Packages == nil {
		set.Packages = []Package{}
	}
	return set
}

// Validate bounds an inventory received from a node before it is used.
func (inv Inventory) Validate() bool {
	if inv.Schema != Schema || len(inv.Sets) > 2 || len(inv.Unreadable) > 2 || !inv.OS.valid() {
		return false
	}
	for _, set := range inv.Sets {
		if !set.valid() {
			return false
		}
	}
	for _, name := range inv.Unreadable {
		if name != ManagerDpkg && name != ManagerApk {
			return false
		}
	}
	return true
}

func (o OS) valid() bool {
	if !cleanOrEmpty(o.ID) || !cleanOrEmpty(o.VersionID) || !cleanOrEmpty(o.VersionCodename) || len(o.IDLike) > maxFieldLength {
		return false
	}
	for _, token := range strings.Fields(o.IDLike) {
		if clean(token) != token {
			return false
		}
	}
	return true
}

func (set PackageSet) valid() bool {
	if (set.Manager != ManagerDpkg && set.Manager != ManagerApk) || len(set.Packages) > MaxPackages {
		return false
	}
	for _, p := range set.Packages {
		if p.Name == "" || p.Version == "" || !cleanOrEmpty(p.Name) || !cleanOrEmpty(p.Version) || !cleanOrEmpty(p.Source) || !cleanOrEmpty(p.SourceVersion) {
			return false
		}
	}
	return true
}

func cleanOrEmpty(value string) bool { return value == "" || clean(value) == value }
