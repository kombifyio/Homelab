package controlplane

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// StackIdentityV2 is the stack_identity.v2 record of the published design
// package (@kombiverselabs/design/stack-identity/v2, normalizeStackIdentityV2).
// Every field is a closed set or a bounded number; there is no URL, SVG, CSS
// or free-form asset anywhere in it. Decoding is strict: an unknown key, a
// value outside its closed set or bound, or a control character fails closed,
// so an invalid record never reaches the homelab row.
type StackIdentityV2 struct {
	Version  string        `json:"version"`
	Name     string        `json:"name"`
	Color    string        `json:"color"`
	Mark     StackMark     `json:"mark"`
	Wordmark StackWordmark `json:"wordmark"`
	// Intro is absent until the person adds one.
	Intro *StackIntro `json:"intro,omitempty"`
}

// StackMark is one of the three closed mark kinds. Only the fields of Kind
// are meaningful; MarshalJSON emits exactly those.
type StackMark struct {
	Kind string
	// monogram
	Letters string
	Shape   string
	Fill    string
	// generated; Seed nil follows the name (JSON null).
	Seed    *int64
	Family  string
	Density int
	Air     int
	Round   int
	// generated and symbol
	Harmony string
	// symbol
	Symbol   string
	Form     string
	Material string
}

// StackWordmark is how the name is set.
type StackWordmark struct {
	Face     string `json:"face"`
	Weight   int    `json:"weight"`
	Width    int    `json:"width"`
	Tracking int    `json:"tracking"`
	Case     string `json:"case"`
	Accent   string `json:"accent"`
	Effect   string `json:"effect"`
}

// StackIntro is the optional entrance of mark and name.
type StackIntro struct {
	Enabled    bool     `json:"enabled"`
	Mark       string   `json:"mark"`
	Wordmark   string   `json:"wordmark"`
	Order      string   `json:"order"`
	DurationMS int      `json:"duration_ms"`
	When       []string `json:"when"`
}

// FavouriteColor is one of the nine closed Brand hues and its sRGB fallback
// for readers of stack_identity.v1.
type FavouriteColor struct {
	ID        string
	LegacyHex string
}

const (
	StackIdentityV2Version = "stack_identity.v2"
	// DefaultStackIdentityName is the design package's DEFAULT_STACK_NAME.
	DefaultStackIdentityName = "My Homelab"

	stackMarkMonogram  = "monogram"
	stackMarkGenerated = "generated"
	stackMarkSymbol    = "symbol"

	introDurationMin = 600
	introDurationMax = 2600
	maxSeed          = 0xffffffff
)

// FavouriteColors is FAVOURITE_COLORS in design order.
var FavouriteColors = []FavouriteColor{
	{"green", "#43a84c"},
	{"mint", "#00ad8a"},
	{"teal", "#00a7c4"},
	{"blue", "#4390ee"},
	{"violet", "#877deb"},
	{"rose", "#cd63ad"},
	{"red", "#e0615c"},
	{"orange", "#dc692e"},
	{"yellow", "#bb8500"},
}

// StackSymbolIDs is the closed emblem symbol set (SYMBOLS) in design order.
var StackSymbolIDs = []string{
	"home", "tree", "cat", "cloud", "rocket", "robot", "ghost", "bolt", "mountain",
	"moon", "cube", "layers", "shield", "planet", "leaf", "spark", "wave", "sun",
}

