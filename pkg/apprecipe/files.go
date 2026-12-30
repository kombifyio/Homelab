package apprecipe

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// Configuration files of a draft. A file is part of the reviewed document, so
// a password in one becomes {{secret:<VARIABLE>}}: the server puts the value in
// when it writes the file.

var (
	// fileSetting is one "name = value" or "name: value" of a configuration
	// file, also within a line of JSON. The value stands in quotes or not.
	fileSetting = regexp.MustCompile(`(?m)((?:^|[{,])[\t ]*(?:export[\t ]+)?["']?([A-Za-z0-9_.-]+)["']?[\t ]*[:=][\t ]*)(?:"([^"\n]*)"|'([^'\n]*)'|([^"'\s,;{}\[\]#]+))`)
	// databasePassword is the password of a database user in an SQL script.
	databasePassword = regexp.MustCompile(`(?i)((?:PASSWORD|IDENTIFIED\s+BY)\s+')([^'\n]+)(')`)
	databaseScript   = regexp.MustCompile(`\.(?:sql|sh)$`)
	// redisPassword is one of the password lines of a Redis configuration.
	redisPassword = regexp.MustCompile(`(?m)(^[\t ]*(requirepass|masterauth)[\t ]+["']?)([^"'\s]+)`)
	// programFile holds program code: only a quoted text in it is a value.
	programFile = regexp.MustCompile(`\.(?:js|cjs|mjs|ts|py|rb|php|lua|sh|bash|pl|go)$`)
)

func secretFileReference(variable string) string { return "{{secret:" + variable + "}}" }

// readFiles checks the files of one container.
func (d *drafter) readFiles(service *composeService) {
	seen := map[string]bool{}
	service.files = slices.DeleteFunc(service.files, func(file composeFile) bool {
		repeated := seen[file.target]
		seen[file.target] = true
		return repeated
	})
	for index := range service.files {
		file := &service.files[index]
		where := part(service.name, "files", file.target)
		switch {
		case file.missing:
			d.findings.add(codeMissingFile, where)
		default:
			d.findings.add(codeConfigFile, where)
			if strings.TrimSpace(file.content) == "" {
				file.content = "\n" // the contract has no empty file
			}
			for _, name := range openVariables(file.content) {
				d.askSetting(name, nil, true)
			}
			if strings.Contains(file.content, derivedMarker) {
				d.findings.add(codeDerivedSecret, where)
			}
			if path.Dir(file.target) == "/docker-entrypoint.d" {
				d.findings.add(codeStartScript, where)
			}
		}
	}
}

// fileCredentials moves the passwords written into a file into the register.
func (d *drafter) fileCredentials(service *composeService, file *composeFile) {
	secret := func(name, value string) string {
		return d.writtenCredential(value, &setting{service: service, key: name}, part(service.name, "files", file.target))
	}
	file.content = d.urlCredentials(file.content, &setting{service: service, key: "file-password"})
	file.content = fileSetting.ReplaceAllStringFunc(file.content, func(found string) string {
		match := fileSetting.FindStringSubmatch(found)
		name := strings.NewReplacer("-", "_", ".", "_").Replace(match[2])
		value := match[3] + match[4] + match[5]
		if !credential(name, value) || match[5] != "" && (programFile.MatchString(file.target) || strings.EqualFold(value, "null") || strings.EqualFold(value, "none")) {
			return found
		}
		return match[1] + strings.Replace(found[len(match[1]):], value, secret(name, value), 1)
	})
	if databaseScript.MatchString(file.target) {
		file.content = databasePassword.ReplaceAllStringFunc(file.content, func(found string) string {
			match := databasePassword.FindStringSubmatch(found)
			return match[1] + secret("database-password", match[2]) + match[3]
		})
	}
	file.content = redisPassword.ReplaceAllStringFunc(file.content, func(found string) string {
		match := redisPassword.FindStringSubmatch(found)
		return match[1] + secret(match[2], match[3])
	})
}

