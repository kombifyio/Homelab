// Package secrets provides centralized secret redaction for logs, command
// output, and any other text that may flow into persistent storage or external
// systems.
//
// The redactor matches a curated catalogue of high-confidence secret patterns
// (secret-provider tokens, AWS access keys, GitHub PATs, OpenAI keys, Render tokens,
// Slack tokens, Bearer tokens, SSH private-key blocks, generic password/token
// assignments, JSON fields and options, passwords in URLs) and replaces the
// secret value with [REDACTED] while preserving surrounding context where
// useful. Known-safe example tokens (allow-list)
// pass through untouched so that documentation snippets and test fixtures do
// not produce noisy false-positive replacements.
//
// Usage:
//
//	clean := secrets.Redact(commandOutput)
//
// For tests or callers that need a custom catalogue, build a Redactor:
//
//	r := secrets.NewRedactor(secrets.Options{Patterns: ..., AllowList: ...})
//	clean := r.Redact(input)
package secrets

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Pattern describes a single secret-detection rule. Replacement may use
// regexp back-references ($1, ${name}, …) — they are expanded against the
// matched substring via Regexp.ExpandString.
type Pattern struct {
	Name        string
	Regex       *regexp.Regexp
	Replacement string
	// Not recognizes a match that is no credential, on the match with the
	// characters before it.
	Not *regexp.Regexp
}

// Options configures a Redactor. Both fields are optional; nil/empty values
// fall back to the package-default catalogue and allow-list.
type Options struct {
	Patterns  []Pattern
	AllowList []string
}

// Redactor applies a fixed catalogue of secret patterns to input strings.
// Redactor is safe for concurrent use; the underlying compiled regexes are
// immutable after construction.
type Redactor struct {
	patterns  []compiledPattern
	allowList map[string]struct{}
	// fields also hides JSON fields by their name.
	fields bool
}

type compiledPattern struct {
	Pattern
	hasBackref bool
	fastCheck  func(string) bool
}

// NewRedactor returns a Redactor backed by the given options. Empty Patterns
// or AllowList fields are populated from the package defaults.
func NewRedactor(opts Options) *Redactor {
	var patterns []compiledPattern
	if len(opts.Patterns) == 0 {
		patterns = defaultCompiledPatterns
	} else {
		patterns = make([]compiledPattern, len(opts.Patterns))
		for i, p := range opts.Patterns {
			patterns[i] = compiledPattern{
				Pattern:    p,
				hasBackref: strings.ContainsRune(p.Replacement, '$'),
			}
		}
	}
	rawAllow := opts.AllowList
	if len(rawAllow) == 0 {
		rawAllow = defaultAllowList()
	}
	allow := make(map[string]struct{}, len(rawAllow))
	for _, a := range rawAllow {
		allow[a] = struct{}{}
	}
	return &Redactor{patterns: patterns, allowList: allow, fields: len(opts.Patterns) == 0}
}

// Redact returns s with every recognised secret value replaced. Empty input
// is returned unchanged. Allow-listed substrings (defined by Options.AllowList
// or the package defaults) pass through even when they match a pattern. JSON
// stays valid: its strings are read one by one, not as one line of text.
func (r *Redactor) Redact(s string) string {
	if r == nil || s == "" {
		return s
	}
	if r.fields {
		s = redactPairing(s)
	}
	if strings.IndexByte(s, '"') >= 0 && r.concerns(s) {
		return r.redactJSON(s)
	}
	return r.redactText(s)
}

// concerns reports a text that a pattern could match, also once the characters
// JSON writes as their code are read.
func (r *Redactor) concerns(s string) bool {
	return strings.Contains(s, `\u00`) || slices.ContainsFunc(r.patterns, func(p compiledPattern) bool { return p.fastCheck == nil || p.fastCheck(s) })
}