var (
	monogramShapes        = []string{"squircle", "circle", "square", "hexagon"}
	monogramFills         = []string{"solid", "soft", "outline"}
	generatedFamilies     = []string{"layers", "orbit", "grid", "facets", "arcs"}
	generatedHarmonies    = []string{"mono", "analog", "duo", "spectrum"}
	symbolForms           = []string{"squircle", "circle", "tile", "drop"}
	symbolMaterials       = []string{"matte", "gradient", "glass", "chrome"}
	symbolHarmonies       = []string{"tonal", "contrast", "spectrum"}
	wordmarkFaces         = []string{"nunito", "inter"}
	wordmarkCases         = []string{"lower", "as_typed", "upper"}
	wordmarkAccents       = []string{"none", "dot"}
	wordmarkEffects       = []string{"none", "gradient"}
	introMarkMotions      = []string{"morph", "build", "spin", "fade"}
	introWordmarkMotions  = []string{"slide", "letters", "tracking", "fade"}
	introOrders           = []string{"mark_first", "together"}
	introTriggers         = []string{"open", "loading", "hover"}
	stackMarkKindKeys     = map[string][]string{stackMarkMonogram: {"kind", "letters", "shape", "fill"}, stackMarkGenerated: {"kind", "seed", "family", "density", "air", "round", "harmony"}, stackMarkSymbol: {"kind", "symbol", "form", "material", "harmony"}}
	stackIdentityV2Keys   = []string{"version", "name", "color", "mark", "wordmark"}
	stackWordmarkKeys     = []string{"face", "weight", "width", "tracking", "case", "accent", "effect"}
	stackIntroKeys        = []string{"enabled", "mark", "wordmark", "order", "duration_ms", "when"}
	errStackIdentityV2Nil = errors.New("stack_identity.v2 record is required")
)

// FavouriteColorByID returns the closed Brand hue with id.
func FavouriteColorByID(id string) (FavouriteColor, bool) {
	for _, color := range FavouriteColors {
		if color.ID == id {
			return color, true
		}
	}
	return FavouriteColor{}, false
}

// InvalidStackIdentityV2Error marks a record refused by the strict ingest, so
// callers can answer with a validation error instead of a JSON syntax error.
type InvalidStackIdentityV2Error struct{ Err error }

func (e *InvalidStackIdentityV2Error) Error() string { return e.Err.Error() }
func (e *InvalidStackIdentityV2Error) Unwrap() error { return e.Err }

// ParseStackIdentityV2 strictly decodes one stack_identity.v2 record.
func ParseStackIdentityV2(raw []byte) (*StackIdentityV2, error) {
	var identity StackIdentityV2
	if err := json.Unmarshal(raw, &identity); err != nil {
		return nil, err
	}
	return &identity, nil
}

// UnmarshalJSON is the strict ingest: closed key sets at every level, closed
// value sets, integer bounds, and the design package's name cleaning.
func (v *StackIdentityV2) UnmarshalJSON(raw []byte) error {
	if err := v.unmarshalStrict(raw); err != nil {
		var invalid *InvalidStackIdentityV2Error
		if errors.As(err, &invalid) {
			return err
		}
		return &InvalidStackIdentityV2Error{Err: err}
	}
	return nil
}

func (v *StackIdentityV2) unmarshalStrict(raw []byte) error {
	object, err := v2Object(raw, "stack_identity.v2", stackIdentityV2Keys, "intro")
	if err != nil {
		return err
	}
	var out StackIdentityV2
	if out.Version, err = object.str("version"); err != nil {
		return err
	}
	if out.Version != StackIdentityV2Version {
		return fmt.Errorf("stack_identity.v2: version must be %q", StackIdentityV2Version)
	}
	rawName, err := object.str("name")
	if err != nil {
		return err
	}
	if out.Name, err = NormalizeStackIdentityV2Name(rawName); err != nil {
		return err
	}
	if out.Color, err = object.oneOf("color", favouriteColorIDs()); err != nil {
		return err
	}
	if err := json.Unmarshal(object["mark"], &out.Mark); err != nil {
		return err
	}
	if out.Wordmark, err = parseStackWordmark(object["wordmark"]); err != nil {
		return err
	}
	if introRaw, ok := object["intro"]; ok && !isJSONNull(introRaw) {
		intro, err := parseStackIntro(introRaw)
		if err != nil {
			return err
		}
		out.Intro = &intro
	}
	*v = out
	return nil
}

