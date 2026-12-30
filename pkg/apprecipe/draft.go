package apprecipe

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"
)

// What a draft came to.
const (
	// FitFits: the document runs the application as its source describes it.
	FitFits = "fits"
	// FitWithChanges: it runs without the parts the findings name.
	FitWithChanges = "fits_with_changes"
	// FitNeedsAnswers: a required question is open; there is no document yet.
	FitNeedsAnswers = "needs_answers"
	// FitDoesNotFit: an own application never gets a part of it.
	FitDoesNotFit = "does_not_fit"
)

var fitOrder = map[string]int{FitFits: 0, FitWithChanges: 1, FitNeedsAnswers: 2, FitDoesNotFit: 3}

// Draft is a recipe with what the document does not carry. Its recipe has a
// document only when Fit is fits or fits_with_changes.
type Draft struct {
	Recipe   Recipe    `json:"recipe"`
	Fit      string    `json:"fit"`
	Findings []Finding `json:"findings"`
}

// Options are the answers and choices of one draft.
type Options struct {
	// Name is the name of the application on the homelab; empty takes the key.
	Name string `json:"name,omitempty"`
	// Variables answer setting questions. None may be a credential.
	Variables map[string]string `json:"variables,omitempty"`
	// Secrets name the optional credentials the person wants to enter.
	Secrets []string `json:"secrets,omitempty"`
	// WebService and WebPort choose the web page when the source is ambiguous.
	WebService string `json:"web_service,omitempty"`
	WebPort    int    `json:"web_port,omitempty"`
	// OutboundInternet decides whether the application reaches the Internet.
	// Without a choice the draft decides by what it knows (internet.go).
	OutboundInternet *bool `json:"outbound_internet,omitempty"`
}

// maxServices is how many containers one own application runs.
const maxServices = 8

// about is what is known of the application beside its source.
type about struct {
	key string
	// id is the catalog application, "" for one the catalog does not know.
	id       string
	recipe   Recipe
	webPorts []int
	tls      bool
}

type drafter struct {
	input     sourceInput
	options   Options
	about     about
	facts     map[string]variableFacts
	findings  *findings
	questions []Question
	open      map[string]bool
	secrets   *secretRegister
	hosts     hostNames
	routes    []webRoute
	// webPorts maps the ports people open to the placeholder of their address.
	webPorts map[int]string
}

// build drafts one source. Only a source that cannot be read, or an answer
// that is refused, is an error; everything else is a finding.
func build(input sourceInput, options Options, known about) (Draft, error) {
	d := &drafter{input: input, options: options, about: known, findings: &findings{}, open: map[string]bool{},
		secrets: newSecretRegister(input.secrets), webPorts: map[int]string{}}
	d.chooseMainAddress()
	if err := d.answer(); err != nil {
		return Draft{}, err
	}
	reader := &composeReader{input: d.input, fill: &interpolator{variables: d.input.variables}, findings: d.findings, open: d.open}
	services := reader.readServices()
	if reader.fill.exhausted() {
		return Draft{}, composeErrorf("the Compose text is too large once its variables are filled in")
	}
	if len(services) == 0 {
		return Draft{}, composeErrorf("the Compose text has no services")
	}
	if len(services) > maxServices {
		d.findings.add(codeTooManyServices, "services")
	}
	if err := d.webPage(services); err != nil {
		return Draft{}, err
	}
	d.hosts = nameServices(services, d.findings)
	d.hosts.rewriteTexts(services)
	d.checkSharedStorage(services)
	for _, service := range services {
		d.readParts(service)
	}
	settings := d.readSettings(services)
	d.checkFixedPasswords(services, settings)
	for _, service := range services {
		if len(service.environment) > 64 {
			d.findings.add(codeEnvironmentSize, part(service.name, "environment"))
		}
	}
	d.settleSettings(settings)
	values := d.settleSecrets()
	d.checkMixedSecrets(settings, values)
	clearDropped(services, settings)
	outbound := d.chooseOutbound(settings)
	for _, name := range sortedNames(d.open) {
		d.askSetting(name, nil, true)
	}

	draft := Draft{Recipe: known.recipe}
	recipe := &draft.Recipe
	recipe.APIVersion, recipe.Evidence = APIVersion, Evidence{State: EvidenceDraft}
	recipe.SecretValues, recipe.Secrets = values, []Secret{}
	recipe.MinimumMemory = d.memory(services)
	name := d.name()
	if !d.findings.has(EffectRefused) && !d.waiting() {
		document := documentBuilder{name: name, services: services, routes: d.routes, settings: settings, values: values, outbound: outbound}
		if fields, secrets, err := document.build(); err != nil {
			d.refuseDocument(err)
		} else {
			recipe.Document, recipe.Secrets = fields, secrets
			if _, err := recipe.Application(); err != nil {
				d.refuseDocument(err)
				recipe.Document, recipe.Secrets = nil, []Secret{}
			}
		}
	}
	recipe.Questions = d.sortedQuestions()
	draft.Findings, draft.Fit = d.findings.sorted(), d.fit()
	if err := recipe.Validate(); err != nil {
		return Draft{}, composeErrorf("no valid recipe comes out of this source: %s", err)
	}
	return draft, nil
}

