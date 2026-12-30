package stackkitcommand

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// Creating an own application from its desired document (StackKits
// own-application.create.review and own-application.create,
// docs/OWN_APPLICATIONS.md "Managed nodes"): the review resolves every image
// tag to its registry digest and starts nothing, the creation runs exactly
// that review with Owner approval.
const (
	// OwnApplicationCreateCapability is what a Guard advertises when its
	// pinned release dispatches both creation operations.
	OwnApplicationCreateCapability = "stackkit.own-application-create.v1"
	// MaxOwnApplicationDocumentBytes is the contract's own bound.
	MaxOwnApplicationDocumentBytes = 64 << 10
)

// Reasons a creation document is not admitted.
const (
	OwnApplicationReasonDocument   = "own_application_document_invalid"
	OwnApplicationReasonAdopted    = "own_application_document_adopted"
	OwnApplicationReasonSecrets    = "own_application_secrets_unsupported"
	OwnApplicationReasonCredential = "own_application_credential_in_environment"
	OwnApplicationReasonLocalBuild = "own_application_local_build_unsupported"
)

const ownApplicationNoCredential = "a credential never travels in a stored command"

// OwnApplicationDocumentError is a creation document that is not admitted: a
// stable reason code and a message that names fields, never values.
type OwnApplicationDocumentError struct {
	ReasonCode string
	Message    string
}

func (e *OwnApplicationDocumentError) Error() string { return e.Message }

// OwnApplicationCreateOperations are the catalog operations that create an own
// application.
func OwnApplicationCreateOperations() []string {
	return []string{"own-application." + OwnApplicationCreateReview, "own-application." + OwnApplicationCreate}
}

// OwnApplicationStepCreates reports the two steps that act on an application
// that does not exist yet and so has no service row.
func OwnApplicationStepCreates(step string) bool {
	return step == OwnApplicationCreateReview || step == OwnApplicationCreate
}

// OwnApplicationStepTakesDocument reports a step that is handed the document of
// an application the server does not have: its trial and the two steps that
// create it.
func OwnApplicationStepTakesDocument(step string) bool {
	return OwnApplicationStepCreates(step) || step == OwnApplicationTrial
}

// AdmitOwnApplicationDocument parses the desired document of a new own
// application by the contract StackKits publishes. Homelab stores the document
// with the job and sends it to the node, so it admits none that holds a
// credential. A secret the node makes itself never leaves it and is admitted; one
// a person enters needs a delivery that is sealed to the node, which a creation
// does not have yet.
func AdmitOwnApplicationDocument(raw []byte) (contract.Application, error) {
	application, err := contract.Parse(raw)
	switch {
	case err != nil:
		return application, &OwnApplicationDocumentError{OwnApplicationReasonDocument, err.Error()}
	case application.IsAdopted():
		return application, &OwnApplicationDocumentError{OwnApplicationReasonAdopted, "a homelab.own-application/v4 document is written only by Stack it"}
	case application.IsLocalBuild():
		return application, &OwnApplicationDocumentError{OwnApplicationReasonLocalBuild, "an image built on the server cannot be created here"}
	}
	if names := ownApplicationEnteredSecrets(application); len(names) != 0 {
		return application, &OwnApplicationDocumentError{OwnApplicationReasonSecrets,
			"an application that needs a secret from a person cannot be created here yet (" + strings.Join(names, ", ") + "): " + ownApplicationNoCredential}
	}
	if names := OwnApplicationCredentialNames(application); len(names) != 0 {
		return application, &OwnApplicationDocumentError{OwnApplicationReasonCredential,
			"the document holds a credential in " + strings.Join(names, ", ") + ": " + ownApplicationNoCredential}
	}
	return application, nil
}