// Validate re-checks a record built in Go (not decoded) against the same
// rules as UnmarshalJSON.
func (v *StackIdentityV2) Validate() error {
	if v == nil {
		return errStackIdentityV2Nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = ParseStackIdentityV2(raw)
	return err
}

// Clone returns a deep copy.
func (v *StackIdentityV2) Clone() *StackIdentityV2 {
	if v == nil {
		return nil
	}
	clone := *v
	if v.Mark.Seed != nil {
		seed := *v.Mark.Seed
		clone.Mark.Seed = &seed
	}
	if v.Intro != nil {
		intro := *v.Intro
		intro.When = append([]string{}, v.Intro.When...)
		clone.Intro = &intro
	}
	return &clone
}

// WithName returns a copy carrying name. Homelab, like Cloud, keeps one name:
// the v2 record always follows the homelab (Stack Identity) name.
func (v *StackIdentityV2) WithName(name string) *StackIdentityV2 {
	clone := v.Clone()
	if clone != nil {
		clone.Name = name
	}
	return clone
}

// EqualIgnoringName compares two records field by field except the name,
// which callers compare as the one Stack Identity name.
func (v *StackIdentityV2) EqualIgnoringName(other *StackIdentityV2) bool {
	if v == nil || other == nil {
		return v == other
	}
	left, right := v.WithName(""), other.WithName("")
	a, errA := json.Marshal(left)
	b, errB := json.Marshal(right)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// MergeStackIdentityPresentation is a local edit of the presentation: next
// replaces stored, and a v1-only edit (next without V2) keeps the stored v2
// record, as kombify Cloud keeps it on a v1 patch.
func MergeStackIdentityPresentation(stored, next *StackIdentityPresentation) *StackIdentityPresentation {
	if next == nil {
		return clonePresentation(stored)
	}
	merged := clonePresentation(next)
	if merged.V2 == nil && stored != nil {
		merged.V2 = stored.V2.Clone()
	}
	return merged
}

// withCurrentName binds a stored v2 record to the row's current name, like
// Cloud's storedIdentityV2: a v1 rename never leaves a stale v2 name.
func (p *StackIdentityPresentation) withCurrentName(name string) {
	if p != nil && p.V2 != nil {
		if normalized, err := NormalizeStackIdentityV2Name(name); err == nil {
			p.V2.Name = normalized
		}
	}
}

// ProjectStackIdentityV1 is projectStackIdentityV1: what a reader of
// stack_identity.v1 shows for a v2 identity (the neutral home character,
// standing still, with the favourite colour as its glow).
func ProjectStackIdentityV1(v *StackIdentityV2) StackIdentityPresentation {
	enabled := false
	color, ok := FavouriteColorByID(v.Color)
	if !ok {
		color = FavouriteColors[0]
	}
	glow := color.LegacyHex
	return StackIdentityPresentation{
		CharacterID:       "home",
		AnimationStyle:    "identity-home",
		AnimationEnabled:  &enabled,
		IconStyle:         "filled",
		GlowColorOverride: &glow,
		V2:                v.Clone(),
	}
}

// NormalizeStackIdentityV2Name is the design package's displayStackName
// (whitespace collapsed, trimmed, capped at 30 runes, the default name when
// empty) and additionally refuses control and format characters.
func NormalizeStackIdentityV2Name(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("stack_identity.v2: name is not valid UTF-8")
	}
	collapsed := strings.Join(strings.FieldsFunc(raw, isJSWhitespace), " ")
	runes := []rune(collapsed)
	if len(runes) > MaxStackIdentityNameLength {
		runes = runes[:MaxStackIdentityNameLength]
	}
	name := strings.TrimSpace(string(runes))
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", errors.New("stack_identity.v2: name contains a control character")
		}
	}
	if name == "" {
		return DefaultStackIdentityName, nil
	}
	return name, nil
}

// MarshalJSON emits exactly the fields of the mark's kind.
func (m StackMark) MarshalJSON() ([]byte, error) {
	switch m.Kind {
	case stackMarkMonogram:
		return json.Marshal(struct {
			Kind    string `json:"kind"`
			Letters string `json:"letters"`
			Shape   string `json:"shape"`
			Fill    string `json:"fill"`
		}{m.Kind, m.Letters, m.Shape, m.Fill})
	case stackMarkGenerated:
		return json.Marshal(struct {
			Kind    string `json:"kind"`
			Seed    *int64 `json:"seed"`
			Family  string `json:"family"`
			Density int    `json:"density"`
			Air     int    `json:"air"`
			Round   int    `json:"round"`
			Harmony string `json:"harmony"`
		}{m.Kind, m.Seed, m.Family, m.Density, m.Air, m.Round, m.Harmony})
	case stackMarkSymbol:
		return json.Marshal(struct {
			Kind     string `json:"kind"`
			Symbol   string `json:"symbol"`
			Form     string `json:"form"`
			Material string `json:"material"`
			Harmony  string `json:"harmony"`
		}{m.Kind, m.Symbol, m.Form, m.Material, m.Harmony})
	default:
		return nil, fmt.Errorf("stack_identity.v2: mark kind %q is not monogram, generated or symbol", m.Kind)
	}
}

