package apprecipe

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	contract "github.com/kombifyio/stackkits/contracts/ownapplication"

	"github.com/kombifyio/homelab/pkg/appcatalog"
)

// A proven recipe is what a homelab keeps of an application that was created
// on one of its servers and answered there. StackKits calls a creation
// "created" only after the containers were ready and the web page answered.
//
// The document of that creation is the person's: it names their address and
// their settings. A recipe keeps the shape of the application and drops the
// person. A setting keeps its value only when the public template of the
// application says exactly the same or when it names the application itself;
// every other one is kept by its name, as a question.

// SourceCreation marks a recipe read from a creation on the tenant's server.
const SourceCreation = "creation"

// ErrNotKept: this creation gives no recipe that is both complete and free of
// the person's own data.
var ErrNotKept = errors.New("no recipe is kept of this creation")

// ownKeyPrefix opens the key of an application the catalog does not know, so
// none can take the place of a catalog application.
const ownKeyPrefix = "own-"

// Prove makes the recipe of a creation that succeeded.
func Prove(document []byte, stackKitsVersion string, at time.Time) (Recipe, error) {
	application, err := contract.Parse(document)
	if err != nil {
		return Recipe{}, err
	}
	containers, ok := containersOf(application)
	// Targets of the home network are the person's own.
	if !ok || len(application.EgressAllowlist) != 0 {
		return Recipe{}, ErrNotKept
	}
	routes := application.RouteList()
	web := slices.IndexFunc(containers, func(c contract.Service) bool { return c.Name == routes[0].Service })
	if web < 0 {
		return Recipe{}, ErrNotKept
	}
	key, id := provenKey(containers[web].Image)
	known := describe(key, id)
	recipe := known.recipe
	recipe.Sources = []Source{{ID: SourceCreation}}
	if id == "" {
		repo := appcatalog.ParseImage(containers[web].Image).Repo
		recipe.DisplayName = titleOf(slug(repo[strings.LastIndex(repo, "/")+1:]))
		recipe.Profile.DisplayName = recipe.DisplayName
	}
	public := publicForm(id, application, containers, routes)
	names := containerNames(containers, public)
	form := documentBuilder{name: (&drafter{about: known}).name(), outbound: application.OutboundEnabled()}
	person := neutralNames{containers: names, addresses: map[string]string{}}
	questions := provenQuestions{public: public, single: len(containers) == 1}
	var secrets map[string]string
	if public != nil {
		recipe.Sources = append(recipe.Sources, public.recipe.Sources...)
		secrets, form.values = public.secrets, public.recipe.SecretValues
	} else if secrets, form.values, ok = plainSecrets(application, names); !ok {
		return Recipe{}, ErrNotKept
	}
	services := map[string]*composeService{}
	for _, container := range containers {
		service := serviceOf(container, names)
		services[container.Name] = service
		form.services = append(form.services, service)
	}
	for index, route := range routes {
		at := webRoute{service: services[route.Service], port: route.Port}
		if index != 0 {
			given := &drafter{routes: form.routes, about: known}
			if at.suffix = public.suffix(at, given.suffixTaken); at.suffix == "" {
				at.suffix = given.addressSuffix(Route{Service: at.service.name}, at.port)
			}
		}
		person.addresses[route.Hostname] = HostnameMarker(at.suffix)
		form.routes = append(form.routes, at)
	}
	for _, container := range containers {
		service := services[container.Name]
		// Start commands and files can hold anything: only those the public
		// template states word for word are kept, and beside it no other folder.
		if !public.states(service, person) {
			return Recipe{}, ErrNotKept
		}
		for _, name := range sortedNames(container.Environment) {
			value, kept := person.setting(name, container.Environment[name])
			if value, kept = questions.settle(service.name, name, value, kept); kept {
				form.settings = append(form.settings, &setting{service: service, key: name, value: value})
			}
		}
		for _, name := range sortedNames(container.SecretRefs) {
			form.settings = append(form.settings, &setting{service: service, key: name, value: secrets[service.name+"."+name]})
		}
	}
	if form.values != nil {
		recipe.SecretValues = form.values
	}
	if recipe.Document, recipe.Secrets, err = form.build(); err != nil {
		return Recipe{}, err
	}
	if form.outbound {
		questions.list = append(questions.list, outboundQuestion(true, reasonProvenOnline, nil, "It ran with Internet access here."))
	}
	if slices.ContainsFunc(routes, func(route contract.Route) bool { return !route.Protected() || route.SignInExceptions != nil }) {
		questions.list = append(questions.list, Question{ID: "sign_in", Kind: QuestionChoice, Default: "true", Options: []string{"false", "true"},
			Text: "The application ran with an address or a path without the homelab's sign-in. The document puts the sign-in back in front of everything; opening it again is a decision of the person."})
	}
	recipe.Questions = questions.list
	if recipe.Questions == nil {
		recipe.Questions = []Question{}
	}
	recipe.APIVersion = APIVersion
	recipe.MinimumMemory = (&drafter{}).memory(form.services)
	recipe.Evidence = Evidence{State: EvidenceProven, StackKitsVersion: stackKitsVersion, Date: at.UTC().Format(time.DateOnly)}
	if person.named(string(recipe.Document)) {
		return Recipe{}, ErrNotKept
	}
	return recipe, recipe.Validate()
}

