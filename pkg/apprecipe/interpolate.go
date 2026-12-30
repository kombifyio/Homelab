package apprecipe

import (
	"regexp"
	"strings"
)

// Compose variables. A variable the caller or the catalog answers takes its
// value; one with a default takes that. One nobody answers leaves a marker, so
// the draft can ask for it instead of running the application with an empty
// setting nobody chose.
const (
	// unsetMarker: Compose would put nothing here.
	unsetMarker = markerPrefix + "unset:"
	// requiredMarker: the author wrote ${NAME:?...}.
	requiredMarker = markerPrefix + "required:"
	// furtherHostMarker: a second address the source gives the application.
	furtherHostMarker = markerPrefix + "hostname:"
	// derivedMarker: a token calculated from another secret.
	derivedMarker = markerPrefix + "derived:"
)

var (
	variableName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)
	markerPattern = regexp.MustCompile(regexp.QuoteMeta(markerPrefix) + `(hostname|secret|unset|required|derived)(?::([A-Za-z0-9_-]+))?` + regexp.QuoteMeta(markerSuffix))
)

// Bounds of the values once their variables are filled in: of one value and of
// a whole draft.
const (
	maxInterpolatedBytes = 16 << 10
	maxInterpolatedTotal = 8 << 20
)

// interpolator fills the variables of a Compose tree within one budget.
type interpolator struct {
	variables map[string]string
	spent     int
}

func (i *interpolator) exhausted() bool { return i.spent > maxInterpolatedTotal }

func (i *interpolator) fill(value string) string {
	if i.exhausted() {
		return ""
	}
	out := expand(value, i.variables, 0)
	i.spent += len(out)
	return out
}

// tree fills every text below value.
func (i *interpolator) tree(value any) any {
	switch typed := value.(type) {
	case string:
		return i.fill(typed)
	case []any:
		filled := make([]any, len(typed))
		for index, item := range typed {
			filled[index] = i.tree(item)
		}
		return filled
	case map[string]any:
		filled := make(map[string]any, len(typed))
		for key, item := range typed {
			filled[key] = i.tree(item)
		}
		return filled
	}
	return value
}

func expand(value string, variables map[string]string, depth int) string {
	if depth > 8 || !strings.Contains(value, "$") {
		return value
	}
	var out strings.Builder
	for index := 0; index < len(value) && out.Len() <= maxInterpolatedBytes; {
		if value[index] != '$' || index+1 >= len(value) {
			out.WriteByte(value[index])
			index++
			continue
		}
		rest := value[index+1:]
		if rest[0] == '$' {
			out.WriteByte('$')
			index += 2
			continue
		}
		if rest[0] == '{' {
			if end := closingBrace(rest); end > 0 {
				out.WriteString(expandBraced(rest[1:end], variables, depth))
				index += 1 + end + 1
				continue
			}
		} else if name := variableName.FindString(rest); name != "" {
			out.WriteString(lookupVariable(name, variables))
			index += 1 + len(name)
			continue
		}
		out.WriteByte('$')
		index++
	}
	return out.String()
}

// closingBrace finds the brace that ends the expression text starts with.
func closingBrace(text string) int {
	depth := 0
	for index := 0; index < len(text); index++ {
		switch text[index] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return index
			}
		}
	}
	return -1
}

func lookupVariable(name string, variables map[string]string) string {
	if value, ok := variables[name]; ok {
		return value
	}
	return unsetMarker + name + markerSuffix
}

func expandBraced(expression string, variables map[string]string, depth int) string {
	name := variableName.FindString(expression)
	if name == "" {
		return "${" + expression + "}"
	}
	operator := expression[len(name):]
	value, set := variables[name]
	filled := set && value != ""
	word := func(skip int) string { return expand(operator[skip:], variables, depth+1) }
	switch {
	case operator == "":
		return lookupVariable(name, variables)
	case strings.HasPrefix(operator, ":-"):
		if filled {
			return value
		}
		return word(2)
	case strings.HasPrefix(operator, "-"):
		if set {
			return value
		}
		return word(1)
	case strings.HasPrefix(operator, ":?"), strings.HasPrefix(operator, "?"):
		if filled {
			return value
		}
		return requiredMarker + name + markerSuffix
	case strings.HasPrefix(operator, ":+"):
		if filled {
			return word(2)
		}
		return ""
	case strings.HasPrefix(operator, "+"):
		if set {
			return word(1)
		}
		return ""
	}
	return "${" + expression + "}"
}

// openVariables returns the names of the open variables of a value.
func openVariables(value string) []string {
	var names []string
	for _, match := range markerPattern.FindAllStringSubmatch(value, -1) {
		if match[1] == "unset" || match[1] == "required" {
			names = append(names, match[2])
		}
	}
	return names
}
