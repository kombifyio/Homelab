package apprecipe

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

var (
	// thirdPartyKey names credentials of somebody else's service: nobody can
	// make them up, the person has them or the application runs without.
	thirdPartyKey = regexp.MustCompile(`SMTP|MAIL|IMAP|POP3|AWS|(?:^|_)S3|R2_|AZURE|GOOGLE|GCP|GCS|GITHUB|GITLAB|BITBUCKET|DISCORD|SLACK|TELEGRAM|TWILIO|STRIPE|PAYPAL|OPENAI|ANTHROPIC|CLAUDE|GEMINI|MISTRAL|GROQ|DEEPSEEK|OPENROUTER|COHERE|HUGGING|(?:^|_)HF_|REPLICATE|ELEVENLABS|TAVILY|SERP|CLIENT_SECRET|CLIENT_ID|OAUTH|OIDC|LDAP|SAML|SENTRY|POSTHOG|CAPTCHA|TURNSTILE|CLOUDFLARE|(?:^|_)CF_|TUNNEL|LICEN[CS]E|RESEND|SENDGRID|MAILGUN|POSTMARK|PUSHOVER|VAPID|FCM|APNS|TMDB|SPOTIFY|DEEZER|LASTFM|UNSPLASH|PEXELS|GIPHY|MAPBOX|WEBHOOK_URL|APP_ID|TS_AUTHKEY`)
	// providerKey is the key of some service's interface, such as ACME_API_KEY.
	providerKey = regexp.MustCompile(`^[A-Z0-9_]+_API_(?:KEY|TOKEN)$`)
	// passwordLike is wider than a credential's name: a variable that takes the
	// same text as a known credential is the same credential.
	passwordLike = regexp.MustCompile(`PASS|PWD|SECRET|TOKEN|KEY|AUTH`)
	// signInKey names a password a person types into the application itself.
	signInKey = regexp.MustCompile(`(?:ADMIN|SUPERUSER|INITIAL|DEFAULT|WEB|UI|LOGIN|BASIC_?AUTH|USER)[A-Z0-9_]*PASS|^PASSWORD$`)
	// urlPassword finds the password in scheme://user:password@host.
	urlPassword = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s:/@]*:)([^\s/@]+)(@)`)
)

func credential(key, value string) bool {
	return stackkitcommand.OwnApplicationCredential(key, value)
}

func credentialName(name string) bool { return credential(name, "x") }

// secretEntry is one secret value while a draft is built.
type secretEntry struct {
	value SecretValue
	// bySource: the source itself generates this value and says how.
	bySource bool
	required bool
	uses     []*setting
}

// setting is one environment variable of one service.
type setting struct {
	service *composeService
	key     string
	value   string
	dropped bool
	// carried: the variable only hands a secret value to a file or a start
	// command.
	carried bool
}

// credentialKey is the name a setting is judged by.
func (s *setting) credentialKey() string {
	return strings.TrimPrefix(strings.ToUpper(s.key), carriedPrefix)
}

// secretRegister collects the secret values of a draft by name.
type secretRegister struct {
	entries map[string]*secretEntry
	// literals maps a credential written into the source to its name, so the
	// same text in two places becomes one value.
	literals map[string]string
}

func newSecretRegister(declared map[string]SecretValue) *secretRegister {
	register := &secretRegister{entries: map[string]*secretEntry{}, literals: map[string]string{}}
	for name, value := range declared {
		value.Name = secretName(name)
		register.entries[value.Name] = &secretEntry{value: boundedValue(value), bySource: true}
	}
	return register
}

// boundedValue keeps a generated value within what StackKits makes. A longer
// or shorter one in a source is a random text of any length.
func boundedValue(value SecretValue) SecretValue {
	shortest, longest := 16, 128
	switch value.Format {
	case FormatUUID, "":
		value.Length = 0
		return value
	case FormatHex:
		longest = 256
		value.Length += value.Length % 2
	case FormatBase64:
		longest = 96
	}
	value.Length = min(max(value.Length, shortest), longest)
	return value
}

// named returns the marker of the secret value a variable stands for.
func (s *secretRegister) named(variable string, required bool) string {
	name := secretName(variable)
	entry := s.entries[name]
	if entry == nil {
		entry = &secretEntry{value: SecretValue{Name: name}}
		s.entries[name] = entry
	}
	entry.required = entry.required || required
	return SecretMarker(name)
}

// literal returns the marker of a credential written into the source.
func (s *secretRegister) literal(value string, at *setting) string {
	name := s.literals[value]
	if name == "" {
		name = secretName(at.key)
		if s.entries[name] != nil {
			name = secretName(at.service.name + "-" + at.key)
		}
		for number := 2; s.entries[name] != nil; number++ {
			name = secretName(at.service.name + "-" + at.key + "-" + strconv.Itoa(number))
		}
		s.literals[value] = name
		marker := s.named(name, false)
		// The example shows the form the application expects.
		entry := s.entries[name]
		switch {
		case hexExample.MatchString(value) && len(value)%2 == 0:
			entry.value.Format, entry.value.Length = FormatHex, len(value)
		case uuidExample.MatchString(value):
			entry.value.Format = FormatUUID
		}
		return marker
	}
	return s.named(name, false)
}

var (
	hexExample  = regexp.MustCompile(`^[0-9a-f]{16,256}$`)
	uuidExample = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// readSettings turns the environment of every service into settings and moves
// every credential into the register, so none stays in a document.
func (d *drafter) readSettings(services []*composeService) []*setting {
	var settings []*setting
	for _, service := range services {
		for _, key := range sortedNames(service.environment) {
			if coolifyAddress.MatchString(key) {
				continue // Coolify's own switch for an address
			}
			settings = append(settings, &setting{service: service, key: key, value: service.environment[key]})
		}
	}
	d.hosts.rewrite(settings)
	for _, item := range settings {
		d.replaceAddress(item)
	}
	for _, item := range settings {
		d.readCredential(item)
	}
	for _, item := range settings {
		d.linkCredential(item)
	}
	settings = d.carrySecrets(services, settings)
	for _, item := range settings {
		for _, use := range secretUsePattern.FindAllStringSubmatch(item.value, -1) {
			if entry := d.secrets.entries[use[1]]; entry != nil {
				entry.uses = append(entry.uses, item)
			}
		}
	}
	return settings
}

// readCredential moves the credential of one setting into the register.
func (d *drafter) readCredential(item *setting) {
	item.value = d.urlCredentials(item.value, item)
	if strings.Contains(item.value, secretMarker) || strings.Contains(item.value, derivedMarker) {
		return
	}
	if !credential(item.key, item.value) {
		return
	}
	if open := openVariables(item.value); len(open) != 0 {
		item.value = d.secrets.named(item.key, strings.Contains(item.value, requiredMarker))
		return
	}
	if rest, laravel := strings.CutPrefix(item.value, "base64:"); laravel {
		item.value = "base64:" + d.secrets.literal(rest, item)
		entry := d.secrets.entries[d.secrets.literals[rest]]
		entry.value.Format, entry.value.Length, entry.bySource = FormatBase64, 32, true
		return
	}
	if passwordHash.MatchString(item.value) {
		d.findings.add(codeDerivedSecret, part(item.service.name, "environment", item.key))
		return
	}
	item.value = d.secrets.literal(item.value, item)
}

// writtenCredential moves a credential written into a file or a start command
// into the register. A hash stands for a password nobody can read back from it.
func (d *drafter) writtenCredential(value string, at *setting, where string) string {
	switch {
	case value == "" || strings.Contains(value, markerPrefix) || variableReference.MatchString(value):
		return value
	case passwordHash.MatchString(value):
		d.findings.add(codeDerivedSecret, where)
		return DerivedMarker(at.key)
	}
	return d.secrets.literal(value, at)
}

// urlCredentials moves the password in scheme://user:password@host into the
// register.
func (d *drafter) urlCredentials(value string, at *setting) string {
	return urlPassword.ReplaceAllStringFunc(value, func(found string) string {
		match := urlPassword.FindStringSubmatch(found)
		if strings.Contains(match[2], secretMarker) || strings.Contains(match[2], derivedMarker) || variableReference.MatchString(match[2]) {
			return found
		}
		if open := openVariables(match[2]); len(open) != 0 {
			return match[1] + d.secrets.named(open[0], strings.Contains(match[2], requiredMarker)) + match[3]
		}
		return match[1] + d.secrets.literal(match[2], at) + match[3]
	})
}

// linkCredential finds a credential under a name that does not show it, such
// as DB_PASS beside POSTGRES_PASSWORD with the same text.
func (d *drafter) linkCredential(item *setting) {
	name := d.secrets.literals[item.value]
	if name != "" && passwordLike.MatchString(strings.ToUpper(item.key)) {
		item.value = SecretMarker(name)
	}
}

// settleSecrets decides for each secret value whether it is made or asked for,
// and leaves an optional one out until the person wants it.
func (d *drafter) settleSecrets() []SecretValue {
	values := []SecretValue{}
	for _, name := range sortedNames(d.secrets.entries) {
		entry := d.secrets.entries[name]
		entry.uses = slices.DeleteFunc(entry.uses, func(use *setting) bool { return use.dropped })
		if len(entry.uses) == 0 {
			continue
		}
		foreign, whole := !entry.bySource, true
		for _, use := range entry.uses {
			_, serves := backing(use.service.image)
			foreign = foreign && !serves && d.foreignCredential(use.credentialKey(), entry, name)
			whole = whole && use.value == SecretMarker(name)
			if !serves && signInKey.MatchString(use.credentialKey()) {
				entry.value.SignIn = !foreign
			}
		}
		if !foreign {
			entry.value.Kind = SecretGenerated
			if entry.value.Format == "" {
				entry.value.Format, entry.value.Length = FormatAlphanumeric, 32
				d.findings.add(codeSecretFormat, part(entry.uses[0].service.name, "environment", entry.uses[0].key))
			}
			values = append(values, entry.value)
			continue
		}
		optional := whole && !entry.required
		wanted := !optional || slices.Contains(d.options.Secrets, name)
		question := Question{ID: name, Kind: QuestionSecret, Service: entry.uses[0].service.name, Key: entry.uses[0].key, Required: !optional,
			Text: "This credential belongs to another service, so the server cannot make it. The document names it and never holds it. " + notDeliveredYet}
		if optional {
			question.Text = "This credential of another service is optional and left out. Name it under secrets to include it. " + notDeliveredYet
		}
		d.questions = append(d.questions, question)
		if !wanted {
			for _, use := range entry.uses {
				use.dropped = true
			}
			continue
		}
		d.findings.add(codeEnteredSecret, part(entry.uses[0].service.name, "environment", entry.uses[0].key))
		entry.value.Kind, entry.value.Format, entry.value.Length, entry.value.SignIn = SecretProvided, "", 0, false
		values = append(values, entry.value)
	}
	return values
}

// notDeliveredYet is what a secret a person enters means today.
const notDeliveredYet = "Homelab cannot hand an entered secret to the server yet and refuses a creation that names one."

// checkMixedSecrets finds a setting that joins a password the server makes
// with one a person enters: neither of them knows the whole text.
func (d *drafter) checkMixedSecrets(settings []*setting, values []SecretValue) {
	kinds := map[string]string{}
	for _, value := range values {
		kinds[value.Name] = value.Kind
	}
	for _, item := range settings {
		found := map[string]bool{}
		for _, use := range secretUsePattern.FindAllStringSubmatch(item.value, -1) {
			found[kinds[use[1]]] = true
		}
		if !item.dropped && found[SecretGenerated] && found[SecretProvided] {
			d.findings.add(codeMixedSecret, part(item.service.name, "environment", item.key))
		}
	}
}

var (
	// backingKey names the backing container a setting belongs to.
	backingKey = regexp.MustCompile(`REDIS|VALKEY|KEYDB|POSTGRES|PGSQL|(?:^|_)PG_?|MYSQL|MARIADB|MONGO|RABBIT|AMQP|(?:^|_)DB_|DATABASE`)
	signInPart = regexp.MustCompile(`PASS|PWD|SECRET$|TOKEN$`)
)

// connectionPassword reports the password an application signs in to its own
// database, cache or queue with.
func connectionPassword(key string) bool {
	key = strings.ToUpper(key)
	return backingKey.MatchString(key) && signInPart.MatchString(key)
}

// foreignCredential reports a credential somebody else issues. A provider key
// only one container reads and the source leaves open is one too, unless it is
// named after the application itself.
func (d *drafter) foreignCredential(key string, entry *secretEntry, name string) bool {
	if thirdPartyKey.MatchString(key) {
		return true
	}
	return len(entry.uses) == 1 && !d.writtenOut(name) && providerKey.MatchString(key) &&
		!strings.HasPrefix(strings.ReplaceAll(key, "_", ""), strings.ToUpper(squashName(d.about.key)))
}

// checkFixedPasswords finds a credential for a backing container that the
// container itself never receives. A random value would lock the application
// out, and the known one cannot stand in a document.
func (d *drafter) checkFixedPasswords(services []*composeService, settings []*setting) {
	received := map[string]bool{}
	serving := map[string]bool{}
	for _, service := range services {
		if _, serves := backing(service.image); !serves {
			continue
		}
		serving[service.name] = true
		for _, item := range settings {
			if item.service == service {
				for _, use := range secretUsePattern.FindAllStringSubmatch(item.value, -1) {
					received[use[1]] = true
				}
			}
		}
	}
	if len(serving) == 0 {
		return
	}
	for _, item := range settings {
		uses := secretUsePattern.FindAllStringSubmatch(item.value, -1)
		if len(uses) == 0 || received[uses[0][1]] || serving[item.service.name] {
			continue
		}
		entry := d.secrets.entries[uses[0][1]]
		address := urlHost.FindStringSubmatch(item.value)
		switch {
		case address != nil && serving[address[1]]:
			d.findings.add(codeFixedPassword, part(item.service.name, "environment", item.key))
		case address == nil && connectionPassword(item.key) && !thirdPartyKey.MatchString(strings.ToUpper(item.key)):
			if entry != nil && !entry.bySource && !d.writtenOut(entry.value.Name) {
				item.dropped = true // open in the source, and nothing asks for it
				d.findings.add(codeSettingLeftOut, part(item.service.name, "environment", item.key))
				continue
			}
			d.findings.add(codeFixedPassword, part(item.service.name, "environment", item.key))
		}
	}
}

// urlHost finds the host of scheme://user:password@host.
var urlHost = regexp.MustCompile(`://[^\s/@]*@([A-Za-z0-9.-]+)`)

// writtenOut reports a secret value that stood as text in the source.
func (d *drafter) writtenOut(name string) bool {
	for _, known := range d.secrets.literals {
		if known == name {
			return true
		}
	}
	return false
}