// serviceOf takes a container of a document apart again, under the given names.
func serviceOf(container contract.Service, names map[string]string) *composeService {
	service := &composeService{name: names[container.Name], image: container.Image, memoryMiB: container.Resources.MemoryMiB, cpus: container.Resources.CPUs,
		entrypoint: slices.Clone(container.Entrypoint), command: slices.Clone(container.Command)}
	for _, other := range container.DependsOn {
		service.dependsOn = append(service.dependsOn, names[other])
	}
	for _, volume := range container.VolumeList() {
		service.mounts = append(service.mounts, composeMount{target: volume.MountPath})
	}
	for _, file := range container.ConfigFiles {
		service.files = append(service.files, composeFile{target: file.Path, content: file.Content})
	}
	return service
}

// containersOf lists the containers of a document, the only one of v1 and v2
// under the name v5 gives it. A document form this package does not know in
// full gives none: no part is dropped unseen.
func containersOf(application contract.Application) ([]contract.Service, bool) {
	switch application.APIVersion {
	case contract.APIVersion, contract.APIVersionV2:
		return []contract.Service{{Name: singleService, Image: application.Image, HTTPPort: application.HTTPPort, Environment: application.Environment,
			SecretRefs: application.SecretRefs, Volume: application.Volume, Resources: application.Resources}}, !application.IsLocalBuild()
	case contract.APIVersionV3, contract.APIVersionV5:
		return application.Services, true
	}
	return nil, false
}

// scopeOf names the container of a secret or question. One of a v1 or v2
// document names none.
func scopeOf(service string) string {
	if service == "" {
		return singleService
	}
	return service
}

// neutralNames replaces what a person or an agent named: the addresses of the
// application by their placeholders, its containers by the recipe's names.
type neutralNames struct {
	containers map[string]string
	addresses  map[string]string
}

func (n neutralNames) text(value string) string {
	for _, hostname := range sortedNames(n.addresses) {
		value = strings.ReplaceAll(value, hostname, n.addresses[hostname])
	}
	return hostNames(n.containers).inText(value)
}

// ownReference is a value that names nothing but a host.
var ownReference = regexp.MustCompile(`^([a-z][a-z0-9+]{0,15}://)?([A-Za-z0-9.-]+)(:[0-9]{1,5})?(/?)$`)

// setting neutralises one setting. own reports that the value names an address
// of the application or one of its containers and nothing else.
func (n neutralNames) setting(name, value string) (neutral string, own bool) {
	if match := ownReference.FindStringSubmatch(value); match != nil {
		if address := n.addresses[match[2]]; address != "" {
			return match[1] + address + match[3] + match[4], true
		}
		if container := n.containers[match[2]]; container != "" && (match[1] != "" || match[3] != "" || strings.Contains(strings.ToUpper(name), "HOST")) {
			return match[1] + container + match[3] + match[4], true
		}
	}
	return n.text(value), false
}