// UnmarshalJSON accepts exactly one closed mark kind with exactly its keys.
func (m *StackMark) UnmarshalJSON(raw []byte) error {
	probe, err := v2Object(raw, "stack_identity.v2.mark", []string{"kind"}, allMarkKeys()...)
	if err != nil {
		return err
	}
	kind, err := probe.str("kind")
	if err != nil {
		return err
	}
	keys, ok := stackMarkKindKeys[kind]
	if !ok {
		return fmt.Errorf("stack_identity.v2.mark: kind %q is not monogram, generated or symbol", kind)
	}
	object, err := v2Object(raw, "stack_identity.v2.mark", keys)
	if err != nil {
		return err
	}
	out := StackMark{Kind: kind}
	switch kind {
	case stackMarkMonogram:
		letters, err := object.str("letters")
		if err != nil {
			return err
		}
		if out.Letters, err = normalizeMonogramLetters(letters); err != nil {
			return err
		}
		if out.Shape, err = object.oneOf("shape", monogramShapes); err != nil {
			return err
		}
		if out.Fill, err = object.oneOf("fill", monogramFills); err != nil {
			return err
		}
	case stackMarkGenerated:
		if !isJSONNull(object["seed"]) {
			seed, err := object.integer("seed", 0, maxSeed)
			if err != nil {
				return err
			}
			out.Seed = &seed
		}
		if out.Family, err = object.oneOf("family", generatedFamilies); err != nil {
			return err
		}
		if out.Harmony, err = object.oneOf("harmony", generatedHarmonies); err != nil {
			return err
		}
		if out.Density, err = object.smallInt("density", 1, 5); err != nil {
			return err
		}
		if out.Air, err = object.smallInt("air", 0, 100); err != nil {
			return err
		}
		if out.Round, err = object.smallInt("round", 0, 100); err != nil {
			return err
		}
	case stackMarkSymbol:
		if out.Symbol, err = object.oneOf("symbol", StackSymbolIDs); err != nil {
			return err
		}
		if out.Form, err = object.oneOf("form", symbolForms); err != nil {
			return err
		}
		if out.Material, err = object.oneOf("material", symbolMaterials); err != nil {
			return err
		}
		if out.Harmony, err = object.oneOf("harmony", symbolHarmonies); err != nil {
			return err
		}
	}
	*m = out
	return nil
}

// normalizeMonogramLetters trims and keeps at most two runes, like the design
// package, and refuses control, format and markup characters.
func normalizeMonogramLetters(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("stack_identity.v2.mark.letters is not valid UTF-8")
	}
	runes := []rune(strings.TrimSpace(raw))
	if len(runes) > 2 {
		runes = runes[:2]
	}
	if len(runes) == 0 {
		return "", errors.New("stack_identity.v2.mark.letters is required")
	}
	for _, r := range runes {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune(`<>&"'`+"`", r) {
			return "", errors.New("stack_identity.v2.mark.letters must be letters")
		}
	}
	return string(runes), nil
}

func parseStackWordmark(raw json.RawMessage) (StackWordmark, error) {
	object, err := v2Object(raw, "stack_identity.v2.wordmark", stackWordmarkKeys)
	if err != nil {
		return StackWordmark{}, err
	}
	var out StackWordmark
	if out.Face, err = object.oneOf("face", wordmarkFaces); err != nil {
		return StackWordmark{}, err
	}
	if out.Case, err = object.oneOf("case", wordmarkCases); err != nil {
		return StackWordmark{}, err
	}
	if out.Accent, err = object.oneOf("accent", wordmarkAccents); err != nil {
		return StackWordmark{}, err
	}
	if out.Effect, err = object.oneOf("effect", wordmarkEffects); err != nil {
		return StackWordmark{}, err
	}
	if out.Weight, err = object.smallInt("weight", 300, 900); err != nil {
		return StackWordmark{}, err
	}
	if out.Width, err = object.smallInt("width", 75, 125); err != nil {
		return StackWordmark{}, err
	}
	if out.Tracking, err = object.smallInt("tracking", -50, 160); err != nil {
		return StackWordmark{}, err
	}
	return out, nil
}

