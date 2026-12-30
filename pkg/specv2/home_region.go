package specv2

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // The accepted time zones must not depend on the host.

	"golang.org/x/text/language"
)

// The defaults StackKits gives #SystemIntentV2. A spec that carries both was
// never set up for a place: the kit seeds are written with them.
const (
	defaultSystemLocale   = "en_US.UTF-8"
	defaultSystemTimeZone = "UTC"
)

const (
	systemSection       = "system"
	systemLocaleField   = "locale"
	systemTimeZoneField = "timezone"

	// maxHomeRegionLength bounds both intent fields; the longest IANA name has
	// 32 characters.
	maxHomeRegionLength = 64
)

// The patterns of system.locale and system.timezone in the StackKits contract.
var (
	systemLocalePattern   = regexp.MustCompile(`^[A-Za-z]{2,3}_[A-Za-z]{2,3}(\.[A-Za-z0-9-]+)?$`)
	systemTimeZonePattern = regexp.MustCompile(`^(UTC|[A-Za-z_+-]+(/[A-Za-z0-9_+.-]+)+)$`)
)

// HomeRegion is the language, with its country, and the time zone a home was
// set up for. Applications take their first settings from it.
type HomeRegion struct {
	Language string `json:"language"`
	TimeZone string `json:"time_zone"`
}

// RegionOf reads the region a spec carries. The second value is false while
// both values still are the defaults: nobody chose anything for that home.
func RegionOf(spec map[string]any) (HomeRegion, bool) {
	system, _ := spec[systemSection].(map[string]any)
	locale, zone := systemValue(system, systemLocaleField, defaultSystemLocale), systemValue(system, systemTimeZoneField, defaultSystemTimeZone)
	name, _, _ := strings.Cut(locale, ".")
	return HomeRegion{Language: strings.ReplaceAll(name, "_", "-"), TimeZone: zone},
		locale != defaultSystemLocale || zone != defaultSystemTimeZone
}

// applyHomeRegion writes the language and the time zone the person's request
// names into a home that has none yet. A home that was set up for a place
// keeps it, and a value that is missing or that StackKits would not accept
// leaves the default as it is.
func applyHomeRegion(spec map[string]any, intent WizardIntent) {
	locale, zone := systemLocaleFor(intent.Language), systemTimeZoneFor(intent.TimeZone)
	if _, chosen := RegionOf(spec); chosen {
		return
	}
	system, ok := spec[systemSection].(map[string]any)
	if !ok && spec[systemSection] != nil {
		return // The pinned CLI refuses it with the reason.
	}
	for field, value := range map[string]string{systemLocaleField: locale, systemTimeZoneField: zone} {
		if value == "" || value == defaultSystemLocale || value == defaultSystemTimeZone {
			continue
		}
		if system == nil {
			system = map[string]any{}
			spec[systemSection] = system
		}
		system[field] = value
	}
}

// WithRegionOf returns spec with the region of base, to compare two specs
// without the region a change brings along.
func WithRegionOf(spec, base map[string]any) map[string]any {
	out := make(map[string]any, len(spec))
	for key, value := range spec {
		if key != systemSection {
			out[key] = value
		}
	}
	if system, ok := base[systemSection]; ok {
		out[systemSection] = system
	}
	return out
}

func systemValue(system map[string]any, field, fallback string) string {
	if value, _ := system[field].(string); strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}

// systemLocaleFor turns a language tag (de, de-AT, zh-Hans) into the locale
// form of the contract. A tag without a country takes the language's main one.
func systemLocaleFor(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" || len(tag) > maxHomeRegionLength {
		return ""
	}
	parsed, err := language.Parse(tag)
	if err != nil {
		return ""
	}
	base, _ := parsed.Base()
	country, _ := parsed.Region()
	if !country.IsCountry() {
		country, _ = language.Make(base.String()).Region()
	}
	locale := base.String() + "_" + country.Canonicalize().String() + ".UTF-8"
	if base.String() == language.Und.String() || !country.IsCountry() || !systemLocalePattern.MatchString(locale) {
		return ""
	}
	return locale
}

func systemTimeZoneFor(zone string) string {
	zone = strings.TrimSpace(zone)
	if len(zone) > maxHomeRegionLength || !systemTimeZonePattern.MatchString(zone) {
		return ""
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return ""
	}
	return zone
}

func (intent WizardIntent) validateHomeRegion() error {
	if len(intent.Language) > maxHomeRegionLength || len(intent.TimeZone) > maxHomeRegionLength {
		return fmt.Errorf("specv2: language and time_zone have at most %d characters", maxHomeRegionLength)
	}
	return nil
}
