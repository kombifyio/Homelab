package apprecipe

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Template is one service template in the neutral form the generated table
// stores: the reduced Compose tree and what its platform adds to it. Values of
// Variables may hold the placeholders of this package.
type Template struct {
	Source    string                 `json:"source"`
	Path      string                 `json:"path"`
	Compose   map[string]any         `json:"compose"`
	Variables map[string]string      `json:"variables,omitempty"`
	Secrets   map[string]SecretValue `json:"secrets,omitempty"`
	Files     map[string]string      `json:"files,omitempty"`
	Routes    []Route                `json:"routes,omitempty"`
}

// Route is one web address: a service and the port it answers on. Path is set
// when only a part of the address goes there. Host is the name HostnameMarker
// has for the address in the values of the template, "" for the main one.
type Route struct {
	Service string `json:"service"`
	Port    int    `json:"port,omitempty"`
	Path    string `json:"path,omitempty"`
	Host    string `json:"host,omitempty"`
}

// sourceInput is everything one draft reads.
type sourceInput struct {
	tree      map[string]any
	variables map[string]string
	files     map[string]string
	routes    []Route
	// mainGuessed: the source does not say which address is the main one.
	mainGuessed bool
	// secrets are the secret values the source itself generates.
	secrets map[string]SecretValue
}

// HostnameMarker is the placeholder of the application's own address, and of a
// further address when name is set. SecretMarker, UnsetMarker and
// DerivedMarker are the other placeholders a Template may use.
func HostnameMarker(name string) string {
	if name == "" {
		return HostnamePlaceholder
	}
	return furtherHostMarker + slug(name) + markerSuffix
}

// SecretMarker stands for the secret value name.
func SecretMarker(name string) string { return secretMarker + secretName(name) + markerSuffix }

// maxSecretName is how long a document lets the name of a secret value be.
const maxSecretName = 40

// secretName writes a name as a document names a secret value. A name too long
// for that keeps its beginning and a mark of the rest, so two stay two.
func secretName(name string) string {
	if name = strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(name), "-"), "-"); name == "" {
		return "value"
	}
	if name[0] < 'a' {
		name = "s-" + name
	}
	if len(name) > maxSecretName {
		sum := sha256.Sum256([]byte(name))
		name = strings.Trim(name[:maxSecretName-7], "-") + "-" + hex.EncodeToString(sum[:3])
	}
	return name
}

// UnsetMarker stands for a value the source leaves open.
func UnsetMarker(name string) string { return unsetMarker + name + markerSuffix }

// DerivedMarker stands for a token calculated from another secret.
func DerivedMarker(name string) string { return derivedMarker + slug(name) + markerSuffix }

var slugPattern = regexp.MustCompile(`[^a-z0-9]+`)

func slug(name string) string {
	name = strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if name == "" {
		return "value"
	}
	if len(name) > 60 {
		name = strings.Trim(name[:60], "-")
	}
	return name
}

