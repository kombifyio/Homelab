package specv2

// StackSpec.brandProjection (#StackBrandProjectionV1) compilation.
//
// The projection is a derived, non-authoritative render input. Homelab
// compiles it at generate time from the authoritative Stack Identity - the
// homelab row, which carries kombify Cloud's record when connected and is
// the only authority without Cloud - and never reads it back as a name
// source. A stack_identity.v2 record projects its closed colour, mark and
// wordmark face and case (the typography the node sets monogram letters in
// when it renders the logo); an identity with only v1 fields falls back to its name and normalized 6-digit
// glow colour (else the default Brand accent); a homelab without a chosen
// name gets no projection at all.

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"golang.org/x/mod/semver"
)

const (
	// BrandProjectionKey is the StackSpec field.
	BrandProjectionKey = "brandProjection"
	// BrandProjectionStackKitsRelease is the first StackKits release whose
	// StackSpec schema admits brandProjection. A spec validated by an older
	// pinned CLI never carries the field: it is derived and optional, so
	// omitting it is always safe, while sending it would be refused.
	BrandProjectionStackKitsRelease = "v0.62.11"
	// BrandProjectionWordmarkStackKitsRelease is the first StackKits release
	// whose brandProjection admits wordmark. An older CLI gets the projection
	// without it (its monogram then has no logo file), both when it is the
	// pinned release (ApplyBrandProjection) and when it is the node's
	// installed CLI a command is addressed to (FitBrandProjectionToRelease).
	// It must equal the first StackKits release that ships the wordmark
	// (StackKits .kombify/VERSION was 0.63.9 when this landed and its feat
	// release bumps the minor, so v0.64.0); correct it if that release
	// carries another version.
	BrandProjectionWordmarkStackKitsRelease = "v0.64.0"
	// DefaultBrandAccentHex is the design package's fallback colour
	// (FAVOURITE_COLORS[0], green) for a v1 identity without a glow colour.
	DefaultBrandAccentHex = "#43a84c"

	brandProjectionWordmarkKey = "wordmark"

	brandSourceV2       = "stack_identity.v2"
	brandSourceV1       = "stack_identity.v1"
	brandDisplayNameMax = controlplane.MaxStackIdentityNameLength
)

// BrandProjectionSupported reports whether the pinned StackKits release
// admits StackSpec.brandProjection.
func BrandProjectionSupported(stackKitsRelease string) bool {
	return stackKitsReleaseAtLeast(stackKitsRelease, BrandProjectionStackKitsRelease)
}

// BrandProjectionWordmarkSupported reports whether the pinned StackKits
// release admits brandProjection.wordmark.
func BrandProjectionWordmarkSupported(stackKitsRelease string) bool {
	return stackKitsReleaseAtLeast(stackKitsRelease, BrandProjectionWordmarkStackKitsRelease)
}

func stackKitsReleaseAtLeast(stackKitsRelease, minimum string) bool {
	release := strings.TrimSpace(stackKitsRelease)
	if release != "" && !strings.HasPrefix(release, "v") {
		release = "v" + release
	}
	return semver.IsValid(release) && semver.Compare(release, minimum) >= 0
}

// CompileHomelabBrandProjection compiles the projection of a homelab's Stack
// Identity. A homelab that still carries its generated name has no identity
// and yields nil.
func CompileHomelabBrandProjection(homelab *controlplane.Homelab) (map[string]any, error) {
	if homelab == nil || homelab.NamedAt == nil {
		return nil, nil
	}
	return CompileBrandProjection(homelab.Name, homelab.Identity.Presentation)
}

// CompileBrandProjection derives the projection from one Stack Identity:
// the v2 record when present, else the v1 fallback. An empty name yields nil.
func CompileBrandProjection(name string, presentation *controlplane.StackIdentityPresentation) (map[string]any, error) {
	if strings.TrimSpace(name) == "" {
		return nil, nil
	}
	displayName, err := brandDisplayName(name)
	if err != nil {
		return nil, err
	}
	if presentation != nil && presentation.V2 != nil {
		v2 := presentation.V2.WithName(displayName)
		if err := v2.Validate(); err != nil {
			return nil, fmt.Errorf("specv2: brand projection: %w", err)
		}
		color, ok := controlplane.FavouriteColorByID(v2.Color)
		if !ok {
			return nil, fmt.Errorf("specv2: brand projection: colour %q is not a Brand favourite colour", v2.Color)
		}
		mark, err := markObject(v2.Mark)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"source":      brandSourceV2,
			"displayName": displayName,
			"accentHex":   color.LegacyHex,
			"color":       color.ID,
			"mark":        mark,
			"wordmark":    map[string]any{"face": v2.Wordmark.Face, "case": v2.Wordmark.Case},
		}, nil
	}
	accent := DefaultBrandAccentHex
	if presentation != nil && presentation.GlowColorOverride != nil {
		if normalized, ok := normalizeGlowHex(*presentation.GlowColorOverride); ok {
			accent = normalized
		}
	}
	return map[string]any{
		"source":      brandSourceV1,
		"displayName": displayName,
		"accentHex":   accent,
	}, nil
}