// ownApplicationEnteredSecrets are the secret variables the node does not fill
// with a value it makes itself, so somebody would have to supply them.
func ownApplicationEnteredSecrets(application contract.Application) []string {
	made := application.GeneratedSlots()
	var names []string
	for slot := range application.SecretSlots() {
		if _, ok := made[slot]; !ok {
			names = append(names, slot)
		}
	}
	sort.Strings(names)
	return names
}

var (
	// The first pattern is the rule StackKits classifies the variables of an
	// adopted container by; the others are its common short forms and the two
	// options Redis takes its password by.
	ownApplicationCredentialKey = regexp.MustCompile(`(?:^|_)(?:KEY|TOKEN|PASSWORD|SECRET|PASS|PASSWD|PWD)$|(?:DB|USER|ADMIN|ROOT|REQUIRE)PASS$|^MASTERAUTH$`)
	// A number under a name such as MAX_TOKENS or TOKEN_TTL is a setting about
	// credentials, not one.
	ownApplicationAmount    = regexp.MustCompile(`^[0-9]{1,9}(?:\.[0-9]+)?[A-Za-z]{0,2}$`)
	ownApplicationAmountKey = regexp.MustCompile(`(?:^|_)(?:TOKENS|LENGTH|TTL|EXPIRES|EXPIRES_IN|EXPIRY_TIME|EXPIRATION|LIFETIME|RETENTION|DAYS|HOURS|MINUTES|SECONDS|AGE|LIMIT|SIZE|INTERVAL|TIMEOUT|DURATION|MAX|MIN|ROUNDS)$`)
	// Neither is what kind of credential is meant, such as passwordType: plain.
	ownApplicationKindKey = regexp.MustCompile(`(?:TYPE|FORMAT|ALGORITHM|POLICY|OPTIONS|CONNECTOR)$`)
	// Where a credential file lies, or the variable read in its place, is no
	// credential either.
	ownApplicationPath          = regexp.MustCompile(`^(?:(?:file://|\.{0,2})/[A-Za-z0-9._/-]*|env:[A-Za-z_][A-Za-z0-9_]*)$`)
	ownApplicationKeyFile       = regexp.MustCompile(`^[A-Za-z0-9._/-]+\.(?:key|pem|crt|p12|pfx|jks)$`)
	ownApplicationPathKey       = regexp.MustCompile(`_(?:PATH|FILE|DIR)$`)
	ownApplicationCredentialURL = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s:/@]*:[^\s/@]+@`)
	// ownApplicationReference is a value the node inserts from its own custody,
	// or one a program reads from its environment when it starts.
	ownApplicationReference = regexp.MustCompile(`\{\{(?:secret|generated):[A-Za-z0-9_-]+\}\}|\$\{[A-Za-z_][A-Za-z0-9_]*\}|\{?os\.getenv\(["'][A-Za-z_][A-Za-z0-9_]*["'](?:, ?(?:""|''))?\)\}?`)
	// ownApplicationFileSetting is one "name = value" or "name: value" line of a
	// configuration file, in the common formats.
	ownApplicationFileSetting = regexp.MustCompile(`(?m)^[\t ]*(?:export[\t ]+)?["']?([A-Za-z0-9_.-]+)["']?[\t ]*[:=][\t ]*["']?([^"'\s,;]+)`)
	// ownApplicationRedisPassword is the password line of a Redis configuration.
	ownApplicationRedisPassword = regexp.MustCompile(`(?m)^[\t ]*(?:requirepass|masterauth)[\t ]+[^\s]`)
)

// ownApplicationSwitch is a value that turns something on or off and so is no
// credential, whatever its variable is called (SHOW_PASSWORD_HINT=false).
func ownApplicationSwitch(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "true", "false", "yes", "no", "on", "off", "0", "1":
		return true
	}
	return false
}

// OwnApplicationCredential reports a variable whose name or value shows a
// credential. A switch such as SHOW_PASSWORD_HINT=false, an amount such as
// TOKEN_TTL=3600, a path such as TOKEN_FILE=/data/token, a key file such as KEY=tls.pem and a kind such as
// PASSWORD_TYPE=plain are none.
func OwnApplicationCredential(key, value string) bool {
	name := strings.ToUpper(key)
	if ownApplicationAmount.MatchString(value) && ownApplicationAmountKey.MatchString(name) || ownApplicationPath.MatchString(value) && ownApplicationPathKey.MatchString(name) || ownApplicationKeyFile.MatchString(value) {
		return false
	}
	named := (ownApplicationCredentialKey.MatchString(name) || secrets.NamesPlaintextSecret(key)) && !ownApplicationKindKey.MatchString(name)
	return !ownApplicationSwitch(value) && (named || ownApplicationCredentialURL.MatchString(value))
}

// ownApplicationSettingName reads a flag or a key of a configuration file as the
// variable name it stands for: --db-password and database.password become
// DB_PASSWORD and DATABASE_PASSWORD.
func ownApplicationSettingName(name string) string {
	return strings.NewReplacer("-", "_", ".", "_").Replace(strings.TrimLeft(name, "-"))
}

// ownApplicationScriptSettings are the options and assignments inside a shell
// script: --name=value and NAME=value, then --name value.
var ownApplicationScriptSettings = []*regexp.Regexp{
	regexp.MustCompile("((?:^|[\\s;&|(\"'`])-{0,2}([A-Za-z_][A-Za-z0-9_.-]*)=)" + `(?:"([^"\n]*)"|'([^'\n]*)'|([^\s"';&|]+))`),
	regexp.MustCompile("((?:^|[\\s;&|(\"'`])--?([A-Za-z][A-Za-z0-9_.-]*)[\\t ]+)" + `(?:"([^"\n]*)"|'([^'\n]*)'|([^\s"';&|-][^\s"';&|]*))`),
}

// ownApplicationShellValue is what a shell puts in when the script runs.
var ownApplicationShellValue = regexp.MustCompile("\\$[A-Za-z_][A-Za-z0-9_]*|\\$\\([^)]*\\)?|\\$[0-9@*#?]|`[^`]*`?")

// OwnApplicationScriptCredentials replaces every credential a shell script
// writes into an option or an assignment. A value the shell reads from a
// variable or another program is none.
func OwnApplicationScriptCredentials(script string, replace func(name, value string) string) string {
	for _, setting := range ownApplicationScriptSettings {
		script = setting.ReplaceAllStringFunc(script, func(found string) string {
			match := setting.FindStringSubmatch(found)
			name, value := ownApplicationSettingName(match[2]), match[3]+match[4]+match[5]
			written := ownApplicationShellValue.ReplaceAllString(ownApplicationReference.ReplaceAllString(value, ""), "")
			if written == "" || !OwnApplicationCredential(name, written) {
				return found
			}
			return match[1] + strings.Replace(found[len(match[1]):], value, replace(name, value), 1)
		})
	}
	return script
}

// ownApplicationArgumentCredential reports a start command that carries a
// credential: in an address, as --flag=value or as --flag value. Every process
// of the server can read a start command.
func ownApplicationArgumentCredential(arguments []string) bool {
	for i, argument := range arguments {
		argument = ownApplicationReference.ReplaceAllString(argument, "")
		if ownApplicationCredentialURL.MatchString(argument) {
			return true
		}
		if strings.ContainsAny(argument, " \t\n") {
			script := false
			OwnApplicationScriptCredentials(arguments[i], func(_, value string) string {
				script = true
				return value
			})
			if script {
				return true
			}
		}
		if !strings.HasPrefix(argument, "-") {
			continue
		}
		name, value, assigned := strings.Cut(argument, "=")
		if !assigned && i+1 < len(arguments) && !strings.HasPrefix(arguments[i+1], "-") {
			value = arguments[i+1]
		}
		if OwnApplicationCredential(ownApplicationSettingName(name), value) {
			return true
		}
	}
	return false
}

// ownApplicationFileCredential reports a configuration file that holds a
// credential instead of referring to it.
func ownApplicationFileCredential(content string) bool {
	content = ownApplicationReference.ReplaceAllString(content, "")
	if ownApplicationCredentialURL.MatchString(content) || ownApplicationRedisPassword.MatchString(content) {
		return true
	}
	for _, found := range ownApplicationFileSetting.FindAllStringSubmatch(content, -1) {
		// A brace opens a block, and an empty list holds nothing.
		if value := strings.Trim(strings.TrimPrefix(found[2], "[]"), "{}"); OwnApplicationCredential(ownApplicationSettingName(found[1]), value) {
			return true
		}
	}
	return false
}

// OwnApplicationCredentialNames are the places of a document whose name or
// value shows a credential: environment variables, start commands,
// configuration files and the text around a value the node makes, a project's
// prefixed with their service.
func OwnApplicationCredentialNames(application contract.Application) []string {
	var names []string
	collect := func(prefix string, environment map[string]string) {
		for key, value := range environment {
			if OwnApplicationCredential(key, value) {
				names = append(names, prefix+key)
			}
		}
	}
	collect("", application.Environment)
	for _, service := range application.Services {
		collect(service.Name+".", service.Environment)
		if ownApplicationArgumentCredential(service.Entrypoint) || ownApplicationArgumentCredential(service.Command) {
			names = append(names, service.Name+" start command")
		}
		for _, file := range service.ConfigFiles {
			if ownApplicationFileCredential(file.Content) {
				names = append(names, service.Name+":"+file.Path)
			}
		}
		for key, text := range service.SecretValues {
			if ownApplicationCredentialURL.MatchString(ownApplicationReference.ReplaceAllString(text, "")) {
				names = append(names, service.Name+"."+key)
			}
		}
	}
	sort.Strings(names)
	return names
}

// validateOwnApplicationCreation binds the creation fields to the steps that
// take a document and the document to the command's application.
func validateOwnApplicationCreation(c *agentpb.StackKitCommand, step string) error {
	if !OwnApplicationStepTakesDocument(step) {
		if len(c.OwnApplicationDocumentJson) != 0 || len(c.OwnApplicationResolvedImagesJson) != 0 {
			return errors.New("own application document and resolved images belong to its creation")
		}
		return nil
	}
	application, err := AdmitOwnApplicationDocument(c.OwnApplicationDocumentJson)
	if err != nil {
		return fmt.Errorf("own application creation document: %w", err)
	}
	if application.Name != c.OwnApplicationName {
		return errors.New("own application creation document names another application")
	}
	if step != OwnApplicationCreate {
		if c.OwnApplicationResolvedImage != "" || len(c.OwnApplicationResolvedImagesJson) != 0 {
			return errors.New("own application creation review and trial resolve the images themselves")
		}
		return nil
	}
	if !application.IsProject() {
		if c.OwnApplicationResolvedImage == "" || len(c.OwnApplicationResolvedImagesJson) != 0 {
			return errors.New("own application creation requires the digest reference its review resolved")
		}
		return nil
	}
	var resolved map[string]string
	if c.OwnApplicationResolvedImage != "" || json.Unmarshal(c.OwnApplicationResolvedImagesJson, &resolved) != nil {
		return errors.New("own application project creation requires the digest references its review resolved")
	}
	return OwnApplicationResolvedImagesComplete(application, resolved)
}

// OwnApplicationResolvedImagesComplete requires one digest reference for every
// service a project declares and for no other.
func OwnApplicationResolvedImagesComplete(application contract.Application, resolved map[string]string) error {
	if len(resolved) != len(application.Services) {
		return errors.New("own application project needs the resolved image of every service")
	}
	for _, service := range application.Services {
		if !ownApplicationImagePattern.MatchString(resolved[service.Name]) {
			return fmt.Errorf("own application service %s has no resolved image", service.Name)
		}
	}
	return nil
}

// OwnApplicationCreation is what the owner approves about a new application:
// where it answers, who may open it and from where, whether it may reach the
// Internet, the exact images and the volumes the backup covers. The approval
// repeats it, so nobody can approve another plan than the one they were shown.
type OwnApplicationCreation struct {
	Name     string `json:"name"`
	Hostname string `json:"hostname"`
	// SignIn reports that every address asks for the homelab's sign-in.
	SignIn bool `json:"sign_in"`
	// ReachableFromOutside is the reach the server gives the address. StackKits
	// keeps an application without a sign-in at home, also in a homelab that
	// opens away from home.
	ReachableFromOutside bool              `json:"reachable_from_outside"`
	OutboundInternet     bool              `json:"outbound_internet"`
	EgressTargets        []string          `json:"egress_targets,omitempty"`
	ResolvedImage        string            `json:"resolved_image,omitempty"`
	ResolvedImages       map[string]string `json:"resolved_images,omitempty"`
	BackupVolumes        []string          `json:"backup_volumes"`
	// Addresses are every address of an application that can have several, the
	// main one first; absent for one that always has exactly one.
	Addresses []OwnApplicationAddress `json:"addresses,omitempty"`
	// GeneratedSecrets are the names of the values the server makes itself.
	GeneratedSecrets []string `json:"generated_secrets,omitempty"`
	// IntegrationOptions are the optional integrations the document turns on;
	// absent when it turns on none.
	IntegrationOptions *ApplicationStackIntegrationOptions `json:"integration_options,omitempty"`
}

// OwnApplicationAddress is one address of a new application.
type OwnApplicationAddress struct {
	Hostname string `json:"hostname"`
	Service  string `json:"service"`
	SignIn   bool   `json:"sign_in"`
	// ReachableFromOutside is the reach the server gives this address.
	ReachableFromOutside bool `json:"reachable_from_outside"`
	// SignInExceptions are the paths the home network opens without the
	// homelab's sign-in, because the application asks for its own there.
	SignInExceptions []string `json:"sign_in_exceptions,omitempty"`
}

func (a OwnApplicationAddress) equal(other OwnApplicationAddress) bool {
	return a.Hostname == other.Hostname && a.Service == other.Service && a.SignIn == other.SignIn &&
		a.ReachableFromOutside == other.ReachableFromOutside && slices.Equal(a.SignInExceptions, other.SignInExceptions)
}

// ownApplicationHomeOnly is the exposure StackKits gives an address that
// answers on the home network only.
const ownApplicationHomeOnly = "local-only"

// OpenToEveryone reports an address that people outside the household could
// open without the homelab's sign-in. Only the owner in person decides that.
func (c OwnApplicationCreation) OpenToEveryone() bool {
	if len(c.Addresses) != 0 {
		return slices.ContainsFunc(c.Addresses, func(address OwnApplicationAddress) bool { return !address.SignIn && address.ReachableFromOutside })
	}
	return !c.SignIn && c.ReachableFromOutside
}

// chosenIntegrationOptions reads an absent choice as none turned on.
func chosenIntegrationOptions(options *ApplicationStackIntegrationOptions) ApplicationStackIntegrationOptions {
	if options == nil {
		return ApplicationStackIntegrationOptions{}
	}
	return *options
}

// DiffersFrom names the fields in which an approval departs from the reviewed
// creation; an approval that repeats the review names none.
func (c OwnApplicationCreation) DiffersFrom(reviewed OwnApplicationCreation) []string {
	var fields []string
	for _, field := range []struct {
		name string
		same bool
	}{
		{"name", c.Name == reviewed.Name},
		{"hostname", c.Hostname == reviewed.Hostname},
		{"sign_in", c.SignIn == reviewed.SignIn},
		{"reachable_from_outside", c.ReachableFromOutside == reviewed.ReachableFromOutside},
		{"outbound_internet", c.OutboundInternet == reviewed.OutboundInternet},
		{"egress_targets", slices.Equal(c.EgressTargets, reviewed.EgressTargets)},
		{"resolved_image", c.ResolvedImage == reviewed.ResolvedImage},
		{"resolved_images", maps.Equal(c.ResolvedImages, reviewed.ResolvedImages)},
		{"backup_volumes", slices.Equal(c.BackupVolumes, reviewed.BackupVolumes)},
		{"addresses", slices.EqualFunc(c.Addresses, reviewed.Addresses, OwnApplicationAddress.equal)},
		{"generated_secrets", slices.Equal(c.GeneratedSecrets, reviewed.GeneratedSecrets)},
		{"integration_options", chosenIntegrationOptions(c.IntegrationOptions) == chosenIntegrationOptions(reviewed.IntegrationOptions)},
	} {
		if !field.same {
			fields = append(fields, field.name)
		}
	}
	return fields
}

// ownApplicationCreationOf states the creation from the document the command
// carried and the images and volumes the node answered with.
func ownApplicationCreationOf(c *agentpb.StackKitCommand, raw rawOwnApplicationResult) (*OwnApplicationCreation, error) {
	if raw.Outcome != "reviewed" && raw.Outcome != "created" {
		return nil, nil
	}
	application, err := AdmitOwnApplicationDocument(c.OwnApplicationDocumentJson)
	if err != nil {
		return nil, err
	}
	out := &OwnApplicationCreation{
		Name: application.Name, Hostname: application.Hostname, SignIn: application.Protected(), OutboundInternet: application.OutboundEnabled(),
		// An answer without a known reach counts as reachable from outside.
		ReachableFromOutside: raw.Route.Exposure != ownApplicationHomeOnly,
		ResolvedImage:        raw.Record.Bundle.ResolvedImage, ResolvedImages: raw.Record.Bundle.ResolvedImages, BackupVolumes: append([]string{}, raw.BackupVolumes...),
	}
	if options := application.IntegrationOptions; options != nil && (options.SecurityObservability || options.MonitoringIntegration) {
		out.IntegrationOptions = &ApplicationStackIntegrationOptions{SecurityObservability: options.SecurityObservability, MonitoringIntegration: options.MonitoringIntegration}
	}
	for _, target := range application.EgressAllowlist {
		out.EgressTargets = append(out.EgressTargets, fmt.Sprintf("%s:%d/%s", target.Host, target.Port, target.Protocol))
	}
	if application.APIVersion == contract.APIVersionV5 {
		out.addV5(application, raw)
	}
	if application.IsProject() {
		return out, OwnApplicationResolvedImagesComplete(application, out.ResolvedImages)
	}
	if !ownApplicationImagePattern.MatchString(out.ResolvedImage) {
		return nil, errors.New("own application creation result names no resolved image")
	}
	return out, nil
}

// addV5 states what only a v5 document has: its addresses with the reach the
// node gives each, and the values the node makes.
func (c *OwnApplicationCreation) addV5(application contract.Application, raw rawOwnApplicationResult) {
	reach := map[string]string{}
	for _, route := range raw.Routes {
		reach[route.Host] = route.Exposure
	}
	c.SignIn = true
	for _, route := range application.RouteList() {
		c.SignIn = c.SignIn && route.Protected()
		c.Addresses = append(c.Addresses, OwnApplicationAddress{
			Hostname: route.Hostname, Service: route.Service, SignIn: route.Protected(),
			// As above: an address the answer does not name counts as reachable.
			ReachableFromOutside: reach[route.Hostname] != ownApplicationHomeOnly,
			SignInExceptions:     append([]string(nil), route.SignInExceptions...),
		})
	}
	for _, secret := range application.GeneratedSecrets {
		c.GeneratedSecrets = append(c.GeneratedSecrets, secret.Name)
	}
}