func (r *Redactor) redactText(s string) string {
	out := s
	for i := range r.patterns {
		p := &r.patterns[i]
		if p.fastCheck != nil && !p.fastCheck(out) {
			continue
		}
		if !p.hasBackref {
			out = p.Regex.ReplaceAllStringFunc(out, func(match string) string {
				if _, ok := r.allowList[match]; ok {
					return match
				}
				return p.Replacement
			})
			continue
		}
		matches := p.Regex.FindAllStringSubmatchIndex(out, -1)
		if len(matches) == 0 {
			continue
		}
		var b strings.Builder
		b.Grow(len(out))
		last := 0
		var expanded []byte
		for _, m := range matches {
			b.WriteString(out[last:m[0]])
			match := out[m[0]:m[1]]
			if _, ok := r.allowList[match]; ok || p.Not != nil && p.Not.MatchString(out[max(last, m[0]-notBefore):m[1]]) {
				b.WriteString(match)
			} else {
				expanded = p.Regex.ExpandString(expanded[:0], p.Replacement, out, m)
				b.Write(expanded)
			}
			last = m[1]
		}
		b.WriteString(out[last:])
		out = b.String()
	}
	return out
}

// notBefore is how much of the text before a match Pattern.Not gets to see.
const notBefore = 24

// Redact applies the package-default Redactor to s. The default Redactor is
// constructed lazily on first use and reused across calls.
func Redact(s string) string {
	defaultOnce.Do(func() {
		defaultRedactor = NewRedactor(Options{})
	})
	return defaultRedactor.Redact(s)
}

// SensitiveKey reports whether a structured field name denotes reusable
// credential material. Callers should omit matching fields rather than trying
// to transform values whose format may be unknown or encrypted.
func SensitiveKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	for _, marker := range []string{"token", "secret", "password", "credential", "authorization", "api_key", "private_key"} {
		if strings.Contains(key, marker) {
			return true
		}
	}
	return false
}

var (
	defaultRedactor *Redactor
	defaultOnce     sync.Once
)

// defaultCompiledPatterns holds the curated secret catalogue compiled once at
// startup with fast literal/keyword pre-checks so clean log lines skip regex
// evaluation with zero allocations.
var defaultCompiledPatterns = compileDefaultPatterns()

func compileDefaultPatterns() []compiledPattern {
	raw := defaultPatterns()
	out := make([]compiledPattern, len(raw))
	for i, p := range raw {
		out[i] = compiledPattern{
			Pattern:    p,
			hasBackref: strings.ContainsRune(p.Replacement, '$'),
			fastCheck:  defaultFastCheck(p.Name),
		}
	}
	return out
}

func defaultFastCheck(name string) func(string) bool {
	switch name {
	case "ssh-private-key-block":
		return func(s string) bool { return strings.Contains(s, "PRIVATE KEY-----") }
	case "provider-personal-token":
		return func(s string) bool { return strings.Contains(s, "dp.pt.") }
	case "provider-service-token":
		return func(s string) bool { return strings.Contains(s, "dp.st.") }
	case "aws-access-key":
		return func(s string) bool { return strings.Contains(s, "AKIA") }
	case "github-pat":
		return func(s string) bool { return strings.Contains(s, "gh") && strings.IndexByte(s, '_') >= 0 }
	case "openai-key":
		return func(s string) bool { return strings.Contains(s, "sk-") }
	case "render-api-token":
		return func(s string) bool { return strings.Contains(s, "rnd_") }
	case "slack-token":
		return func(s string) bool { return strings.Contains(s, "xox") }
	case "kombify-pairing-token":
		return func(s string) bool { return strings.Contains(s, "kpt1.") }
	case "kombify-runtime-agent-token":
		return func(s string) bool { return strings.Contains(s, "tsra.") }
	case "kombify-legacy-pairing-token":
		return func(s string) bool { return strings.Contains(s, "ks_") }
	case "bearer-token":
		return func(s string) bool { return strings.Contains(s, "Bearer") }
	case "url-password":
		return func(s string) bool { return strings.Contains(s, "://") && strings.IndexByte(s, '@') >= 0 }
	case "json-credential":
		return func(s string) bool {
			return strings.IndexByte(s, '"') >= 0 && strings.IndexByte(s, ':') >= 0 && namesCredential(s)
		}
	case "json-credential-escaped":
		return func(s string) bool { return strings.Contains(s, `\"`) && namesCredential(s) }
	case "quoted-assignment":
		return func(s string) bool {
			return hasAssignSeparator(s) && (strings.IndexByte(s, '"') >= 0 || strings.IndexByte(s, '\'') >= 0) && namesCredential(s)
		}
	case "password-flag", "credential-flag":
		return func(s string) bool { return strings.Contains(s, "--") && namesCredential(s) }
	case "generic-secret":
		return func(s string) bool { return hasAssignSeparator(s) && namesCredential(s) }
	case "client-secret":
		return func(s string) bool {
			return hasAssignSeparator(s) && (hasUnicodeFoldVariant(s) || containsASCIIFold(s, "secret"))
		}
	case "generic-password":
		return func(s string) bool {
			return hasAssignSeparator(s) && (hasUnicodeFoldVariant(s) || containsASCIIFold(s, "pass") || containsASCIIFold(s, "pwd"))
		}
	case "generic-api-key":
		return func(s string) bool {
			return hasAssignSeparator(s) && containsASCIIFold(s, "api") && (hasUnicodeFoldVariant(s) || containsASCIIFold(s, "key"))
		}
	case "generic-token-assignment":
		return func(s string) bool {
			return hasAssignSeparator(s) && (hasUnicodeFoldVariant(s) || containsASCIIFold(s, "token"))
		}
	default:
		return nil
	}
}