// ApplyBrandProjection sets spec.brandProjection to projection, or removes a
// stale one when projection is nil, so the derived field always follows the
// authority. stackKitsRelease is the pinned release the spec is validated by;
// a release that predates the field gets none, and one that predates the
// wordmark gets the projection without it.
func ApplyBrandProjection(spec map[string]any, projection map[string]any, stackKitsRelease string) {
	if spec == nil {
		return
	}
	if projection == nil || !BrandProjectionSupported(stackKitsRelease) {
		delete(spec, BrandProjectionKey)
		return
	}
	applied, _ := deepCopyValue(projection).(map[string]any)
	if !BrandProjectionWordmarkSupported(stackKitsRelease) {
		delete(applied, brandProjectionWordmarkKey)
	}
	spec[BrandProjectionKey] = applied
}

// FitBrandProjectionToRelease fits the derived brandProjection of a candidate
// StackSpec (JSON) to the StackKits release that will compile it, as
// ApplyBrandProjection does for the pinned release: a release that predates
// the field gets none, and one that predates the wordmark gets the projection
// without it. Homelab stores the spec for its pinned release, while a command
// may be addressed to the node's installed older CLI, whose closed schema
// refuses what it does not know. The projection is derived and optional, so
// dropping it never changes the owner's intent. A candidate that needs no
// change is returned as is; otherwise only the top-level members are
// re-encoded and every other value keeps its bytes.
func FitBrandProjectionToRelease(candidate []byte, stackKitsRelease string) ([]byte, error) {
	if len(candidate) == 0 || BrandProjectionWordmarkSupported(stackKitsRelease) {
		return candidate, nil
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(candidate, &spec); err != nil {
		return nil, fmt.Errorf("specv2: brand projection: decode candidate StackSpec: %w", err)
	}
	raw, ok := spec[BrandProjectionKey]
	if !ok {
		return candidate, nil
	}
	if BrandProjectionSupported(stackKitsRelease) {
		var projection map[string]json.RawMessage
		if err := json.Unmarshal(raw, &projection); err != nil {
			return nil, fmt.Errorf("specv2: brand projection: decode candidate %s: %w", BrandProjectionKey, err)
		}
		if _, ok := projection[brandProjectionWordmarkKey]; !ok {
			return candidate, nil
		}
		delete(projection, brandProjectionWordmarkKey)
		fitted, err := json.Marshal(projection)
		if err != nil {
			return nil, fmt.Errorf("specv2: brand projection: encode candidate %s: %w", BrandProjectionKey, err)
		}
		spec[BrandProjectionKey] = fitted
	} else {
		delete(spec, BrandProjectionKey)
	}
	fitted, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("specv2: brand projection: encode candidate StackSpec: %w", err)
	}
	return fitted, nil
}

// brandDisplayName is the projection's bounded single-line display text:
// control, format, line and paragraph separator characters are refused,
// whitespace runs collapse, and the result is 1..30 runes.
func brandDisplayName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("specv2: brand projection: name is not valid UTF-8")
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			return "", fmt.Errorf("specv2: brand projection: name contains a control character")
		}
	}
	name := strings.Join(strings.FieldsFunc(raw, unicode.IsSpace), " ")
	if name == "" || utf8.RuneCountInString(name) > brandDisplayNameMax {
		return "", fmt.Errorf("specv2: brand projection: name must be 1 to %d characters", brandDisplayNameMax)
	}
	return name, nil
}

// normalizeGlowHex keeps the 6-digit sRGB part of a v1 glow colour (#rrggbb
// or #rrggbbaa); alpha is never emitted.
func normalizeGlowHex(raw string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if (len(value) != 7 && len(value) != 9) || value[0] != '#' {
		return "", false
	}
	for _, r := range value[1:] {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') {
			return "", false
		}
	}
	return value[:7], true
}

func markObject(mark controlplane.StackMark) (map[string]any, error) {
	raw, err := json.Marshal(mark)
	if err != nil {
		return nil, fmt.Errorf("specv2: brand projection mark: %w", err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, fmt.Errorf("specv2: brand projection mark: %w", err)
	}
	return object, nil
}