// Coolify fills SERVICE_<TYPE>_<NAME> variables itself: addresses, user names
// and random values.
var (
	coolifyVariable = regexp.MustCompile(`^SERVICE_(URL|FQDN|NAME|USER|LOWERCASEUSER|PASSWORDWITHSYMBOLS|PASSWORD|BASE64|REALBASE64|HEX|SUPABASEANON|SUPABASESERVICE)_([A-Z0-9_]+)$`)
	coolifyAddress  = regexp.MustCompile(`^SERVICE_(?:URL|FQDN)_([A-Z0-9_]+?)(?:_([0-9]{2,5}))?$`)
	coolifyLength   = regexp.MustCompile(`^(32|64|128)_(.+)$`)
	variableUse     = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)(?:(:?[-?+])([^{}$]*))?`)
)

// coolifyVariables answers the variables Coolify fills, in the placeholders of
// this package. main is the service behind the web address.
func coolifyVariables(tree map[string]any, main string) (map[string]string, map[string]SecretValue) {
	variables, secrets := map[string]string{}, map[string]SecretValue{}
	services, _ := tree["services"].(map[string]any)
	for _, name := range sortedNames(scanVariables(tree)) {
		match := coolifyVariable.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		subject := match[2]
		generate := func(format string, length int) {
			variables[name] = SecretMarker(strings.TrimPrefix(name, "SERVICE_"))
			secrets[secretName(strings.TrimPrefix(name, "SERVICE_"))] = SecretValue{Kind: SecretGenerated, Format: format, Length: length}
		}
		length := 32
		if sized := coolifyLength.FindStringSubmatch(subject); sized != nil {
			length, _ = strconv.Atoi(sized[1])
		}
		switch match[1] {
		case "URL", "FQDN":
			host := HostnamePlaceholder
			if service := coolifyService(services, coolifyAddress.FindStringSubmatch(name)[1]); service != "" && service != main {
				host = HostnameMarker(service)
			}
			if match[1] == "URL" {
				host = "https://" + host
			}
			variables[name] = host
		case "NAME":
			for service := range services {
				if squashName(service) == squashName(subject) {
					variables[name] = service
				}
			}
		case "USER", "LOWERCASEUSER":
			variables[name] = "app"
		case "PASSWORD", "PASSWORDWITHSYMBOLS", "BASE64":
			generate(FormatAlphanumeric, length)
		case "REALBASE64":
			generate(FormatBase64, length)
		case "HEX":
			generate(FormatHex, length)
		default:
			variables[name] = DerivedMarker(name)
		}
	}
	return variables, secrets
}

// coolifyService is the service a Coolify variable names, "" for none.
func coolifyService(services map[string]any, subject string) string {
	for _, name := range sortedNames(services) {
		if squashName(name) == squashName(subject) {
			return name
		}
	}
	return ""
}

func squashName(name string) string {
	return strings.ReplaceAll(slug(name), "-", "")
}

// variableFacts is how a Compose tree uses one variable.
type variableFacts struct {
	// required: written as ${NAME:?...} at least once.
	required bool
	// defaulted: every use brings its own default; fallback is one of them.
	defaulted bool
	fallback  string
}

// scanVariables finds every Compose variable a tree uses, including the
// settings it passes through without a value.
func scanVariables(tree any) map[string]variableFacts {
	found := map[string]variableFacts{}
	record := func(name, operator, word string) {
		facts, seen := found[name]
		defaulted := strings.HasSuffix(operator, "-") || strings.HasSuffix(operator, "+")
		if defaulted && facts.fallback == "" {
			facts.fallback = word
		}
		facts.defaulted = defaulted && (!seen || facts.defaulted)
		facts.required = facts.required || strings.HasSuffix(operator, "?")
		found[name] = facts
	}
	var walk func(value any)
	walk = func(value any) {
		switch typed := value.(type) {
		case string:
			for _, match := range variableUse.FindAllStringSubmatch(strings.ReplaceAll(typed, "$$", ""), -1) {
				record(match[1], match[2], match[3])
			}
		case []any:
			for _, item := range typed {
				walk(item)
			}
		case map[string]any:
			for key, item := range typed {
				if key == "environment" {
					for _, name := range passedThrough(item) {
						record(name, "", "")
					}
				}
				walk(item)
			}
		}
	}
	walk(tree)
	return found
}

func sortedNames[V any](values map[string]V) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func passedThrough(environment any) []string {
	var names []string
	switch typed := environment.(type) {
	case []any:
		for _, item := range typed {
			if name := strings.TrimSpace(text(item)); name != "" && !strings.Contains(name, "=") {
				names = append(names, name)
			}
		}
	case map[string]any:
		for name, value := range typed {
			if value == nil {
				names = append(names, name)
			}
		}
	}
	return names
}

// keptTopKeys are what the generated table keeps of a Compose file.
var keptTopKeys = []string{"services", "volumes", "configs", "networks", "include"}

// Reduce keeps of a Compose tree what a draft reads. Labels, health checks,
// logging and the other settings StackKits decides itself are left out.
func Reduce(tree map[string]any) map[string]any {
	reduced := map[string]any{}
	for key, value := range tree {
		if slices.Contains(keptTopKeys, key) && !emptyValue(value) {
			reduced[key] = value
		}
	}
	services, _ := tree["services"].(map[string]any)
	kept := map[string]any{}
	for name, value := range services {
		fields, _ := value.(map[string]any)
		service := map[string]any{}
		for key, item := range fields {
			if item == nil || ignoredServiceKeys[key] || strings.HasPrefix(key, "x-") {
				continue
			}
			if key == "restart" && text(item) != "no" && text(item) != "false" {
				continue
			}
			service[key] = item
		}
		kept[name] = service
	}
	reduced["services"] = kept
	return reduced
}