const (
	// credentialNames are the words a field name or assignment ends in.
	credentialNames = `password|passwd|pwd|passphrase|passcode|secret|credentials?|token|authorization|cookie|(?:api|access|private|secret|encryption|signing)[_-]?key|(?:\b|_)pass`
	// assignedNames are those that say so in front of a colon, too. "token:",
	// "secret:" and "pass:" begin a sentence as often as a credential.
	assignedNames = `password|passwd|pwd|passphrase|passcode|client[_-]?secret|_secret|(?:api|access|private|secret|encryption|signing)[_-]?key|_pass`
	// quotedValue is a value in quotes, also in quotes escaped by a JSON string.
	quotedValue = `\\+"(?:[^"\\]|\\+[^"\\])+\\+"|"(?:[^"\\]|\\.)+"|'(?:[^'\\]|\\.)+'`
	// bareValue goes up to a blank or a closing quote, so what is around the value
	// stays whole. A quote inside it, or one that is never closed, belongs to it.
	bareValue = `(?:\\*["'])?(?:[^\s"'\\]|\\+[^\s"'\\]|'[^\s"'\\,)}\]])+`
	// placeholder is the value in a usage text.
	placeholder = `<[A-Za-z][A-Za-z0-9 _-]*>$`
)

// namesCredential is the pre-check of the patterns built on credentialNames.
func namesCredential(s string) bool {
	return hasUnicodeFoldVariant(s) || containsASCIIFold(s, "pass") || containsASCIIFold(s, "pwd") ||
		containsASCIIFold(s, "secret") || containsASCIIFold(s, "token") || containsASCIIFold(s, "key") || containsASCIIFold(s, "credential") ||
		containsASCIIFold(s, "authorization") || containsASCIIFold(s, "cookie")
}