// kindOf is provided as soon as one value of the template is.
func kindOf(template string, values []SecretValue) string {
	for _, value := range values {
		if value.Kind == SecretProvided && strings.Contains(template, SecretMarker(value.Name)) {
			return SecretProvided
		}
	}
	return SecretGenerated
}

func (d *drafter) refuseDocument(err error) {
	d.findings.add(codeNotAdmitted, "document")
	for index := range d.findings.list {
		if d.findings.list[index].Code == codeNotAdmitted {
			d.findings.list[index].Message += " " + err.Error()
		}
	}
}

func (d *drafter) fit() string {
	switch {
	case d.findings.has(EffectRefused):
		return FitDoesNotFit
	case d.waiting():
		return FitNeedsAnswers
	case d.findings.has(EffectChanged):
		return FitWithChanges
	}
	return FitFits
}

// waiting reports an open question the document cannot do without. A required
// credential does not hold it back: the document only names it.
func (d *drafter) waiting() bool {
	return slices.ContainsFunc(d.questions, func(q Question) bool { return q.Required && q.Kind != QuestionSecret })
}

func (d *drafter) sortedQuestions() []Question {
	questions := append([]Question{}, d.questions...)
	slices.SortStableFunc(questions, func(a, b Question) int {
		if a.Required != b.Required {
			if a.Required {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return questions
}

func (d *drafter) name() string {
	name := d.options.Name
	if name == "" {
		name = strings.TrimPrefix(d.about.key, ownKeyPrefix)
	}
	if !contract.ValidName(name) || strings.HasPrefix(name, "kombify") || strings.HasPrefix(name, "stackkit") {
		name = strings.Trim(("app-" + name)[:min(len(name)+4, 40)], "-")
	}
	return name
}

const maxAnswers = 64

// answerPattern is one line without control characters.
var answerPattern = regexp.MustCompile(`^[^\x00-\x1f\x7f]*$`)

var addressVariable = regexp.MustCompile(`(?:^|_)(?:DOMAIN|FQDN|HOSTNAME|DOMAIN_NAME)$`)

// answer joins the answers of the caller with what the source leaves open: a
// credential becomes a secret value and the application's own address its
// placeholder, before any setting is read.
func (d *drafter) answer() error {
	if d.options.Name != "" && !contract.ValidName(d.options.Name) {
		return composeErrorf("name must be 1..40 lowercase DNS characters")
	}
	if len(d.options.Variables) > maxAnswers || len(d.options.Secrets) > maxAnswers {
		return composeErrorf("at most %d variables and %d secrets can be answered", maxAnswers, maxAnswers)
	}
	d.facts = scanVariables(d.input.tree)
	variables := make(map[string]string, len(d.input.variables)+len(d.facts))
	for name, value := range d.input.variables {
		variables[name] = value
	}
	for name, value := range d.options.Variables {
		if variableName.FindString(name) != name || name == "" || len(name) > 128 || len(value) > 2048 || !answerPattern.MatchString(value) {
			return composeErrorf("variables are plain settings of one line")
		}
		if rest := strings.ReplaceAll(value, HostnamePlaceholder, ""); strings.Contains(rest, markerPrefix) {
			return composeErrorf("a variable uses a reserved placeholder")
		}
		if credential(name, value) || strings.Contains(variables[name], secretMarker) {
			return composeErrorf("%s is a credential: it never goes into a draft; the person enters it as a secret", name)
		}
		variables[name] = value
	}
	for name, facts := range d.facts {
		if _, answered := variables[name]; answered {
			continue
		}
		upper := strings.ToUpper(name)
		foreign := thirdPartyKey.MatchString(upper)
		switch {
		case credentialName(name) && (!facts.defaulted || credential(name, facts.fallback) || facts.fallback == "" && foreign):
			variables[name] = d.secrets.named(name, facts.required)
		case !facts.defaulted && !foreign && addressVariable.MatchString(upper):
			variables[name] = HostnamePlaceholder
			d.questions = append(d.questions, Question{ID: name, Kind: QuestionSetting, Default: HostnamePlaceholder,
				Text: "The source leaves this address open. The application's own address in the homelab is used unless another one is given."})
		}
	}
	d.input.variables = variables
	return nil
}

// askSetting asks for one open variable.
func (d *drafter) askSetting(name string, at *setting, required bool) {
	for index := range d.questions {
		if d.questions[index].ID == name {
			d.questions[index].Required = d.questions[index].Required || required
			return
		}
	}
	question := Question{ID: name, Kind: QuestionSetting, Required: required}
	question.Text = "The source leaves this setting open, and the application needs it."
	if !required {
		question.Text = "The source leaves this setting open. Without an answer it is left out."
	}
	if at != nil {
		question.Service, question.Key = at.service.name, at.key
	}
	d.questions = append(d.questions, question)
}

// settleSettings asks for the variables nobody answered and leaves out the
// settings that hold nothing else.
func (d *drafter) settleSettings(settings []*setting) {
	for _, item := range settings {
		where := part(item.service.name, "environment", item.key)
		if variableName.FindString(item.key) != item.key || len(item.key) > 128 {
			d.findings.add(codeEnvironmentName, where)
		}
		if len(item.value) > 4096 || strings.ContainsAny(item.value, "\x00\r\n") {
			d.findings.add(codeEnvironmentValue, where)
		}
		if strings.Contains(item.value, derivedMarker) {
			d.findings.add(codeDerivedSecret, where)
		}
		open := openVariables(item.value)
		if len(open) == 0 {
			continue
		}
		whole := len(open) == 1 && markerPattern.ReplaceAllString(item.value, "") == ""
		if whole && !strings.Contains(item.value, requiredMarker) {
			d.askSetting(open[0], item, false)
			item.dropped = true
			continue
		}
		for _, name := range open {
			d.askSetting(name, item, true)
		}
	}
}

// publicKey names a setting that holds the address people open.
var (
	publicKey   = regexp.MustCompile(`(?:^|_)(?:APP|BASE|PUBLIC|SITE|ROOT|EXTERNAL|NEXTAUTH|AUTH|BETTER_AUTH|WEB|WEBSITE|SERVER|FRONTEND|CANONICAL|INSTANCE|HOME|MAIN|DOMAIN|ORIGIN|ORIGINS|HOST|HOSTNAME|OVERWRITEHOST)(?:_|$)|URL$|URI$|ORIGINS?$`)
	internalKey = regexp.MustCompile(`INTERNAL|HEALTH|DATABASE|(?:^|_)DB_|REDIS|MONGO|POSTGRES|MYSQL|AMQP|RABBIT|SMTP|MAIL`)
	// placeholderHost is an address an author wrote for the reader to replace.
	placeholderHost = regexp.MustCompile(`(https?://)?((?:[A-Za-z0-9-]+\.)*(?:example\.(?:com|org|net)|(?:your-?|my-?)(?:domain|site|host|server)[a-z0-9-]*(?:\.[a-z]+)+|domain\.(?:com|tld)))(:[0-9]{1,5})?`)
	localAddress    = regexp.MustCompile(`^(https?)://(?:localhost|127\.0\.0\.1)(?::([0-9]{1,5}))?(/[^\s]*)?$`)
)

// replaceAddress puts the application's own address where the source names a
// placeholder or the author's own machine.
func (d *drafter) replaceAddress(item *setting) {
	upper := strings.ToUpper(item.key)
	before := item.value
	if publicKey.MatchString(upper) && !internalKey.MatchString(upper) && !strings.Contains(before, "@") {
		item.value = placeholderHost.ReplaceAllStringFunc(item.value, func(found string) string {
			if strings.Contains(found, "://") {
				return "https://" + HostnamePlaceholder
			}
			return HostnamePlaceholder
		})
		if match := localAddress.FindStringSubmatch(item.value); match != nil {
			port := 80
			if match[2] != "" {
				_, _ = fmt.Sscanf(match[2], "%d", &port)
			}
			if address := d.webPorts[port]; address != "" {
				item.value = "https://" + address + match[3]
			}
		}
	}
	if item.value != before {
		d.findings.add(codeAddressReplaced, part(item.service.name, "environment", item.key))
	}
	item.value = overTLS(item.value)
	if urlSetting.MatchString(upper) && bareAddress.MatchString(item.value) {
		item.value = "https://" + item.value
	}
}

// readParts checks what one container needs beside its settings.
func (d *drafter) readParts(service *composeService) {
	name := service.name
	image, moving, ok := publicImage(service.image)
	switch {
	case len(openVariables(service.image)) != 0: // asked for
	case !ok:
		if !service.built {
			d.findings.add(codeImageReference, part(name, "image"))
		}
	default:
		service.image = image
		if moving {
			d.findings.add(codeMovingTag, part(name, "image"))
		}
	}
	d.addImageStorage(service)
	d.readStart(service)
	d.readFiles(service)
	targets := map[string]bool{}
	service.mounts = slices.DeleteFunc(service.mounts, func(mount composeMount) bool {
		repeated := targets[mount.target]
		targets[mount.target] = true
		return repeated
	})
	for _, mount := range service.mounts {
		if systemMount(mount.target) {
			d.findings.add(codeSystemMount, part(name, "volumes", mount.target))
		}
	}
	if service.memoryMiB > 8192 || service.cpus > 4 {
		d.findings.add(codeLimits, part(name, "deploy"))
	}
	if service.memoryMiB != 0 {
		service.memoryMiB = min(max(service.memoryMiB, 64), 8192)
	}
	if service.cpus != 0 {
		service.cpus = min(max(service.cpus, 0.1), 4)
	}
	if service.memoryMiB == 0 {
		d.findings.add(codeMemoryUnknown, part(name))
	}
}

// addImageStorage keeps the folders the image itself declares: StackKits
// refuses a container whose document does not name them.
func (d *drafter) addImageStorage(service *composeService) {
	image, ok := backing(service.image)
	if !ok || image.storage == nil {
		return
	}
	_, tag, _ := strings.Cut(service.image[strings.LastIndex(service.image, "/")+1:], ":")
	for _, folder := range image.storage(tag) {
		if slices.ContainsFunc(service.mounts, func(mount composeMount) bool { return mount.target == folder }) {
			continue
		}
		// A volume above the declared folder would leave the data itself in a
		// volume nobody names.
		if index := slices.IndexFunc(service.mounts, func(mount composeMount) bool {
			return strings.HasPrefix(folder, mount.target+"/") || strings.HasPrefix(mount.target, folder+"/")
		}); index >= 0 {
			service.mounts[index].target = folder
		} else {
			service.mounts = append(service.mounts, composeMount{target: folder})
		}
		d.findings.add(codeImageStorage, part(service.name, "volumes", folder))
	}
}

// systemMount mirrors the folders the document contract refuses.
func systemMount(target string) bool {
	if !strings.HasPrefix(target, "/") || target == "/" || target == "/var" {
		return true
	}
	for _, root := range []string{"/run", "/var/run", "/proc", "/sys", "/dev", "/etc"} {
		if target == root || strings.HasPrefix(target, root+"/") {
			return true
		}
	}
	return false
}

func (d *drafter) checkSharedStorage(services []*composeService) {
	users, delivered := map[string][]string{}, map[string]bool{}
	for _, service := range services {
		for _, mount := range service.mounts {
			if mount.volume != "" && !slices.Contains(users[mount.volume], service.name) {
				users[mount.volume] = append(users[mount.volume], service.name)
				delivered[mount.volume] = mount.delivered
			}
		}
	}
	for _, volume := range sortedNames(users) {
		switch {
		case len(users[volume]) < 2:
		case delivered[volume]:
			// A folder of configuration files: each container gets the files.
			for _, service := range services {
				service.mounts = slices.DeleteFunc(service.mounts, func(mount composeMount) bool { return mount.volume == volume })
			}
		default:
			d.findings.add(codeSharedVolume, "volumes."+cleanPart(volume))
		}
	}
}

func (d *drafter) memory(services []*composeService) Memory {
	total := Memory{Basis: MemoryFromSource}
	for _, service := range services {
		if service.memoryMiB == 0 {
			total.Basis = MemoryFromDefault
			total.MiB += 512
			continue
		}
		total.MiB += service.memoryMiB
	}
	return total
}
