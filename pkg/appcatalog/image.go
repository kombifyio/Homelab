package appcatalog

import (
	"strconv"
	"strings"
)

// Reason codes explaining why a version or update fact is not known. They are
// the `version.reason_code` values of the service read model.
const (
	ReasonFloatingTag         = "floating_tag"
	ReasonUnparsedTag         = "unparsed_tag"
	ReasonDigestPinned        = "digest_pinned"
	ReasonRegistryUnreachable = "registry_unreachable"
	ReasonRegistryDenied      = "registry_denied"
	ReasonRegistryUnsupported = "registry_unsupported"
	ReasonNoComparableTags    = "no_comparable_tags"
	ReasonPending             = "pending"
)

// Image is a parsed container image reference.
type Image struct {
	// Registry is the normalized registry host; Docker Hub is "docker.io".
	Registry string
	// Repo is the repository path; Docker Hub official images carry "library/".
	Repo   string
	Tag    string
	Digest string
}

// isImageID matches ^(sha256:)?[0-9a-f]{12,64}$ without regexp overhead.
func isImageID(s string) bool {
	s = strings.TrimPrefix(s, "sha256:")
	if len(s) < 12 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ParseImage splits an image reference. A bare image ID (docker reports one
// when an image lost its tag) yields an empty Repo: nothing is claimed.
func ParseImage(reference string) Image {
	reference = strings.TrimSpace(reference)
	if reference == "" || isImageID(reference) {
		return Image{}
	}
	var image Image
	if before, digest, found := strings.Cut(reference, "@"); found {
		reference, image.Digest = before, digest
	}
	if slash := strings.LastIndex(reference, "/"); strings.LastIndex(reference, ":") > slash {
		colon := strings.LastIndex(reference, ":")
		reference, image.Tag = reference[:colon], reference[colon+1:]
	}
	registry, path := "docker.io", reference
	if first, rest, found := strings.Cut(reference, "/"); found &&
		(strings.ContainsAny(first, ".:") || first == "localhost") {
		registry, path = strings.ToLower(first), rest
	}
	switch registry {
	case "index.docker.io", "registry-1.docker.io":
		registry = "docker.io"
	}
	if registry == "docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	image.Registry, image.Repo = registry, strings.ToLower(path)
	return image
}

var floatingTags = map[string]bool{
	"latest": true, "stable": true, "main": true, "master": true, "edge": true, "nightly": true,
	"dev": true, "develop": true, "development": true, "release": true, "rolling": true,
	"beta": true, "alpha": true, "testing": true, "unstable": true, "canary": true, "current": true,
}

// version is a tag split into its numeric core and a variant suffix such as
// "-alpine". Only tags with the same suffix are comparable.
type version struct {
	core    [4]int
	coreLen uint8
	suffix  string
}

func parseVersion(tag string) (version, bool) {
	s := strings.TrimSpace(tag)
	if s == "" {
		return version{}, false
	}
	if s[0] == 'v' {
		s = s[1:]
		if s == "" {
			return version{}, false
		}
	}
	if s[0] < '0' || s[0] > '9' {
		return version{}, false
	}
	var out version
	pos := 0
	for comp := 0; comp < 4; comp++ {
		start := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		number, err := strconv.Atoi(s[start:pos])
		if err != nil || number < 0 {
			return version{}, false
		}
		out.core[comp] = number
		out.coreLen = uint8(comp + 1)
		if comp == 3 || pos+1 >= len(s) || s[pos] != '.' || s[pos+1] < '0' || s[pos+1] > '9' {
			break
		}
		pos++ // consume '.'
	}
	suffix := s[pos:]
	if suffix != "" {
		if strings.IndexByte(suffix, '\n') >= 0 {
			return version{}, false
		}
		if c := suffix[0]; c != '-' && c != '_' && c != '.' && c != '+' {
			// "1.2rc1" style: treat the remainder as a variant, never as the core.
			suffix = "-" + suffix
		}
		if needsLower(suffix) {
			suffix = strings.ToLower(suffix)
		}
	}
	out.suffix = suffix
	return out, true
}

func needsLower(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || c >= 0x80 {
			return true
		}
	}
	return false
}

// compare returns the ordering of two versions across length n.
func (v version) compareLen(other version, n uint8) int {
	for index := uint8(0); index < n; index++ {
		switch {
		case v.core[index] < other.core[index]:
			return -1
		case v.core[index] > other.core[index]:
			return 1
		}
	}
	return 0
}

// compare returns the ordering of two versions of equal core length.
func (v version) compare(other version) int {
	return v.compareLen(other, v.coreLen)
}

// comparable reports whether a candidate is a fair update candidate for v:
// same variant suffix and the same precision, so the floating alias "1.25" is
// never reported as outdated by "1.25.3".
func (v version) comparable(candidate version) bool {
	if candidate.suffix != v.suffix {
		return false
	}
	// A date-like leading component ("2021.12.16") is a different versioning
	// scheme from a release number, not a major version above it.
	if candidate.core[0] >= 1900 && v.core[0] < 1900 {
		return false
	}
	if v.coreLen >= 3 {
		return candidate.coreLen >= 3 && candidate.coreLen == v.coreLen
	}
	return candidate.coreLen == v.coreLen
}

// MajorAlias reports a moving tag such as v3. Two-part release lines
// such as 12.4 are separate upstream version schemes.
func (image Image) MajorAlias() bool {
	return len(image.Tag) > 1 && image.Tag[0] == 'v' && strings.Trim(image.Tag[1:], "0123456789") == ""
}

// CurrentVersion derives the running version of an image without inventing
// one. A full release tag wins over an ambiguous OCI label inherited from a
// base image. Moving aliases can use the measured label. The reason is set
// exactly when no version could be derived.
func CurrentVersion(reference, label string) (current, source, reason string) {
	image := ParseImage(reference)
	if tagged, ok := parseVersion(image.Tag); image.Repo != "" && ok && tagged.coreLen >= 3 {
		return strings.TrimPrefix(image.Tag, "v"), "image_tag", ""
	}
	if label = strings.TrimSpace(label); label != "" {
		if v, ok := parseVersion(label); ok {
			value := strings.TrimPrefix(label, "v")
			if !image.MajorAlias() || (v.coreLen >= 3 && strings.HasPrefix(value, image.Tag[1:]+".")) {
				return value, "image_label", ""
			}
		}
	}
	switch {
	case image.Repo == "":
		return "", "", ""
	case image.Tag == "" && image.Digest != "":
		return "", "", ReasonDigestPinned
	case image.Tag == "" || image.MajorAlias() || floatingTags[strings.ToLower(image.Tag)]:
		return "", "", ReasonFloatingTag
	}
	if _, ok := parseVersion(image.Tag); !ok {
		return "", "", ReasonUnparsedTag
	}
	return strings.TrimPrefix(image.Tag, "v"), "image_tag", ""
}

// preReleaseWords name a version that is not final yet. They are compared with
// whole words of the variant suffix, so "-alpine" is not an "alpha".
var preReleaseWords = map[string]bool{
	"alpha": true, "beta": true, "rc": true, "pre": true, "preview": true, "prerelease": true, "dev": true,
	"nightly": true, "snapshot": true, "canary": true, "unstable": true, "testing": true, "edge": true, "next": true,
	"a": true, "b": true, "m": true, "milestone": true,
}

// preRelease reports a tag whose variant suffix names an unfinished version,
// such as "-rc.1", "-beta2" or "-dev-alpine".
func (v version) preRelease() bool {
	for _, word := range strings.FieldsFunc(v.suffix, func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == '+' }) {
		if preReleaseWords[strings.TrimRight(word, "0123456789")] {
			return true
		}
	}
	return false
}

