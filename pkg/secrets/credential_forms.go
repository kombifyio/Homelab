package secrets

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

var (
	privateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY`)
	// vendorToken are tokens whose own form names them.
	vendorToken = regexp.MustCompile(`\b(?:dp\.pt\.[A-Za-z0-9]{40,}|dp\.st\.[a-z0-9_-]+\.[A-Za-z0-9]{40,}|AKIA[0-9A-Z]{16}|gh[opusr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{36,}|sk-[A-Za-z0-9_-]{20,}|` +
		`rnd_[A-Za-z0-9]{32,}|xox[abeprs]-[A-Za-z0-9-]{10,}|kpt1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{43}|tsra\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{43}|ks_[a-fA-F0-9]{64}|` +
		`dckr_pat_[A-Za-z0-9_-]{20,}|glpat-[A-Za-z0-9_-]{20,}|npm_[A-Za-z0-9]{36}|hf_[A-Za-z0-9]{30,}|tskey-[a-z]+-[A-Za-z0-9-]{10,})`)
	// credentialName is a name that ends in what it holds: DB_PASSWORD, PGPASSWORD,
	// dbPass, DBPASS, X-Api-Key.
	credentialName = regexp.MustCompile(`(?i:password|passwd|passphrase|secret|token|apikey|credentials?|(?:^|[._-]|require)(?:pass|pwd|pw)|(?:db|pg|sql|mysql|mariadb|mongo|redis|ldap|smb|ftp|ssh|vnc|rdp|smtp|imap|pop|http|proxy|auth|admin|root|user|sudo|app|vpn|wifi|psk|key|vault|store|trust|cert|ca|tls|ssl|client|server|host|node|mail|git|docker|registry|backup|sync|rpc|api)pass|(?:api|access|auth|private|secret|encryption|signing|master|service|account|client)[_-]?key)$|[a-z](?:Pass|Pwd|Pw)$|[A-Z0-9]PASS$`)
	// otherName is a directory, a program that asks, a file with credentials, or a
	// non-credential word ending in pass (such as BYPASS or LOWPASS).
	otherName = regexp.MustCompile(`^(?:OLD)?PWD$|(?i:askpass$|^GOOGLE_APPLICATION_CREDENTIALS$|(?:^|[._-])(?:by|com|tres|over|under|sur|encom|out|low|high|band|all|pre|post|multi|sub|single|double|two|first|second|third|next|last|final|dry)pass$)`)
	// abbreviated is an option cut short, as many programs let it be.
	abbreviated = regexp.MustCompile(`(?i)(?:^|[_-])(?:pass?|passwo?|passwor|passph|passphr|passphra|passphras|secre?|tok|toke|credent?|credenti|credentia|api-?ke?|oauth2|(?:oauth2-)?bea?r?e?r?)$`)
	// noValue is an option about a credential that takes none.
	noValue = regexp.MustCompile(`(?i)^(?:no|list|show|print|export|delete)-`)
	// keyFileName is a key that programs take as a file. No encoding of a key has a
	// dot, so a path with one names the file.
	keyFileName = regexp.MustCompile(`(?i)(?:private|client|service|account)[_-]?key$`)
	keyFile     = regexp.MustCompile(`^(?:~|\.{1,2})?/.*\.`)

	option     = regexp.MustCompile(`(?s)^--?([A-Za-z][A-Za-z0-9_.-]*)(?:=(.*))?$`)
	bareOption = regexp.MustCompile(`(?s)^(?:-[A-Za-z]|--[a-z][a-z-]*(?:=.*)?)$`)
	assignment = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_.-]*)(?:\[[^\]\s]*\])?["'\\]*([ \t]*)[+:?|]?=[ \t]*(["'\\]*)`)
	// goesOn is a value the server works out, with more of a list or text behind it.
	goesOn   = regexp.MustCompile(`^(?:` + computed + `)+["'\\]*[\s,;&]`)
	codeCall = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*[(\[]`)
	// setting is a line of a YAML or a similar file. A bare passwd: is a source of
	// accounts there, not a password.
	setting = regexp.MustCompile(`(?m)^[ \t-]*["']?([A-Za-z_][A-Za-z0-9_.-]*)["']?[ \t]*:[ \t]+["']?([^\s"'#|>&*{\[][^\s"']*)`)
	truth   = regexp.MustCompile(`(?i)^(?:true|false|yes|no|null)$`)
	field   = regexp.MustCompile(`["']([A-Za-z0-9_.-]+)\\*["']\s*:\s*(?:\\*"((?:[^"\\]|\\[^"])*)\\*"|\\*'([^']*)'|([0-9]+))`)

	header       = regexp.MustCompile(`(?s)^\s*([!#$%&'*+.^_|~0-9A-Za-z-]+)[ \t]*:[ \t]*(.*)$`)
	headerLine   = regexp.MustCompile(`(?im)(?:^|["'=])[ \t]*([a-z][a-z0-9_]*-[a-z0-9_-]+|authorization)[ \t]*:[ \t]*([^\r\n"']+)`)
	headerOption = regexp.MustCompile(`(?s)^--?([a-z0-9-]*head[a-z]*)(?:=(.*))?$`)
	scheme       = regexp.MustCompile(`(?i)^(?:basic|bearer|digest|token|negotiate|apikey|key|oauth)(?:[ \t]+|$)`)

	urlPassword = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s/?#:@'"]*:(/[^\s@'"]*|[^\s/?#@'"]*[^0-9\s/?#@'"][^\s@'"]*|[^\s/?#@'"]+)@`)
	hostUser    = regexp.MustCompile(`^[^\s/?#:@]+:([^\s/?#@]+)@`)
	sqlPassword = regexp.MustCompile(`(?i)\b(?:identified(?:\s+with\s+[a-z0-9_]+)?\s+by\s+|(?:with\s+|encrypted\s+|unencrypted\s+)?password(?:\s*=\s*|\s+for\s+[^\s=]+\s*=\s*|\s+))(?:[Ee]?'([^']*)'|"([^"]*)"|\$\$((?:[^$]|\$[^$])*)\$\$)|\bpassword\s*\(\s*(?:[Ee]?'([^']*)'|"([^"]*)")\s*\)`)

	fallback  = regexp.MustCompile(`\$\{\w+:?[-=+]([^{}]*)\}`)
	variable  = regexp.MustCompile(`\$(?:\{\w+\}|[A-Za-z_]\w*|[0-9@*#?!$-])`)
	reference = regexp.MustCompile(`\$\{[^{}]*\}|\$\([^()]*(?:\([^()]*(?:\([^()]*\)[^()]*)*\)[^()]*)*\)|` + "`[^`]*`" + `|\$(?:[A-Za-z_]\w*|[0-9@*#?!$-])|\{\{.*?\}\}`)
)

// references replaces what a text would have a shell or a template fill in.
func references(text string) string {
	if !strings.ContainsAny(text, "$`{") {
		return text
	}
	return reference.ReplaceAllString(fallback.ReplaceAllString(text, "$1"), computed)
}

func tokenCarries(text string) bool {
	return privateKey.MatchString(text) || vendorToken.MatchString(text)
}

// exposed reports a value with written text in it. Signs that only join what the
// server works out are none.
func exposed(value string) bool {
	if strings.Trim(value, " \t\n"+string(carriageReturn)) == "" {
		return false
	}
	return !strings.Contains(value, computed) || strings.Trim(value, computed+fieldBreak+string(carriageReturn)+" \t\n.:;_/@,=+-\"'\\") != ""
}

func isCredentialName(name string) bool {
	return credentialName.MatchString(name) && !otherName.MatchString(name)
}

func carries(name, value string) bool {
	return isCredentialName(name) && exposed(value) && !namesKeyFile(name, value)
}

func namesKeyFile(name, value string) bool {
	return keyFileName.MatchString(name) && keyFile.MatchString(value)
}

// assignmentCarries finds NAME=value. At the start of an argument, or right
// behind an option, everything up to the end is the value; anywhere else the
// value ends where a list or a line goes on.
//
//nolint:gocyclo // The ways a value begins and ends, in the order they are told apart.
func assignmentCarries(text string, atStart bool) bool {
	for _, at := range assignment.FindAllStringSubmatchIndex(text, -1) {
		before, name, gap, quotes, value := text[:at[0]], text[at[2]:at[3]], text[at[4]:at[5]], text[at[6]:at[7]], text[at[1]:]
		start := strings.Trim(before, "-") == "" || strings.HasSuffix(before, "=") && !strings.ContainsAny(before, scriptSigns)
		if atStart && !start || !attachedName(before, name) {
			continue
		}
		if start && gap == "" && !goesOn.MatchString(value) {
			if !atStart {
				value, _, _ = strings.Cut(value, "\n")
			}
			if strings.Trim(quotes+value, `"'`) != "" && exposed(quotes+value) && !namesKeyFile(name, value) {
				return true
			}
			continue
		}
		if strings.HasPrefix(value, "=") || strings.HasPrefix(value, "~") || strings.Contains(quotes, `""`) || strings.Contains(quotes, "''") || gap != "" && codeCall.MatchString(value) {
			continue // a comparison, an empty value, a call in a program
		}
		if quotes != "" {
			value = strings.TrimLeft(value, " \t")
		}
		if end := strings.IndexAny(value, " \t\n\"',;&<>|)}]\\"+string(carriageReturn)); end >= 0 {
			value = value[:end]
		}
		if exposed(value) && !namesKeyFile(name, value) {
			return true
		}
	}
	return false
}

// attachedName reports the name of a credential, also one written onto a group of
// short options, as in -ePASS=x.
func attachedName(before, name string) bool {
	if isCredentialName(name) {
		return true
	}
	if before != "-" || otherName.MatchString(name) {
		return false
	}
	for skip := 1; skip <= 3 && skip < len(name); skip++ {
		if isCredentialName(name[skip:]) {
			return true
		}
	}
	return false
}

// optionCarries covers --name value and --name=value.
func optionCarries(word, next string) bool {
	parts := option.FindStringSubmatch(word)
	if parts == nil || !isCredentialName(parts[1]) && !abbreviated.MatchString(parts[1]) {
		return false
	}
	if strings.Contains(word, "=") {
		return exposed(parts[2]) && !namesKeyFile(parts[1], parts[2])
	}
	return !noValue.MatchString(parts[1]) && exposed(next) && !bareOption.MatchString(next) && !namesKeyFile(parts[1], next)
}

func headerCarries(text string) bool {
	parts := header.FindStringSubmatch(text)
	return parts != nil && (isCredentialName(parts[1]) || strings.HasSuffix(strings.ToLower(parts[1]), "authorization")) &&
		exposed(scheme.ReplaceAllString(parts[2], ""))
}

// headerOptionCarries covers -H and --header, written onto the header or before
// it; -H may stand in a group of short options.
func headerOptionCarries(word, next string) bool {
	if parts := headerOption.FindStringSubmatch(word); parts != nil {
		if strings.Contains(word, "=") {
			return headerCarries(parts[2])
		}
		return headerCarries(next)
	}
	if !strings.HasPrefix(word, "-") {
		return false
	}
	group, value, found := strings.Cut(word, "H")
	if !found || strings.ContainsAny(group, " \t:=") {
		return false
	}
	if value == "" {
		value = next
	}
	return headerCarries(value)
}

// headerLineCarries finds a header in a text by the names only headers have.
func headerLineCarries(text string) bool {
	return slices.ContainsFunc(headerLine.FindAllStringSubmatch(text, -1), func(parts []string) bool {
		return headerCarries(parts[1] + ":" + parts[2])
	})
}

func urlCarries(text string) bool {
	return slices.ContainsFunc(urlPassword.FindAllStringSubmatch(text, -1), func(parts []string) bool { return exposed(parts[1]) })
}

func fieldCarries(text string) bool {
	return slices.ContainsFunc(field.FindAllStringSubmatch(text, -1), func(parts []string) bool {
		return carries(parts[1], parts[2]+parts[3]+parts[4])
	})
}

func settingCarries(text string) bool {
	return slices.ContainsFunc(setting.FindAllStringSubmatch(text, -1), func(parts []string) bool {
		return parts[1] != "passwd" && !truth.MatchString(parts[2]) && carries(parts[1], parts[2])
	})
}

func sqlPasswordCarries(text string) bool {
	return slices.ContainsFunc(sqlPassword.FindAllStringSubmatch(text, -1), func(parts []string) bool {
		return exposed(parts[1] + parts[2] + parts[3] + parts[4] + parts[5])
	})
}

// passwordPrograms have a password option or argument of their own.
var passwordPrograms = []string{
	"mysql", "mysqldump", "mariadb", "redis-cli", "ssh-keygen", "openssl", "curl", "wget", "htpasswd", "sshpass",
	"useradd", "usermod", "docker", "podman", "ldapsearch", "ldapmodify", "ldapadd", "ldapdelete", "ldapwhoami", "ldappasswd", "ldapcompare", "ldapmodrdn", "smbclient", "nmcli",
}

// fits reports a word that is the program, or a pattern of file names for it.
func fits(word, program string) bool {
	match, err := path.Match(strings.ReplaceAll(path.Base(word), "[!", "[^"), program)
	return err == nil && match
}

func programCarries(program string, words []string) bool {
	switch {
	case strings.HasPrefix(program, "mysql"), strings.HasPrefix(program, "mariadb"):
		return mysqlCarries(program, words)
	case program == "htpasswd":
		return htpasswdCarries(words)
	case program == "sshpass":
		return sshpassCarries(words)
	case program == "openssl":
		return opensslCarries(words)
	case program == "docker", program == "podman":
		return containerLoginCarries(words)
	case program == "smbclient":
		return smbclientCarries(words)
	case program == "nmcli":
		return nmcliCarries(words)
	case program == "redis-cli", program == "ssh-keygen", program == "curl", program == "wget",
		program == "useradd", program == "usermod",
		program == "ldapsearch", program == "ldapmodify", program == "ldapadd", program == "ldapdelete",
		program == "ldapwhoami", program == "ldappasswd", program == "ldapcompare", program == "ldapmodrdn":
	default:
		return false
	}
	for index, word := range words {
		next := ""
		if index+1 < len(words) {
			next = words[index+1]
		}
		if value, ok := programOption(program, word, next); ok && exposed(value) {
			return true
		}
	}
	return false
}

// shortOption is the value of the first of the wanted letters in a group of short
// options, written onto it or behind it. A letter in takesValue ends the group;
// one we do not know does not, so its value may be taken for options, never the
// other way around.
func shortOption(word, next, wanted, takesValue string) (string, bool) {
	if len(word) < 2 || word[0] != '-' || word[1] == '-' {
		return "", false
	}
	for at := 1; at < len(word); at++ {
		if strings.IndexByte(wanted, word[at]) >= 0 {
			if at+1 < len(word) {
				return word[at+1:], true
			}
			return next, true
		}
		if strings.IndexByte(takesValue, word[at]) >= 0 {
			return "", false
		}
	}
	return "", false
}

func programOption(program, word, next string) (string, bool) {
	switch program {
	case "redis-cli":
		return shortOption(word, next, "a", "hpsuinrdXDtI")
	case "ssh-keygen":
		return shortOption(word, next, "NP", "abCDEFfIMmnORrsStVwWYzZ")
	case "useradd":
		return shortOption(word, next, "p", "bcdefgGkKPRsuZ")
	case "usermod":
		return shortOption(word, next, "p", "bcdefgGkKlPRsuvwWZ")
	case "ldappasswd":
		return shortOption(word, next, "was", "bDeEfFhHoOpPSTUXYyz")
	case "ldapsearch", "ldapmodify", "ldapadd", "ldapdelete", "ldapwhoami", "ldapcompare", "ldapmodrdn":
		return shortOption(word, next, "w", "abDeEfFhHoOpPsSTUXYyzl")
	}
	value, ok := word, program == "curl" || program == "wget"
	if program == "curl" {
		if short, found := shortOption(word, next, "uUE", "AbcCdDeFHhKmoPQrtTwxXyYz"); found {
			_, password, _ := strings.Cut(short, ":")
			return password, true
		}
		if parts := curlUser.FindStringSubmatch(word); parts != nil {
			value = parts[1]
			if !strings.Contains(word, "=") {
				value = next
			}
			_, password, _ := strings.Cut(value, ":")
			return password, true
		}
	}
	if parts := hostUser.FindStringSubmatch(value); ok && parts != nil {
		return parts[1], true
	}
	return "", false
}

// curlUser are the options of curl with user:password or certificate:password.
var curlUser = regexp.MustCompile(`(?s)^--(?:use?r?|proxy-us?e?r?|(?:proxy-)?cert)(?:=(.*))?$`)

func mysqlCarries(program string, words []string) bool {
	takesValue := "uhPSD#"
	if strings.Contains(program, "dump") {
		takesValue += "wrT"
	} else if program == "mysql" || program == "mariadb" || program == "mysqlsh" {
		takesValue += "e"
	}
	// -p without a value asks; the next word is the database.
	return slices.ContainsFunc(words, func(word string) bool {
		value, ok := shortOption(word, "", "p", takesValue)
		return ok && exposed(value)
	})
}

// opensslCarries covers pass:… behind any option, the options that take a key or
// password itself and the argument of openssl passwd.
//
//nolint:gocyclo // The options of one program.
func opensslCarries(words []string) bool {
	passwd := len(words) > 0 && words[0] == "passwd"
	for index := 0; index < len(words); index++ {
		word := words[index]
		if password, ok := strings.CutPrefix(word, "pass:"); ok && exposed(password) {
			return true
		}
		if index+1 < len(words) && opensslKey.MatchString(word) && exposed(words[index+1]) {
			return true
		}
		if passwd && (word == "-salt" || word == "-in" || word == "-rand") {
			index++
		} else if passwd && index > 0 && !strings.HasPrefix(word, "-") && exposed(word) {
			return true
		}
	}
	return false
}

// opensslSource reports the -pass of openssl itself with a place to read from.
func opensslSource(words []string, program, index int) bool {
	return program >= 0 && program < index && path.Base(words[program]) == "openssl" && index+1 < len(words) &&
		strings.Trim(words[index], "-") == "pass" && opensslPlace.MatchString(words[index+1])
}

var opensslPlace = regexp.MustCompile(`^(?:stdin|(?:file|env|fd):.*)$`)

var opensslKey = regexp.MustCompile(`^--?(?:k|K|hmac|psk|srppass)$`)

var sshpassOption = regexp.MustCompile(`(?s)^-[hVve]*([pfdP])(.*)$`)

// sshpassCarries reads the options of sshpass up to the command it runs.
func sshpassCarries(words []string) bool {
	for index := 0; index < len(words) && strings.HasPrefix(words[index], "-"); index++ {
		parts := sshpassOption.FindStringSubmatch(words[index])
		if parts == nil {
			continue
		}
		value := parts[2]
		if value == "" {
			if index++; index < len(words) {
				value = words[index]
			}
		}
		if parts[1] == "p" && exposed(value) {
			return true
		}
	}
	return false
}

// htpasswdCarries reads htpasswd -b, whose options may stand together and in any
// order. Without -n a file comes before the user and the password.
func htpasswdCarries(words []string) bool {
	batch, first := false, 2
	var operands []string
	for index := 0; index < len(words); index++ {
		word := words[index]
		if len(word) < 2 || word[0] != '-' {
			operands = append(operands, word)
			continue
		}
		batch = batch || strings.Contains(word, "b")
		if strings.Contains(word, "n") {
			first = 1
		}
		if last := word[len(word)-1]; last == 'C' || last == 'r' {
			index++
		}
	}
	return batch && len(operands) > first && slices.ContainsFunc(operands[first:], exposed)
}

var containerGlobalValueFlag = map[string]bool{
	"-H": true, "--host": true, "-c": true, "--context": true, "-l": true, "--log-level": true,
	"--config": true, "--tlscacert": true, "--tlscert": true, "--tlskey": true,
	"--connection": true, "--identity": true, "--root": true, "--runroot": true, "--storage-driver": true, "--url": true,
}

// containerLoginCarries catches -p on `docker login` / `podman login` without
// flagging port-publish `-p` on other subcommands like `run`.
func containerLoginCarries(words []string) bool {
	index := 0
	for index < len(words) && strings.HasPrefix(words[index], "-") {
		flag := words[index]
		index++
		if !strings.Contains(flag, "=") && index < len(words) && !strings.HasPrefix(words[index], "-") && words[index] != "login" {
			if containerGlobalValueFlag[flag] || strings.HasPrefix(flag, "--") {
				index++
			}
		}
	}
	if index >= len(words) || words[index] != "login" {
		return false
	}
	rest := words[index+1:]
	for i, word := range rest {
		next := ""
		if i+1 < len(rest) {
			next = rest[i+1]
		}
		if value, ok := shortOption(word, next, "p", "u"); ok && exposed(value) {
			return true
		}
	}
	return false
}

// smbclientCarries catches `-U user%pass`, `--user=user%pass`, and the optional
// second positional `[password]` operand of `smbclient //host/share [password]`.
func smbclientCarries(words []string) bool {
	takesValue := "UWcdsOMIpRTDAlnmbtieL"
	operands := 0
	hasService := false
	for i := 0; i < len(words); i++ {
		word := words[i]
		next := ""
		if i+1 < len(words) {
			next = words[i+1]
		}
		if value, ok := shortOption(word, next, "U", "WcdsOMIpRTDAlnmbtieL"); ok {
			if _, pw, cut := strings.Cut(value, "%"); cut && exposed(pw) {
				return true
			}
			if word == "-U" {
				i++
			}
			continue
		}
		if strings.HasPrefix(word, "--user") {
			val := next
			if after, cut := strings.CutPrefix(word, "--user="); cut {
				val = after
			} else if word == "--user" {
				i++
			} else {
				continue
			}
			if _, pw, cut := strings.Cut(val, "%"); cut && exposed(pw) {
				return true
			}
			continue
		}
		if strings.HasPrefix(word, "-") {
			if !strings.HasPrefix(word, "--") && len(word) == 2 && strings.IndexByte(takesValue, word[1]) >= 0 {
				i++
			}
			continue
		}
		operands++
		if operands == 1 && (strings.HasPrefix(word, "//") || strings.HasPrefix(word, `\\`)) {
			hasService = true
			continue
		}
		if operands == 2 && hasService && exposed(word) {
			return true
		}
	}
	return false
}

// nmcliCarries catches bare key-value secret arguments such as
// `nmcli dev wifi connect SSID password <pw>` and `wifi-sec.psk <pw>`.
func nmcliCarries(words []string) bool {
	for i := 0; i+1 < len(words); i++ {
		key := strings.ToLower(words[i])
		if key == "password" || key == "psk" ||
			strings.HasSuffix(key, ".psk") || strings.HasSuffix(key, ".password") ||
			strings.HasSuffix(key, ".secret") || strings.HasSuffix(key, ".secrets") ||
			strings.HasSuffix(key, "-psk") || strings.HasSuffix(key, "-password") {
			if !strings.HasPrefix(words[i+1], "-") && exposed(words[i+1]) {
				return true
			}
		}
	}
	return false
}

// argumentTools take the name of a program as text: they search, list or manage
// it and never run it.
var argumentTools = []string{
	"grep", "egrep", "fgrep", "zgrep", "rg", "ag", "sed", "awk", "gawk", "mawk", "jq", "echo", "printf", "cat", "head", "tail", "less", "wc", "sort", "cut",
	"ls", "stat", "file", "readlink", "realpath", "md5sum", "sha256sum", "strings", "ldd", "getcap", "lsattr", "test", "[", "which", "whereis", "type", "man", "apropos",
	"dpkg", "dpkg-query", "apt", "apt-get", "apt-cache", "apt-file", "rpm", "dnf", "yum", "apk", "systemctl", "service", "journalctl", "ps", "pgrep", "pkill", "pidof", "killall",
	"rm", "cp", "mv", "chmod", "chown",
}

// wrapper is a program that runs the command behind its own options.
type wrapper struct {
	flags, takesValue string // its short options without and with a value
	operands          int    // its own words before the command
}

var wrappers = map[string]wrapper{
	"sudo": {"AbEeHnPSKk", "CDghpRrTtUu", 0}, "env": {"i0v", "uC", 0}, "nice": {"", "n", 0}, "ionice": {"t", "cn", 0}, "nohup": {}, "setsid": {"cfw", "", 0},
	"time": {"pv", "fo", 0}, "timeout": {"v", "ks", 1}, "stdbuf": {"", "ioe", 0}, "command": {"p", "", 0}, "exec": {"cl", "a", 0}, "builtin": {}, "busybox": {},
	"xargs": {"0rtpx", "aEdILnPs", 0},
}

var environment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// programAt is the word that is the program, behind sudo, env and the like. It is
// -1 when an option we do not know could make another word the program.
func programAt(words []string) int {
	for at := 0; at < len(words); {
		around, ok := wrappers[path.Base(words[at])]
		if !ok {
			return at
		}
		for at++; at < len(words) && (strings.HasPrefix(words[at], "-") || environment.MatchString(words[at])); at++ {
			if environment.MatchString(words[at]) {
				continue
			}
			if words[at] == "--" {
				at++
				break
			}
			group := strings.TrimLeft(words[at][1:], around.flags)
			switch {
			case group == "":
			case strings.IndexByte(around.takesValue, group[0]) < 0:
				return -1
			case len(group) == 1:
				at++
			}
		}
		at += around.operands
	}
	return -1
}