// named reports a text that still holds the person's address or domain.
func (n neutralNames) named(text string) bool {
	for hostname := range n.addresses {
		_, domain, _ := strings.Cut(hostname, ".")
		if strings.Contains(text, hostname) || strings.Contains(domain, ".") && strings.Contains(text, domain) {
			return true
		}
	}
	return false
}

// plainSecrets reads the secrets of an application no template describes: only
// variables that are a made value and nothing else, under names of their own.
// The text around a value, and what a value is called, can be the person's.
func plainSecrets(application contract.Application, names map[string]string) (map[string]string, []SecretValue, bool) {
	templates, renamed := map[string]string{}, map[string]string{}
	for _, service := range application.Services {
		for _, key := range sortedNames(service.SecretRefs) {
			made := slices.IndexFunc(application.GeneratedSecrets, func(secret contract.GeneratedSecret) bool {
				return service.SecretValues[key] == generatedText(SecretMarker(secret.Name))
			})
			if made < 0 {
				return nil, nil, false
			}
			name := application.GeneratedSecrets[made].Name
			if renamed[name] == "" {
				renamed[name] = secretName(names[service.Name] + "-" + key)
			}
			templates[names[service.Name]+"."+key] = SecretMarker(renamed[name])
		}
	}
	var values []SecretValue
	for _, secret := range application.GeneratedSecrets {
		if renamed[secret.Name] == "" {
			return nil, nil, false
		}
		values = append(values, SecretValue{Name: renamed[secret.Name], Kind: SecretGenerated, Format: secret.Format, Length: secret.Length, SignIn: secret.SignIn})
	}
	return templates, values, len(application.SecretSlots()) == len(templates)
}

// provenKey names the application by its image: the one catalog application
// whose templates run exactly this image, else the image itself.
func provenKey(image string) (key, id string) {
	if table, err := loadTable(); err == nil {
		var running []string
		for _, app := range sortedNames(table.Apps) {
			if slices.ContainsFunc(table.Apps[app], func(template Template) bool { return template.runs(image) }) {
				running = append(running, app)
			}
		}
		if entry := appcatalog.Match(appcatalog.Subject{Image: image}); entry != nil && slices.Contains(running, entry.ID) {
			return entry.ID, entry.ID
		}
		if len(running) == 1 {
			return running[0], running[0]
		}
	}
	return ownKeyPrefix + slug(strings.TrimPrefix(appcatalog.ParseImage(image).Repo, "library/")), ""
}

func (t Template) runs(image string) bool {
	services, _ := t.Compose["services"].(map[string]any)
	for _, service := range services {
		fields, _ := service.(map[string]any)
		if sameImage(text(fields["image"]), image) {
			return true
		}
	}
	return false
}

// sameImage compares registry and repository. A template can leave the tag to
// a variable.
func sameImage(a, b string) bool {
	if variable := strings.Index(a, "$"); variable >= 0 {
		a = strings.TrimSuffix(a[:variable], ":")
	}
	one, two := appcatalog.ParseImage(a), appcatalog.ParseImage(b)
	return one.Repo != "" && one.Registry == two.Registry && one.Repo == two.Repo
}

// publicRecipe is the public template a creation follows.
type publicRecipe struct {
	recipe Recipe
	// names maps the containers of the creation to those of the template.
	names map[string]string
	// values and secrets are the template's settings by "<container>.<name>".
	values   map[string]string
	secrets  map[string]string
	services map[string]*composeService
	routes   []webRoute
}

// publicForm finds the template of the catalog application with the same
// images and the same secrets as the created one, of several the one that
// shares most with it; nil without one.
func publicForm(id string, application contract.Application, containers []contract.Service, routes []contract.Route) *publicRecipe {
	table, err := loadTable()
	if err != nil || id == "" {
		return nil
	}
	outbound := application.OutboundEnabled()
	var best *publicRecipe
	shared := -1
	for _, template := range table.Apps[id] {
		draft, err := FromTemplate(id, template, Options{OutboundInternet: &outbound})
		if err != nil || len(draft.Recipe.Document) == 0 {
			continue
		}
		form := &publicRecipe{recipe: draft.Recipe, names: map[string]string{}, values: map[string]string{}, secrets: map[string]string{}, services: map[string]*composeService{}}
		theirs := form.read()
		if !form.match(containers, theirs) || !form.sameSecrets(application, containers) {
			continue
		}
		person := neutralNames{containers: form.names, addresses: map[string]string{routes[0].Hostname: HostnamePlaceholder}}
		common := 0
		for _, container := range containers {
			if form.states(serviceOf(container, form.names), person) {
				common += 100
			}
			for name, value := range container.Environment {
				if published, known := form.values[form.names[container.Name]+"."+name]; known {
					common++
					if neutral, _ := person.setting(name, value); neutral == published {
						common++
					}
				}
			}
		}
		if common > shared {
			best, shared = form, common
		}
	}
	return best
}

