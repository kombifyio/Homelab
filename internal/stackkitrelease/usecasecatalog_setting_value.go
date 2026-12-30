package stackkitrelease

import (
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // The accepted time zones must not depend on the host.
	"unicode/utf8"
)

// CheckValue returns why the setting refuses a decoded JSON value, or nil. The
// reason completes a sentence that starts with the setting, so a person and an
// agent can correct the value before anything is planned. The pinned StackKits
// compiler checks the same descriptor again when it authors the change.
func (setting UseCaseConfigurationSetting) CheckValue(value any) error {
	var reason string
	switch setting.Type {
	case "boolean":
		if _, ok := value.(bool); !ok {
			reason = "must be true or false"
		}
	case "number":
		if number, ok := value.(float64); ok {
			reason = setting.refuseNumber(number)
		} else {
			reason = "must be a number"
		}
	case "string":
		if text, ok := value.(string); ok {
			reason = setting.refuseText(text)
		} else {
			reason = "must be a text"
		}
	default:
		reason = "cannot be changed here"
	}
	if reason == "" && len(setting.Options) > 0 {
		names := make([]string, len(setting.Options))
		for index, option := range setting.Options {
			if reflect.DeepEqual(option, value) {
				return nil
			}
			names[index] = fmt.Sprint(option)
		}
		reason = "must be one of " + strings.Join(names, ", ")
	}
	if reason != "" {
		return fmt.Errorf("%s", reason)
	}
	return nil
}

func (setting UseCaseConfigurationSetting) refuseNumber(number float64) string {
	unit := ""
	if setting.Unit != "" {
		unit = " " + setting.Unit
	}
	base := 0.0
	if setting.Min != nil {
		base = *setting.Min
	}
	switch {
	case setting.Step != nil && *setting.Step == 1 && number != math.Trunc(number):
		return "must be a whole number"
	case setting.Min != nil && number < *setting.Min:
		return fmt.Sprintf("must be at least %v%s", *setting.Min, unit)
	case setting.Max != nil && number > *setting.Max:
		return fmt.Sprintf("must be at most %v%s", *setting.Max, unit)
	case setting.Step != nil && *setting.Step > 0:
		// A decimal step such as 0.1 has no exact binary form.
		steps := (number - base) / *setting.Step
		if math.Abs(steps-math.Round(steps)) > 1e-9*math.Max(1, math.Abs(steps)) {
			return fmt.Sprintf("must go up in steps of %v%s from %v", *setting.Step, unit, base)
		}
	}
	return ""
}

func (setting UseCaseConfigurationSetting) refuseText(text string) string {
	switch {
	case strings.ContainsAny(text, "\x00\r\n"):
		return "must be a single line"
	case setting.MaxLength > 0 && utf8.RuneCountInString(text) > setting.MaxLength:
		return fmt.Sprintf("must have at most %d characters", setting.MaxLength)
	case text == "":
		return ""
	}
	if setting.Format == "time-zone" {
		if _, err := time.LoadLocation(text); err != nil || text == "Local" {
			return "must be a time zone name such as Europe/Berlin"
		}
	}
	if setting.Pattern != "" {
		if matched, err := regexp.MatchString("^(?:"+setting.Pattern+")$", text); err != nil || !matched {
			return "does not have the expected form " + setting.Pattern
		}
	}
	return ""
}