func parseStackIntro(raw json.RawMessage) (StackIntro, error) {
	object, err := v2Object(raw, "stack_identity.v2.intro", stackIntroKeys)
	if err != nil {
		return StackIntro{}, err
	}
	var out StackIntro
	if err := strictJSON(object["enabled"], &out.Enabled); err != nil {
		return StackIntro{}, errors.New("stack_identity.v2.intro.enabled must be a boolean")
	}
	if out.Mark, err = object.oneOf("mark", introMarkMotions); err != nil {
		return StackIntro{}, err
	}
	if out.Wordmark, err = object.oneOf("wordmark", introWordmarkMotions); err != nil {
		return StackIntro{}, err
	}
	if out.Order, err = object.oneOf("order", introOrders); err != nil {
		return StackIntro{}, err
	}
	if out.DurationMS, err = object.smallInt("duration_ms", introDurationMin, introDurationMax); err != nil {
		return StackIntro{}, err
	}
	var when []string
	if err := strictJSON(object["when"], &when); err != nil || when == nil {
		return StackIntro{}, errors.New("stack_identity.v2.intro.when must be a list of triggers")
	}
	for _, trigger := range when {
		if !slices.Contains(introTriggers, trigger) {
			return StackIntro{}, fmt.Errorf("stack_identity.v2.intro.when: %q is not open, loading or hover", trigger)
		}
	}
	// INTRO_TRIGGERS order, without repeats.
	out.When = []string{}
	for _, trigger := range introTriggers {
		if slices.Contains(when, trigger) {
			out.When = append(out.When, trigger)
		}
	}
	return out, nil
}

type v2Fields map[string]json.RawMessage

// v2Object decodes a JSON object whose keys must be exactly required plus any
// of optional.
func v2Object(raw json.RawMessage, path string, required []string, optional ...string) (v2Fields, error) {
	var object v2Fields
	if err := strictJSON(raw, &object); err != nil || object == nil {
		return nil, fmt.Errorf("%s must be an object", path)
	}
	for key := range object {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) {
			return nil, fmt.Errorf("%s: field %q is not allowed", path, key)
		}
	}
	for _, key := range required {
		if _, ok := object[key]; !ok {
			return nil, fmt.Errorf("%s: field %q is required", path, key)
		}
	}
	return object, nil
}

func (o v2Fields) str(key string) (string, error) {
	var value string
	if err := strictJSON(o[key], &value); err != nil {
		return "", fmt.Errorf("stack_identity.v2: %s must be a string", key)
	}
	return value, nil
}

func (o v2Fields) oneOf(key string, allowed []string) (string, error) {
	value, err := o.str(key)
	if err != nil {
		return "", err
	}
	if !slices.Contains(allowed, value) {
		return "", fmt.Errorf("stack_identity.v2: %s %q is not one of %s", key, value, strings.Join(allowed, ", "))
	}
	return value, nil
}

func (o v2Fields) integer(key string, minimum, maximum int64) (int64, error) {
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(o[key]))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return 0, fmt.Errorf("stack_identity.v2: %s must be an integer", key)
	}
	value, err := number.Int64()
	if err != nil || strings.ContainsAny(number.String(), ".eE") || value < minimum || value > maximum {
		return 0, fmt.Errorf("stack_identity.v2: %s must be an integer from %d to %d", key, minimum, maximum)
	}
	return value, nil
}

func (o v2Fields) smallInt(key string, minimum, maximum int) (int, error) {
	value, err := o.integer(key, int64(minimum), int64(maximum))
	return int(value), err
}

func strictJSON(raw json.RawMessage, target any) error {
	if len(raw) == 0 || isJSONNull(raw) {
		return errors.New("value is required")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// isJSWhitespace matches JavaScript's \s, which the design package collapses.
func isJSWhitespace(r rune) bool {
	return unicode.IsSpace(r) || r == '\uFEFF'
}

func favouriteColorIDs() []string {
	ids := make([]string, len(FavouriteColors))
	for i, color := range FavouriteColors {
		ids[i] = color.ID
	}
	return ids
}

func allMarkKeys() []string {
	var keys []string
	for _, kindKeys := range stackMarkKindKeys {
		keys = append(keys, kindKeys...)
	}
	return keys
}
