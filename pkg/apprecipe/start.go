package apprecipe

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// splitCommand splits the text form of a command or entrypoint into arguments
// as Docker Compose does. It is not sure of a text with shell operators outside
// quotes: Compose cuts such a text off there.
func splitCommand(line string) (arguments []string, sure bool) {
	var current strings.Builder
	started, escaped := false, false
	quote := rune(0)
	for _, r := range line {
		switch {
		case escaped:
			current.WriteRune(r)
			escaped, started = false, true
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			current.WriteRune(r)
		case r == '"' || r == '\'':
			quote, started = r, true
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			if started {
				arguments = append(arguments, current.String())
				current.Reset()
				started = false
			}
		case strings.ContainsRune(";&|<>()`", r):
			return nil, false
		default:
			current.WriteRune(r)
			started = true
		}
	}
	if started {
		arguments = append(arguments, current.String())
	}
	return arguments, quote == 0 && !escaped
}

// entryScripts are the start scripts of published images whose servers take a
// password as an argument, read from the image configurations on 2026-12-30.
// All of these images have /bin/sh.
var entryScripts = map[string]string{
	"library/redis": "docker-entrypoint.sh", "valkey/valkey": "docker-entrypoint.sh", "eqalpha/keydb": "docker-entrypoint.sh",
	"library/postgres": "docker-entrypoint.sh", "pgvector/pgvector": "docker-entrypoint.sh", "postgis/postgis": "docker-entrypoint.sh",
	"library/mariadb": "docker-entrypoint.sh", "library/mysql": "docker-entrypoint.sh", "library/mongo": "docker-entrypoint.sh",
	"library/rabbitmq": "docker-entrypoint.sh", "library/memcached": "docker-entrypoint.sh",
	"library/couchdb": "/docker-entrypoint.sh", "clickhouse/clickhouse-server": "/entrypoint.sh",
}

func entryScript(image string) string {
	parsed := appcatalog.ParseImage(image)
	if parsed.Registry != "docker.io" {
		return ""
	}
	return entryScripts[parsed.Repo]
}

var (
	shells      = []string{"sh", "bash", "ash", "dash"}
	shellOption = regexp.MustCompile(`^-[a-z]*c$`)
	// plainWord needs no quotes in a shell.
	plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)
	// variableReference is a value a program or shell reads from its environment
	// or puts in itself.
	variableReference = regexp.MustCompile(`^(?:\$[A-Za-z_][A-Za-z0-9_]*|\$\{[A-Za-z_][^}]*\}|\$\([^)]*\)|%[A-Za-z_()]+%?s?|\{\{.*|\{[^{}]*\}|<.*)$`)
	// passwordHash is what a program keeps in place of a password.
	passwordHash = regexp.MustCompile(`^(?:\$(?:argon2|2[abxy]?\$|[1567y]\$|apr1\$|pbkdf2|scrypt|sha)|\{(?:SSHA|SHA|BCRYPT|CRYPT|PBKDF2|ARGON2)[0-9A-Z-]*\})`)
)

// shellScript finds the script of a "sh -c <script>" call, -1 without one.
func shellScript(arguments []string) int {
	if len(arguments) < 3 || !slices.Contains(shells, path.Base(arguments[0])) {
		return -1
	}
	for index := 1; index < len(arguments)-1 && strings.HasPrefix(arguments[index], "-"); index++ {
		if shellOption.MatchString(arguments[index]) {
			return index + 1
		}
	}
	return -1
}

// readStart settles how a container starts: what the image does anyway is left
// out, and a cleared entrypoint becomes the command that takes its place.
func (d *drafter) readStart(service *composeService) {
	if service.clearedEntrypoint {
		// Compose then runs the command alone, as an own entrypoint does.
		if len(service.command) == 0 {
			d.findings.add(codeStartUnclear, part(service.name, "entrypoint"))
		}
		service.entrypoint, service.command = service.command, nil
	}
	if len(service.entrypoint) == 0 && defaultCommand(service) {
		service.command = nil
	}
	service.entrypoint = service.runDelivered(service.entrypoint)
	service.command = service.runDelivered(service.command)
}

// runDelivered starts a delivered script by its interpreter: StackKits delivers
// configuration files readable, not executable.
func (s *composeService) runDelivered(arguments []string) []string {
	for _, file := range s.files {
		first, _, _ := strings.Cut(file.content, "\n")
		interpreter, isScript := strings.CutPrefix(first, "#!")
		words := strings.Fields(interpreter)
		if !isScript || len(words) == 0 || len(arguments) == 0 {
			continue
		}
		if arguments[0] == file.target {
			return append(words, arguments...)
		}
		if index := shellScript(arguments); index >= 0 {
			started := regexp.MustCompile(`(^\s*|[;&|]\s*|\bexec\s+)` + regexp.QuoteMeta(file.target) + `(\s|$)`)
			arguments = slices.Clone(arguments)
			arguments[index] = started.ReplaceAllString(arguments[index], "${1}"+strings.ReplaceAll(strings.Join(words, " "), "$", "$$")+" "+file.target+"${2}")
		}
	}
	return arguments
}