// SelectLatest picks the highest comparable stable tag for the running
// version, exactly as it is published. newer is true only when that tag is
// strictly greater than current; latest equals current when the running
// version is already the newest, and ok is false when no comparable tag exists
// at all. A pre-release is never offered, also not to a running pre-release of
// the same kind.
func SelectLatest(current string, tags []string) (latest string, newer, ok bool) {
	running, parsed := parseVersion(current)
	if !parsed {
		return "", false, false
	}
	var best version
	bestTag := ""
	for _, tag := range tags {
		candidate, valid := parseVersion(tag)
		if !valid || !running.comparable(candidate) || candidate.preRelease() {
			continue
		}
		if bestTag == "" || candidate.compare(best) > 0 {
			best, bestTag = candidate, tag
		}
	}
	if bestTag == "" {
		return "", false, false
	}
	if best.compare(running) > 0 {
		return bestTag, true, true
	}
	return current, false, true
}

// CompareVersions orders two plain versions ("5.1.0" vs "v5.2.0"). ok is false
// when either does not parse; missing trailing components count as zero.
func CompareVersions(a, b string) (result int, ok bool) {
	left, leftOK := parseVersion(a)
	right, rightOK := parseVersion(b)
	if !leftOK || !rightOK {
		return 0, false
	}
	n := left.coreLen
	if right.coreLen > n {
		n = right.coreLen
	}
	return left.compareLen(right, n), true
}