// read takes the template's document apart.
func (p *publicRecipe) read() []contract.Service {
	document, containers := p.recipe.parts()
	names := map[string]string{}
	for _, container := range containers {
		names[container.Name] = container.Name
	}
	for _, container := range containers {
		p.services[container.Name] = serviceOf(container, names)
		for name, value := range container.Environment {
			p.values[container.Name+"."+name] = value
		}
	}
	for _, secret := range p.recipe.Secrets {
		p.secrets[scopeOf(secret.Service)+"."+secret.Key] = secret.Template
	}
	p.routes = routesOf(document, p.services)
	return containers
}

// match pairs the containers by image, those of the same name first.
func (p *publicRecipe) match(containers, theirs []contract.Service) bool {
	used := map[string]bool{}
	for _, byName := range []bool{true, false} {
		for _, container := range containers {
			for _, other := range theirs {
				if p.names[container.Name] == "" && !used[other.Name] && (!byName || other.Name == container.Name) && sameImage(other.Image, container.Image) {
					used[other.Name], p.names[container.Name] = true, other.Name
				}
			}
		}
	}
	return len(p.names) == len(theirs) && len(containers) == len(theirs)
}

// sameSecrets reports that the creation takes the template's secrets, each
// made and used in the same way.
func (p *publicRecipe) sameSecrets(application contract.Application, containers []contract.Service) bool {
	declared, theirs, seen := map[string]contract.GeneratedSecret{}, map[string]string{}, 0
	for _, secret := range application.GeneratedSecrets {
		declared[secret.Name] = secret
	}
	values := map[string]SecretValue{}
	for _, value := range p.recipe.SecretValues {
		values[value.Name] = value
	}
	for _, container := range containers {
		for key := range container.SecretRefs {
			seen++
			template := p.secrets[p.names[container.Name]+"."+key]
			text := hostNames(p.names).inText(container.SecretValues[key])
			ours, published := generatedUse.FindAllStringSubmatch(text, -1), secretUsePattern.FindAllStringSubmatch(template, -1)
			if len(published) == 0 || len(ours) != len(published) || generatedUse.ReplaceAllString(text, "?") != secretUsePattern.ReplaceAllString(template, "?") {
				return false
			}
			for index, use := range published {
				value, made := values[use[1]], declared[ours[index][1]]
				if known, again := theirs[made.Name]; again && known != value.Name || made.Format != value.Format || made.Length != value.Length {
					return false
				}
				theirs[made.Name] = value.Name
			}
		}
	}
	return seen == len(p.secrets) && seen == len(application.SecretSlots()) && len(theirs) == len(declared)
}

var generatedUse = regexp.MustCompile(`\{\{generated:([a-z][a-z0-9-]*)\}\}`)

// suffix is what the template calls the further address of a container.
func (p *publicRecipe) suffix(route webRoute, taken func(string) bool) string {
	if p == nil {
		return ""
	}
	for _, other := range p.routes {
		if other.service.name == route.service.name && other.port == route.port && !taken(other.suffix) {
			return other.suffix
		}
	}
	return ""
}

