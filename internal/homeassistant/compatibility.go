package homeassistant

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// CoreVersion is a Home Assistant Core release in CalVer form (YYYY.M.P).
type CoreVersion struct {
	Year  int
	Month int
	Patch int
}

// Supported Home Assistant Core range. Home Assistant ships the native
// mcp_server integration from 2025.2 on, so older releases cannot expose the
// MCP endpoint this boundary probes.
//
// MaxExclusiveCoreVersion uses Month: 0 as an exclusive upper-bound sentinel
// that sorts below every valid 2028 release (2028.1.0+); "2028.0.0" itself is
// not a valid CalVer month and fails closed as version_invalid.
//
// SupportedCoreVersionRange is derived directly from these bounds so there is a
// single source of truth.
var (
	MinSupportedCoreVersion   = CoreVersion{Year: 2025, Month: 2, Patch: 0}
	MaxExclusiveCoreVersion   = CoreVersion{Year: 2028, Month: 0, Patch: 0}
	SupportedCoreVersionRange = fmt.Sprintf(
		">=%d.%d.%d <%d.%d.%d",
		MinSupportedCoreVersion.Year, MinSupportedCoreVersion.Month, MinSupportedCoreVersion.Patch,
		MaxExclusiveCoreVersion.Year, MaxExclusiveCoreVersion.Month, MaxExclusiveCoreVersion.Patch,
	)
)

// Localized reason keys. Only keys leave this package, never English prose.
const (
	reasonCompatReady                = "homelab.homeassistant.compat.ready"
	reasonCompatVersionUnsupported   = "homelab.homeassistant.compat.version_unsupported"
	reasonCompatVersionInvalid       = "homelab.homeassistant.compat.version_invalid"
	reasonCompatMCPIntegrationAbsent = "homelab.homeassistant.compat.mcp_integration_missing"
	reasonCompatMCPEndpointDown      = "homelab.homeassistant.compat.mcp_endpoint_unreachable"
)

// ParseCoreVersion parses a strict Home Assistant Core version, YYYY.M.P with
// a four-digit year, a month from 1 to 12 and a non-negative patch. Anything
// else fails closed: pre-release and development suffixes (2026.9.4b0,
// 2026.9.4.dev0), extra segments and non-numeric parts are rejected rather than
// guessed at.
func ParseCoreVersion(raw string) (CoreVersion, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return CoreVersion{}, errors.New("home Assistant Core version is not YYYY.M.P")
	}
	if len(parts[0]) != 4 || !isDigits(parts[0]) || !isDigits(parts[1]) || !isDigits(parts[2]) {
		return CoreVersion{}, errors.New("home Assistant Core version has a non-numeric part")
	}
	year, err := strconv.Atoi(parts[0])
	if err != nil {
		return CoreVersion{}, errors.New("home Assistant Core version year is invalid")
	}
	month, err := strconv.Atoi(parts[1])
	if err != nil || month < 1 || month > 12 {
		return CoreVersion{}, errors.New("home Assistant Core version month is invalid")
	}
	patch, err := strconv.Atoi(parts[2])
	if err != nil || patch < 0 {
		return CoreVersion{}, errors.New("home Assistant Core version patch is invalid")
	}
	return CoreVersion{Year: year, Month: month, Patch: patch}, nil
}

// Compare orders two versions: -1 when v is older, 0 when equal, 1 when newer.
func (v CoreVersion) Compare(other CoreVersion) int {
	switch {
	case v.Year != other.Year:
		return compareInt(v.Year, other.Year)
	case v.Month != other.Month:
		return compareInt(v.Month, other.Month)
	default:
		return compareInt(v.Patch, other.Patch)
	}
}

// IsSupportedCoreVersion parses raw and reports whether it falls inside the
// supported range. A parse error is returned alongside a zero version and
// false, so callers fail closed on malformed input.
func IsSupportedCoreVersion(raw string) (CoreVersion, bool, error) {
	version, err := ParseCoreVersion(raw)
	if err != nil {
		return CoreVersion{}, false, err
	}
	supported := version.Compare(MinSupportedCoreVersion) >= 0 && version.Compare(MaxExclusiveCoreVersion) < 0
	return version, supported, nil
}

