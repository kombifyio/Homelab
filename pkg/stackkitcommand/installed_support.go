package stackkitcommand

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// InstalledUpdateSupport is measured by the privileged executor under its runtime lock.
type InstalledUpdateSupport struct {
	GuardVersion       string    `json:"guard_version"`
	Version            string    `json:"version"`
	PlatformOS         string    `json:"platform_os"`
	PlatformArch       string    `json:"platform_arch"`
	ArchiveSHA256      string    `json:"archive_sha256"`
	ReleaseIndexSHA256 string    `json:"release_index_sha256"`
	MeasuredAt         time.Time `json:"measured_at"`
}

// Valid applies the same release pin checks on ingress and database readback
// and refuses non-canonical leading/trailing whitespace.
func (p *InstalledUpdateSupport) Valid() bool {
	if p == nil || p.MeasuredAt.IsZero() ||
		strings.TrimSpace(p.GuardVersion) == "" || p.GuardVersion != strings.TrimSpace(p.GuardVersion) ||
		p.Version != strings.TrimSpace(p.Version) || p.PlatformOS != strings.TrimSpace(p.PlatformOS) ||
		p.PlatformArch != strings.TrimSpace(p.PlatformArch) || p.ArchiveSHA256 != strings.TrimSpace(p.ArchiveSHA256) ||
		p.ReleaseIndexSHA256 != strings.TrimSpace(p.ReleaseIndexSHA256) {
		return false
	}
	return ValidateReleasePin(p.ReleasePin()) == nil
}

// ReleasePin returns the exact installed tuple measured under the executor lock.
func (p *InstalledUpdateSupport) ReleasePin() *agentpb.StackKitReleasePin {
	return &agentpb.StackKitReleasePin{
		Version: p.Version, PlatformOs: p.PlatformOS, PlatformArch: p.PlatformArch,
		ArchiveSha256: p.ArchiveSHA256, ReleaseIndexSha256: p.ReleaseIndexSHA256,
	}
}