// argumentCredentials moves a password written into a start command into the
// register.
func (d *drafter) argumentCredentials(service *composeService, arguments []string) {
	secret := func(name, value string) string {
		if !credential(name, value) {
			return value
		}
		return d.writtenCredential(value, &setting{service: service, key: name}, part(service.name, "command"))
	}
	for index := range arguments {
		argument := d.urlCredentials(arguments[index], &setting{service: service, key: "start-password"})
		if strings.ContainsAny(argument, " \t\n") {
			argument = stackkitcommand.OwnApplicationScriptCredentials(argument, secret)
		}
		arguments[index] = argument
		if !strings.HasPrefix(argument, "-") {
			continue
		}
		flag, value, assigned := strings.Cut(argument, "=")
		name := strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimLeft(flag, "-"))
		if assigned {
			arguments[index] = flag + "=" + secret(name, value)
		} else if index+1 < len(arguments) && !strings.HasPrefix(arguments[index+1], "-") {
			arguments[index+1] = secret(name, arguments[index+1])
		}
	}
}

// startSecrets takes the passwords out of a start command: the shell inside
// the container reads them from a secret variable. It needs a shell the source
// itself starts, or an image whose start script is known.
func (d *drafter) startSecrets(service *composeService, variable func(name string) string) {
	whole := slices.Concat(service.entrypoint, service.command)
	carries := func(argument string) bool { return strings.Contains(argument, secretMarker) }
	if !slices.ContainsFunc(whole, carries) {
		return
	}
	entry := entryScript(service.image)
	switch index := shellScript(whole); {
	case index >= 0 && !slices.ContainsFunc(whole[:index], carries) && !slices.ContainsFunc(whole[index+1:], carries):
		script, ok := scriptVariables(whole[index], variable)
		if !ok {
			break
		}
		if index < len(service.entrypoint) {
			service.entrypoint[index] = script
		} else {
			service.command[index-len(service.entrypoint)] = script
		}
		return
	case index < 0 && entry != "" && len(service.entrypoint) == 0:
		words := []string{"exec", entry}
		for _, argument := range service.command {
			words = append(words, shellWord(argument, variable))
		}
		service.entrypoint, service.command = []string{"/bin/sh", "-c", strings.Join(words, " ")}, nil
		return
	}
	d.findings.add(codeSecretInCommand, part(service.name, "command"))
}

// shellWord writes one argument for a shell, a secret value as its variable.
func shellWord(argument string, variable func(name string) string) string {
	if plainWord.MatchString(argument) {
		return argument
	}
	var out strings.Builder
	for argument != "" {
		at := secretUsePattern.FindStringSubmatchIndex(argument)
		plain := argument
		if at != nil {
			plain = argument[:at[0]]
		}
		if plain != "" {
			if plainWord.MatchString(plain) {
				out.WriteString(plain)
			} else {
				out.WriteString("'" + strings.ReplaceAll(plain, "'", `'\''`) + "'")
			}
		}
		if at == nil {
			return out.String()
		}
		out.WriteString(`"${` + variable(argument[at[2]:at[3]]) + `}"`)
		argument = argument[at[1]:]
	}
	if out.Len() == 0 {
		return "''"
	}
	return out.String()
}

// scriptVariables replaces the secret values of a shell script by variables,
// within the quotes they stand in. It gives up on text a shell would not
// expand there or that is not certain.
func scriptVariables(script string, variable func(name string) string) (string, bool) {
	if strings.Contains(script, "<<") {
		return "", false
	}
	nested := strings.Contains(script, "$(") || strings.Contains(script, "`")
	var out strings.Builder
	quote := byte(0)
	for index := 0; index < len(script); {
		if at := secretUsePattern.FindStringSubmatchIndex(script[index:]); at != nil && at[0] == 0 {
			reference := "${" + variable(script[index+at[2]:index+at[3]]) + "}"
			switch {
			case quote == '\'':
				reference = `'"` + reference + `"'`
			case quote == 0:
				reference = `"` + reference + `"`
			case nested && index > 0 && script[index-1] == '\'':
				return "", false
			}
			out.WriteString(reference)
			index += at[1]
			continue
		}
		char := script[index]
		switch {
		case char == '\\' && quote != '\'' && index+1 < len(script):
			out.WriteByte(char)
			index++
			char = script[index]
		case char == quote:
			quote = 0
		case quote == 0 && (char == '\'' || char == '"'):
			quote = char
		case quote == 0 && char == '#' && (index == 0 || strings.ContainsRune(" \t\n;", rune(script[index-1]))):
			end := strings.IndexByte(script[index:], '\n')
			if end < 0 {
				end = len(script) - index
			}
			if strings.Contains(script[index:index+end], secretMarker) {
				return "", false
			}
			out.WriteString(script[index : index+end])
			index += end
			continue
		}
		out.WriteByte(char)
		index++
	}
	return out.String(), quote == 0
}