var (
	// wordOnly is a text that could also be a plain word.
	wordOnly           = regexp.MustCompile(`^[A-Za-z]+$`)
	wordStart, wordEnd = regexp.MustCompile(`^\w`), regexp.MustCompile(`\w$`)
)

// knownCredentials finds the passwords of the source that it also writes where
// nothing names them, and returns their replacement. One whose text has another
// meaning there, such as "postgres" or "password", stays.
func (d *drafter) knownCredentials(services []*composeService, settings []*setting) func(string) string {
	// What already stands for a value is no place to look.
	patterns := []string{`\{\{[^{}]*\}\}`}
	for _, value := range sortedNames(d.secrets.literals) {
		if len(value) < 5 || len(value) < 8 && wordOnly.MatchString(value) || credential(value, "x") || slices.ContainsFunc(settings, func(item *setting) bool { return item.value == value }) ||
			slices.ContainsFunc(services, func(service *composeService) bool {
				return strings.Contains(service.name, value) || strings.Contains(service.image, value)
			}) {
			continue
		}
		pattern := regexp.QuoteMeta(value)
		if len(value) < 8 || wordOnly.MatchString(value) {
			pattern = wordStart.ReplaceAllString(pattern, `\b$0`)
			pattern = wordEnd.ReplaceAllString(pattern, `$0\b`)
		}
		patterns = append(patterns, pattern)
	}
	slices.SortStableFunc(patterns[1:], func(a, b string) int { return len(b) - len(a) })
	known := regexp.MustCompile(strings.Join(patterns, "|"))
	return func(text string) string {
		return known.ReplaceAllStringFunc(text, func(found string) string {
			if name := d.secrets.literals[found]; name != "" {
				return SecretMarker(name)
			}
			return found
		})
	}
}

// carriedPrefix opens the name of a variable that only hands a secret value to
// a file or a start command. No image knows a variable of this name.
const carriedPrefix = "HOMELAB_SECRET_"

// carrySecrets takes the secret values out of the files and start commands of
// all containers and returns the settings with the variables they need.
func (d *drafter) carrySecrets(services []*composeService, settings []*setting) []*setting {
	for _, service := range services {
		for index := range service.files {
			d.fileCredentials(service, &service.files[index])
		}
		for _, arguments := range [][]string{service.entrypoint, service.command} {
			d.argumentCredentials(service, arguments)
		}
	}
	known := d.knownCredentials(services, settings)
	for _, item := range settings {
		item.value = known(item.value)
	}
	for _, service := range services {
		for index := range service.files {
			service.files[index].content = known(service.files[index].content)
		}
		for _, arguments := range [][]string{service.entrypoint, service.command} {
			for index := range arguments {
				arguments[index] = known(arguments[index])
			}
		}
	}
	for _, service := range services {
		variable := func(name string) string {
			for _, item := range settings {
				if item.service == service && !item.dropped && item.value == SecretMarker(name) {
					return item.key
				}
			}
			key := carriedPrefix + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
			settings = append(settings, &setting{service: service, key: key, value: SecretMarker(name), carried: true})
			return key
		}
		for index := range service.files {
			file := &service.files[index]
			file.content = secretUsePattern.ReplaceAllStringFunc(file.content, func(marker string) string {
				return secretFileReference(variable(secretUsePattern.FindStringSubmatch(marker)[1]))
			})
		}
		d.startSecrets(service, variable)
	}
	return settings
}

// clearDropped empties the place of a secret the draft leaves out, as Compose
// does with a variable nobody set.
func clearDropped(services []*composeService, settings []*setting) {
	for _, item := range settings {
		if !item.dropped {
			continue
		}
		for index := range item.service.files {
			file := &item.service.files[index]
			file.content = strings.ReplaceAll(file.content, secretFileReference(item.key), "")
		}
	}
}