// states reports that the start command, the files and the folders of a
// container are the template's, and puts its text in their place.
func (p *publicRecipe) states(service *composeService, person neutralNames) bool {
	var published *composeService
	if p != nil {
		published = p.services[service.name]
	}
	if published == nil {
		return len(service.entrypoint)+len(service.command)+len(service.files) == 0
	}
	for _, pair := range [][2][]string{{service.entrypoint, published.entrypoint}, {service.command, published.command}} {
		if !slices.EqualFunc(pair[0], pair[1], func(ours, theirs string) bool { return person.text(ours) == theirs }) {
			return false
		}
	}
	for _, file := range service.files {
		if !slices.ContainsFunc(published.files, func(other composeFile) bool {
			return other.target == file.target && person.text(file.content) == other.content
		}) {
			return false
		}
	}
	if len(service.files) != len(published.files) || slices.ContainsFunc(service.mounts, func(mount composeMount) bool {
		return !slices.ContainsFunc(published.mounts, func(other composeMount) bool { return other.target == mount.target })
	}) {
		return false
	}
	service.entrypoint, service.command, service.files = published.entrypoint, published.command, published.files
	return true
}

// parts reads the containers of a recipe with their placeholders, unlike
// Application, which puts example addresses in.
func (r Recipe) parts() (contract.Application, []contract.Service) {
	var document contract.Application
	if json.Unmarshal(r.Document, &document) != nil {
		return document, nil
	}
	containers, _ := containersOf(document)
	return document, containers
}

// routesOf reads the web addresses of a recipe document, the main one first.
func routesOf(document contract.Application, services map[string]*composeService) []webRoute {
	var routes []webRoute
	for _, route := range document.RouteList() {
		suffix := strings.TrimPrefix(route.Label(), "own-"+document.Name)
		routes = append(routes, webRoute{service: services[route.Service], port: route.Port, suffix: strings.TrimPrefix(suffix, "-")})
	}
	return routes
}

// containerNames gives every container the name of the template, else the one
// of its image: the names of a creation are the person's.
func containerNames(containers []contract.Service, public *publicRecipe) map[string]string {
	if public != nil {
		return public.names
	}
	if len(containers) == 1 {
		return map[string]string{containers[0].Name: singleService}
	}
	names, used := map[string]string{}, map[string]bool{}
	for _, container := range containers {
		repo := appcatalog.ParseImage(container.Image).Repo
		name := slug(repo[strings.LastIndex(repo, "/")+1:])
		if !contract.ValidServiceName(name) {
			name = "app"
		}
		for candidate, next := name, 'b'; ; next++ {
			if !used[candidate] {
				name = candidate
				break
			}
			candidate = name[:min(len(name), 38)] + "-" + string(next)
		}
		used[name], names[container.Name] = true, name
	}
	return names
}

// provenQuestions decides which settings of a creation a recipe keeps.
type provenQuestions struct {
	public *publicRecipe
	// single: the application has one container, which no question names.
	single bool
	list   []Question
}

// settle returns the value to keep, or asks for the setting by its name.
func (q *provenQuestions) settle(service, name, value string, own bool) (string, bool) {
	question := Question{ID: service + "." + name, Kind: QuestionSetting, Service: service, Key: name}
	if q.single {
		question.ID, question.Service = name, ""
	}
	if q.public != nil {
		published, known := q.public.values[service+"."+name]
		switch {
		case known && published == value, own:
			return value, true
		case known:
			question.Default = published
			question.Text = "This homelab ran the application with another value, which is not kept. Without an answer the usual one applies."
			q.list = append(q.list, question)
			return published, true
		}
		question.Text = "This homelab ran the application with this additional setting. Its value is not kept; without an answer it is left out."
		q.list = append(q.list, question)
		return "", false
	}
	if own {
		return value, true
	}
	question.Required = true
	question.Text = "The application ran with this setting. Its value is not kept."
	q.list = append(q.list, question)
	return "", false
}

