package httpguard

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// HostObservedOS is the operating system the host states about itself in
// os-release. Host.OS and Host.OSVersion are display labels: they name Windows
// and macOS the same way and follow other files (a Debian point release, a
// renamed Red Hat), so they never prove a distribution.
type HostObservedOS struct {
	Family       string `json:"family"`
	Distribution string `json:"distribution"`
	Version      string `json:"version"`
}

var (
	osDistributionPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	osVersionPattern      = regexp.MustCompile(`^[^\s]{1,64}$`)
)

// SanitizeHostObservedOS keeps a complete Linux observation in the form the
// StackKits Inventory accepts and drops everything else.
func SanitizeHostObservedOS(system *HostObservedOS) *HostObservedOS {
	if system == nil || system.Family != "linux" ||
		!osDistributionPattern.MatchString(system.Distribution) || !osVersionPattern.MatchString(system.Version) {
		return nil
	}
	clean := *system
	return &clean
}

// observeHostOS reads os-release of a Linux host. Another system, a rolling
// release without VERSION_ID and an unreadable file stay unobserved. Inside an
// application container the file describes the image, not the host.
func observeHostOS() *HostObservedOS {
	if runtime.GOOS != "linux" {
		return nil
	}
	etc := strings.TrimSpace(os.Getenv("HOST_ETC"))
	if etc == "" {
		for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
			if _, err := os.Stat(marker); err == nil {
				return nil
			}
		}
		etc = "/etc"
	}
	raw, err := os.ReadFile(filepath.Join(etc, "os-release")) // #nosec G304 G703 -- fixed name in the host's own etc directory.
	if err != nil {
		return nil
	}
	return parseHostOSRelease(string(raw))
}

// parseHostOSRelease reads ID and VERSION_ID the way StackKits does on the node.
func parseHostOSRelease(raw string) *HostObservedOS {
	values := map[string]string{}
	for line := range strings.SplitSeq(raw, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			values[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return SanitizeHostObservedOS(&HostObservedOS{
		Family:       "linux",
		Distribution: strings.ToLower(strings.TrimSpace(values["ID"])),
		Version:      strings.TrimSpace(values["VERSION_ID"]),
	})
}