// CoreCompatibility is the read-only result of comparing an observed Home
// Assistant Core to the supported range and the runtime capabilities the MCP
// integration needs.
type CoreCompatibility struct {
	SupportedRange       string `json:"supported_range"`
	ObservedVersion      string `json:"observed_version"`
	VersionSupported     bool   `json:"version_supported"`
	MCPIntegrationLoaded bool   `json:"mcp_integration_loaded"`
	MCPEndpointReachable *bool  `json:"mcp_endpoint_reachable,omitempty"`
	Ready                bool   `json:"ready"`
	ReasonKey            string `json:"reason_key,omitempty"`
}

// EvaluateCoreCompatibility derives compatibility from an observed Core
// version, its loaded components and, when it was probed, whether the MCP
// endpoint answered. It is pure and deterministic, and fails closed: an
// unparseable or unsupported version, a missing mcp_server integration or a
// proved unreachable endpoint is never Ready. A nil endpoint pointer means the
// endpoint was not probed, which does not by itself block readiness.
func EvaluateCoreCompatibility(rawVersion string, components []string, mcpEndpointReachable *bool) CoreCompatibility {
	observed := strings.TrimSpace(rawVersion)
	out := CoreCompatibility{
		SupportedRange:       SupportedCoreVersionRange,
		ObservedVersion:      observed,
		MCPEndpointReachable: mcpEndpointReachable,
	}
	for _, component := range components {
		if component == "mcp_server" {
			out.MCPIntegrationLoaded = true
			break
		}
	}
	_, supported, err := IsSupportedCoreVersion(observed)
	switch {
	case err != nil:
		out.VersionSupported = false
		out.ReasonKey = reasonCompatVersionInvalid
	case !supported:
		out.VersionSupported = false
		out.ReasonKey = reasonCompatVersionUnsupported
	default:
		out.VersionSupported = true
	}
	if out.VersionSupported {
		switch {
		case !out.MCPIntegrationLoaded:
			out.ReasonKey = reasonCompatMCPIntegrationAbsent
		case mcpEndpointReachable != nil && !*mcpEndpointReachable:
			out.ReasonKey = reasonCompatMCPEndpointDown
		default:
			out.ReasonKey = reasonCompatReady
		}
	}
	out.Ready = out.VersionSupported && out.MCPIntegrationLoaded && (mcpEndpointReachable == nil || *mcpEndpointReachable)
	return out
}

// ReasonVersionUnsupported is the closed conflict reason_code emitted whenever
// a Home Assistant Core version is outside SupportedCoreVersionRange or cannot
// be read as a supported production release.
const ReasonVersionUnsupported = "home_assistant_version_unsupported"

// UnsupportedVersionMessage is shared by the connection and the worker.
var UnsupportedVersionMessage = "The Home Assistant version is missing or unsupported. Nothing was changed. Supported Core versions are " + SupportedCoreVersionRange + "."

// ErrVersionUnsupported refuses a Home Assistant whose Core version is outside the
// supported range or cannot be read.
var ErrVersionUnsupported = errors.New("home Assistant Core version is unsupported or unreadable")

// RequireSupportedCoreVersion enforces a supported production Home Assistant
// Core release (strict YYYY.M.P inside SupportedCoreVersionRange).
func RequireSupportedCoreVersion(raw string) error {
	if _, supported, err := IsSupportedCoreVersion(strings.TrimSpace(raw)); err != nil || !supported {
		return ErrVersionUnsupported
	}
	return nil
}

// RequireSupportedVersion refuses to link, attach or report as healthy what runs an
// unsupported Core. A probe alone stays possible and names the reason itself.
func (o Observation) RequireSupportedVersion() error {
	return RequireSupportedCoreVersion(o.CoreVersion)
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func compareInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