// defaultPatterns defines the curated secret catalogue. Order matters: the
// largest / most specific patterns run first so that later, more permissive
// patterns (generic password=, token=) do not match inside an already-redacted
// region. SSH private-key blocks run first because they are multi-line and
// could otherwise contain substrings that match other patterns.
func defaultPatterns() []Pattern {
	return []Pattern{
		{
			Name:        "ssh-private-key-block",
			Regex:       regexp.MustCompile(`(?s)-----BEGIN (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----.*?-----END (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----`),
			Replacement: `-----BEGIN PRIVATE KEY-----[REDACTED]-----END PRIVATE KEY-----`,
		},
		{
			Name:        "provider-personal-token",
			Regex:       regexp.MustCompile(`\bdp\.pt\.[A-Za-z0-9]{40,}\b`),
			Replacement: `dp.pt.[REDACTED]`,
		},
		{
			Name:        "provider-service-token",
			Regex:       regexp.MustCompile(`\bdp\.st\.[a-z0-9_-]+\.[A-Za-z0-9]{40,}\b`),
			Replacement: `dp.st.[REDACTED]`,
		},
		{
			Name:        "aws-access-key",
			Regex:       regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
			Replacement: `AKIA[REDACTED]`,
		},
		{
			Name:        "github-pat",
			Regex:       regexp.MustCompile(`\b(ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36,}\b`),
			Replacement: `${1}_[REDACTED]`,
		},
		{
			Name:        "openai-key",
			Regex:       regexp.MustCompile(`\bsk-[A-Za-z0-9]{20,}\b`),
			Replacement: `sk-[REDACTED]`,
		},
		{
			Name:        "render-api-token",
			Regex:       regexp.MustCompile(`\brnd_[A-Za-z0-9]{32,}\b`),
			Replacement: `rnd_[REDACTED]`,
		},
		{
			Name:        "slack-token",
			Regex:       regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}\b`),
			Replacement: `xox-[REDACTED]`,
		},
		{
			Name:        "kombify-pairing-token",
			Regex:       regexp.MustCompile(`\bkpt1\.[A-Za-z0-9_-]{1,340}\.[A-Za-z0-9_-]{43}\b`),
			Replacement: `kpt1.[REDACTED]`,
		},
		{
			Name:        "kombify-runtime-agent-token",
			Regex:       regexp.MustCompile(`\btsra\.(?:opaque|[A-Za-z0-9_-]{8,})\.[A-Za-z0-9_-]{43}\b`),
			Replacement: `tsra.[REDACTED]`,
		},
		{
			Name:        "kombify-legacy-pairing-token",
			Regex:       regexp.MustCompile(`\bks_[a-fA-F0-9]{64}\b`),
			Replacement: `ks_[REDACTED]`,
		},
		{
			Name:        "bearer-token",
			Regex:       regexp.MustCompile(`\bBearer\s+[A-Za-z0-9._\-]{16,}\b`),
			Replacement: `Bearer [REDACTED]`,
		},
		{
			Name:        "url-password",
			Regex:       regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^\s/?#:@"'<>]*):[^\s/?#"'<>]+@`),
			Replacement: `${1}:[REDACTED]@`,
		},
		// JSON is read field by field (redactJSON). These two are for what is left of
		// it in a text: cut off, or printed by another program.
		{
			Name:        "json-credential",
			Regex:       regexp.MustCompile(`(?i)((?:` + credentialNames + `)"\s*:\s*)(?:"(?:[^"\\]|\\.)+"?|-?[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)`),
			Replacement: `${1}"[REDACTED]"`,
		},
		{
			Name:        "json-credential-escaped",
			Regex:       regexp.MustCompile(`(?i)((?:` + credentialNames + `)(\\+")\s*:\s*)\\+"(?:[^"\\]|\\+[^"\\])+(?:\\+")?`),
			Replacement: `${1}${2}[REDACTED]${2}`,
		},
		// Quotes mark the whole value, so it may be short or hold spaces.
		{
			Name:        "quoted-assignment",
			Regex:       regexp.MustCompile(`(?i)((?:` + assignedNames + `)\s*[=:]|(?:` + credentialNames + `)\s*=)\s*(?:` + quotedValue + `)`),
			Replacement: `${1}[REDACTED]`,
		},
		{
			Name:        "password-flag",
			Regex:       regexp.MustCompile(`(?i)(--(?:[a-z0-9-]*(?:password|passwd|pwd|passphrase|passcode)|(?:[a-z0-9-]+-)?pass)[ \t]+)(?:` + quotedValue + `|(?:<[^<>\s]+>|[^\s"'\\-]|\\+[^\s"'\\])(?:[^\s"'\\]|\\+[^\s"'\\])*)`),
			Replacement: `${1}[REDACTED]`,
			Not:         regexp.MustCompile(placeholder),
		},
		{
			Name:        "credential-flag",
			Regex:       regexp.MustCompile(`(?i)(--[a-z0-9-]*(?:secret|token|credentials?|(?:api|access|private|secret|encryption|signing)-key)[ \t]+)(?:` + quotedValue + `|[A-Za-z0-9._~\-]{16,})`),
			Replacement: `${1}[REDACTED]`,
			Not:         regexp.MustCompile(placeholder),
		},
		// Identifier-suffix patterns: match keywords like PASSWORD / TOKEN /
		// API_KEY / CLIENT_SECRET when they appear at the END of an
		// identifier. The optional [A-Za-z_]* prefix captures common
		// vendor-prefixed names such as PGPASSWORD, MYSQL_PASSWORD, or
		// OAUTH_CLIENT_SECRET.
		{
			Name:        "client-secret",
			Regex:       regexp.MustCompile(`(?i)\b([A-Za-z_]*client[_-]?secret)\s*[=:]\s*[A-Za-z0-9._~\-]{16,}`),
			Replacement: `${1}=[REDACTED]`,
		},
		{
			Name:        "generic-password",
			Regex:       regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(?:password|passwd|pwd|passphrase|passcode)|(?-i:[A-Z0-9_]*_PASS))\s*[=:]\s*` + bareValue),
			Replacement: `${1}=[REDACTED]`,
			Not:         regexp.MustCompile(placeholder),
		},
		{
			Name:        "generic-secret",
			Regex:       regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(?:_secret|(?:access|private|secret|encryption|signing)[_-]?key)\s*[=:]|[A-Za-z0-9_]*secret\s*=)\s*[A-Za-z0-9._~+/\-]{16,}=*`),
			Replacement: `${1}[REDACTED]`,
		},
		{
			Name:        "generic-api-key",
			Regex:       regexp.MustCompile(`(?i)\b([A-Za-z_]*api[_-]?key)\s*[=:]\s*[A-Za-z0-9._~\-]{16,}`),
			Replacement: `${1}=[REDACTED]`,
		},
		{
			Name:        "generic-token-assignment",
			Regex:       regexp.MustCompile(`(?i)\b([A-Za-z_]*(?:api[_-]?|access[_-]?|refresh[_-]?|auth[_-]?)?token)\s*[=:]\s*(?:"[A-Za-z0-9._~\-]{16,}"|'[A-Za-z0-9._~\-]{16,}'|[A-Za-z0-9._~\-]{16,})`),
			Replacement: `${1}=[REDACTED]`,
			// A parser speaks of another kind of token.
			Not: regexp.MustCompile(`(?i)\b(?:unexpected|illegal|stray)\s+token\s*[:=][^:=]*$`),
		},
	}
}

func hasAssignSeparator(s string) bool {
	return strings.IndexByte(s, '=') >= 0 || strings.IndexByte(s, ':') >= 0
}

// hasUnicodeFoldVariant reports whether s contains a non-ASCII rune that Go's
// (?i) simple Unicode case folding maps onto ASCII letters used in the
// identifier-suffix pre-checks ('ſ' U+017F -> 's', 'K' U+212A Kelvin -> 'k').
func hasUnicodeFoldVariant(s string) bool {
	return strings.Contains(s, "\u017f") || strings.Contains(s, "\u212a")
}

func containsASCIIFold(s, lowerSub string) bool {
	n := len(lowerSub)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := lowerSub[0]
	firstUpper := first - ('a' - 'A')
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != first && c != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerSub[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// defaultAllowList enumerates substrings that look like secrets but are
// publicly known placeholders / examples. Treated case-sensitively.
func defaultAllowList() []string {
	return []string{
		"dp.pt.example",
		"dp.pt.test_token",
		"dp." + "pt." + strings.Repeat("0", 40),
		"AKIAIOSFODNN7EXAMPLE",
		"ghp_" + strings.Repeat("x", 36),
	}
}