// FromProven drafts the application again from a recipe this homelab proved,
// with the answers to its questions.
func FromProven(recipe Recipe, options Options) (Draft, error) {
	if err := recipe.Validate(); err != nil {
		return Draft{}, err
	}
	document, containers := recipe.parts()
	if len(containers) == 0 {
		return Draft{}, ErrNotKept
	}
	outbound := document.OutboundEnabled()
	if options.OutboundInternet != nil {
		outbound = outbound && *options.OutboundInternet
	}
	if options.WebService != "" || options.WebPort != 0 || len(options.Secrets) != 0 || options.OutboundInternet != nil && *options.OutboundInternet != outbound {
		return Draft{}, composeErrorf("this recipe is the one proven in this homelab and takes no other web page, secrets or Internet access; ask for a draft that ignores it")
	}
	if options.Name != "" && !contract.ValidName(options.Name) {
		return Draft{}, composeErrorf("name must be 1..40 lowercase DNS characters")
	}
	if err := recipe.checkAnswers(options.Variables); err != nil {
		return Draft{}, err
	}
	draft := Draft{Recipe: recipe, Fit: FitFits, Findings: []Finding{}}
	if slices.ContainsFunc(recipe.Questions, func(q Question) bool {
		_, answered := options.Variables[q.ID]
		return q.Required && !answered
	}) {
		draft.Fit, draft.Recipe.Document, draft.Recipe.Secrets = FitNeedsAnswers, nil, []Secret{}
		return draft, nil
	}
	names, services := map[string]string{}, map[string]*composeService{}
	for _, container := range containers {
		names[container.Name] = container.Name
	}
	form := documentBuilder{name: (&drafter{about: about{key: recipe.Key}, options: options}).name(), values: recipe.SecretValues, outbound: outbound}
	for _, container := range containers {
		service := serviceOf(container, names)
		services[container.Name] = service
		values := recipe.settingsOf(container, options.Variables)
		for _, name := range sortedNames(values) {
			form.settings = append(form.settings, &setting{service: service, key: name, value: values[name]})
		}
		form.services = append(form.services, service)
	}
	form.routes = routesOf(document, services)
	// What a further address means stays true the second time.
	var found findings
	for _, route := range form.routes[min(1, len(form.routes)):] {
		found.add(codeFurtherAddress, part(route.service.name, "address"))
		draft.Findings, draft.Fit = found.sorted(), FitWithChanges
	}
	var err error
	if draft.Recipe.Document, draft.Recipe.Secrets, err = form.build(); err != nil {
		return Draft{}, err
	}
	return draft, draft.Recipe.Validate()
}

// checkAnswers admits answers to the recipe's own settings only.
func (r Recipe) checkAnswers(answers map[string]string) error {
	for id, value := range answers {
		at := slices.IndexFunc(r.Questions, func(q Question) bool { return q.ID == id && q.Kind == QuestionSetting })
		switch {
		case at < 0:
			return composeErrorf("%s is no open setting of this recipe", cleanPart(id))
		case len(value) > 2048 || !answerPattern.MatchString(value) || strings.Contains(strings.ReplaceAll(value, HostnamePlaceholder, ""), markerPrefix):
			return composeErrorf("variables are plain settings of one line")
		case credential(r.Questions[at].Key, value):
			return composeErrorf("%s is a credential: it never goes into a draft; the person enters it as a secret", cleanPart(id))
		}
	}
	return nil
}

// settingsOf collects what one container is set to: the recipe's settings,
// its secrets and the answers.
func (r Recipe) settingsOf(container contract.Service, answers map[string]string) map[string]string {
	values := map[string]string{}
	for name, value := range container.Environment {
		values[name] = value
	}
	for _, secret := range r.Secrets {
		if scopeOf(secret.Service) == container.Name {
			values[secret.Key] = secret.Template
		}
	}
	for _, question := range r.Questions {
		if value, answered := answers[question.ID]; answered && scopeOf(question.Service) == container.Name {
			values[question.Key] = value
		}
	}
	return values
}

// FindProven returns the proven recipe a person means by a key or a name.
func FindProven(recipes []Recipe, app string) (Recipe, bool) {
	key, _ := Resolve(app)
	for _, recipe := range recipes {
		if recipe.Key == key || recipe.Key == app {
			return recipe, true
		}
	}
	if key != "" {
		return Recipe{}, false
	}
	for _, recipe := range recipes {
		if name := squashName(app); name != "" && name == squashName(recipe.DisplayName) {
			return recipe, true
		}
	}
	return Recipe{}, false
}

// Summary is the recipe's line in the list.
func (r Recipe) Summary() Summary {
	return Summary{Key: r.Key, DisplayName: r.DisplayName, Category: r.Category, Icon: r.Profile.Icon, License: r.Project.License, Evidence: r.Evidence}
}
