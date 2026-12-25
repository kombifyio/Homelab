package datasubject

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// An access secret in a downloaded file is a door anyone who finds the file can
// open, so the person's data goes out without passwords, tokens and keys. What
// was left out is listed by its place, never by its value.

// exportFileBytes is the largest file of a homelab that is given with its text.
const exportFileBytes = 1 << 20

const exportWithheldText = "[withheld]"

// Reasons a file of a homelab is named without its text.
const (
	fileWithheldSecret     = "holds_access_secrets"
	fileWithheldUnreadable = "cannot_be_opened"
	fileWithheldBinary     = "not_text"
	fileWithheldLarge      = "too_large"
)

// exportSecretEndings are names of secrets, and of digests that can be tried
// against a guessed secret, besides those of pkg/secrets.
var exportSecretEndings = []string{
	"enc", "ciphertext", "jti", "passwordhash", "tokenhash", "sessionhash", "codehash", "secrethash", "keyhash", "verifierhash",
	"custodyhash", "connectionhash", "custodyref", "connectionref", "accesskeyid", "tokenid", "userdata", "cloudinit", "recoverykey",
	"passwd", "pwd", "privatekey",
}

// exportAnotherPerson stands for the account id of somebody else.
const exportAnotherPerson = "[another person]"

// exportPersonID is an account id of the sign-in service, also inside a personal
// tenant id: connection|id. An id without a digit is only taken for one after a
// connection name that is no ordinary word, so "github|gitlab" in a file stays.
var exportPersonID = regexp.MustCompile(`(?i)\b(auth0|google-oauth2|windowslive|waad|samlp|oidc|oauth2|apple|github|facebook|email|sms)(?:\||%7C)[A-Za-z0-9_.@+-]+(?:(?:\||%7C)[A-Za-z0-9_.@+-]+)*`)

type exportCleaner struct {
	// subject is the person who asks; every other account id is left out.
	subject  string
	withheld map[string]bool
}

// others replaces the account ids of other people.
func (c exportCleaner) others(text string) string {
	if !strings.Contains(text, "|") && !strings.Contains(text, "%7") {
		return text
	}
	return exportPersonID.ReplaceAllStringFunc(text, func(found string) string {
		id := strings.TrimRight(strings.NewReplacer("%7C", "|", "%7c", "|").Replace(found), ".")
		connection, rest, _ := strings.Cut(id, "|")
		switch strings.ToLower(connection) {
		case "apple", "github", "facebook", "email", "sms":
			if !strings.ContainsAny(rest, "0123456789") {
				return found
			}
		}
		if strings.EqualFold(id, c.subject) {
			return found
		}
		return exportAnotherPerson
	})
}

func (c exportCleaner) clean(at string, value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		named := namesSecret(typed)
		for key, item := range typed {
			place := at + "." + key
			if held(item) && (secretName(key) || named && strings.EqualFold(key, "value")) {
				c.withheld[place] = true
				continue
			}
			if sealedText(item) {
				c.withheld[place] = true
				continue
			}
			out[key] = c.clean(place, item)
		}
		return out
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			if sealedText(item) {
				c.withheld[at+"[]"] = true
				continue
			}
			out = append(out, c.clean(at+"[]", item))
		}
		return out
	case string:
		return c.others(exportText(typed))
	default:
		return value
	}
}

// sealedText is a sealed value, or bytes that say nothing to a person.
func sealedText(value any) bool {
	text, ok := value.(string)
	return ok && (strings.HasPrefix(text, auth.EncryptedPrefix) || strings.HasPrefix(text, `\x`))
}

// held reports a value that can carry a secret: text, or a group of values.
func held(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case map[string]any:
		return len(typed) > 0
	case []any:
		return len(typed) > 0
	default:
		return false
	}
}

func secretName(key string) bool {
	normalized := strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(strings.ToLower(key))
	for _, ending := range exportSecretEndings {
		if strings.HasSuffix(normalized, ending) {
			return true
		}
	}
	return secrets.NamesPlaintextSecret(key)
}

// namesSecret holds for a setting written as {"name": "DB_PASSWORD", "value": …}.
func namesSecret(entry map[string]any) bool {
	for _, key := range []string{"name", "key", "id", "env"} {
		if name, ok := entry[key].(string); ok && secretName(name) {
			return true
		}
	}
	return false
}

var (
	exportAssignment = regexp.MustCompile(`^(\s*(?:-\s+)?(?:export\s+)?["']?([A-Za-z0-9_.\-]+)["']?\s*[:=]\s*)(\S.*)$`)
	exportUserinfo   = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://[^\s:/@]+:)[^\s@/]+@`)
)

// exportText removes secrets from free text: known token shapes, a password in
// an address, and in a configuration text the value of a line that names a secret,
// with the lines that belong to it.
func exportText(text string) string {
	if strings.ContainsAny(text, ":=") {
		lines := strings.Split(text, "\n")
		out := lines[:0:0]
		inside := -1
		for _, line := range lines {
			indent := len(line) - len(strings.TrimLeft(line, " \t"))
			if inside >= 0 && (strings.TrimSpace(line) == "" || indent > inside) {
				continue
			}
			inside = -1
			if match := exportAssignment.FindStringSubmatch(line); match != nil && secretName(match[2]) {
				line, inside = match[1]+exportWithheldText, indent
			}
			out = append(out, line)
		}
		text = strings.Join(out, "\n")
		if strings.Contains(text, "://") {
			text = exportUserinfo.ReplaceAllString(text, "${1}"+exportWithheldText+"@")
		}
	}
	return secrets.Redact(text)
}

// secretFile names files that exist to hold secrets or that repeat them in a
// form no name gives away.
func secretFile(name string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(name, `\`, "/")))
	if strings.Contains(base, ".tfstate") || strings.HasPrefix(base, ".env") || strings.HasSuffix(base, ".env") || strings.HasPrefix(base, "id_") {
		return true
	}
	switch path.Ext(base) {
	case ".key", ".pem", ".p12", ".pfx", ".age", ".kdbx", ".jwk", ".tfvars", ".htpasswd":
		return true
	}
	for _, word := range []string{"secret", "password", "credential", "token", "htpasswd", "private"} {
		if strings.Contains(base, word) {
			return true
		}
	}
	return false
}

// file returns the text of one sealed file, or why only its name is given. A
// file that cannot be opened never holds back the rest.
func (o *exportWriter) file(name string, stored []byte) (any, string) {
	if secretFile(name) {
		return nil, fileWithheldSecret
	}
	if o.open == nil {
		return nil, fileWithheldUnreadable
	}
	plain, err := o.open(stored)
	if err != nil {
		return nil, fileWithheldUnreadable
	}
	if len(plain) > exportFileBytes {
		return nil, fileWithheldLarge
	}
	if !utf8.Valid(plain) || strings.ContainsRune(string(plain), 0) {
		return nil, fileWithheldBinary
	}
	var document any
	decoder := json.NewDecoder(strings.NewReader(string(plain)))
	decoder.UseNumber()
	if decoder.Decode(&document) == nil && !decoder.More() {
		switch document.(type) {
		case map[string]any, []any:
			return o.cleaner.clean("files."+path.Base(name), document), ""
		}
	}
	return o.cleaner.others(exportText(string(plain))), ""
}
