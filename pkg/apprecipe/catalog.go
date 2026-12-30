package apprecipe

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/appcatalog/generated"
)

// TableSchema names the generated table of application templates.
const TableSchema = "kombify.appcatalog.compose.v1"

// Table is pkg/appcatalog/generated/compose.json.
type Table struct {
	Schema string `json:"schema"`
	// Licenses maps an application to the SPDX license of its project.
	Licenses map[string]string     `json:"licenses"`
	Apps     map[string][]Template `json:"apps"`
}

var loadTable = sync.OnceValues(func() (*Table, error) {
	var table Table
	if err := json.Unmarshal(generated.Compose, &table); err != nil || table.Schema != TableSchema {
		return nil, errors.New("the generated application templates are unreadable")
	}
	return &table, nil
})

// ErrUnknownApp: the catalog has no template of the application.
var ErrUnknownApp = errors.New("the application catalog has no template of this application")

// Summary is one line of the recipe list.
type Summary struct {
	Key         string   `json:"key"`
	DisplayName string   `json:"display_name"`
	Category    string   `json:"category,omitempty"`
	Icon        string   `json:"icon,omitempty"`
	License     string   `json:"license"`
	Evidence    Evidence `json:"evidence"`
}

// List names every application the catalog can draft a recipe for.
func List() ([]Summary, error) {
	table, err := loadTable()
	if err != nil {
		return nil, err
	}
	list := make([]Summary, 0, len(table.Apps))
	for _, id := range sortedNames(table.Apps) {
		recipe := describe(id, id).recipe
		recipe.Evidence.State = EvidenceDraft
		list = append(list, recipe.Summary())
	}
	return list, nil
}

// Resolve finds the catalog key of an application by its key or name.
func Resolve(app string) (string, bool) {
	table, err := loadTable()
	if err != nil || strings.TrimSpace(app) == "" || len(app) > 120 {
		return "", false
	}
	key := slug(app)
	if table.Apps[key] != nil {
		return key, true
	}
	squashed := squashName(app)
	for _, id := range sortedNames(table.Apps) {
		if squashName(id) == squashed {
			return id, true
		}
	}
	if entry := appcatalog.Lookup(key); entry != nil && table.Apps[entry.ID] != nil {
		return entry.ID, true
	}
	for _, id := range sortedNames(table.Apps) {
		if entry, known := appcatalog.KnownFacts(id); known && squashName(entry.DisplayName) == squashed {
			return id, true
		}
	}
	return "", false
}

// FromCatalog drafts an application of the catalog. Several templates can
// describe one application, for example with and without a database: the one
// that fits best wins, on a tie the smaller one.
func FromCatalog(app string, options Options) (Draft, error) {
	table, err := loadTable()
	if err != nil {
		return Draft{}, err
	}
	key, ok := Resolve(app)
	if !ok {
		return Draft{}, ErrUnknownApp
	}
	var best *Draft
	var refused error
	for _, template := range table.Apps[key] {
		draft, err := FromTemplate(key, template, options)
		if err != nil {
			refused = err
			continue
		}
		if best == nil || better(draft, *best) {
			best = &draft
		}
	}
	if best == nil {
		return Draft{}, refused
	}
	return *best, nil
}

func better(a, b Draft) bool {
	if fitOrder[a.Fit] != fitOrder[b.Fit] {
		return fitOrder[a.Fit] < fitOrder[b.Fit]
	}
	if left, right := lost(a), lost(b); left != right {
		return left < right
	}
	if left, right := webImage(a), webImage(b); left != right && left != "" && right != "" {
		one, two := appcatalog.ParseImage(left), appcatalog.ParseImage(right)
		if order, ok := appcatalog.CompareVersions(one.Tag, two.Tag); ok && order != 0 && one.Repo == two.Repo && one.Tag != two.Tag {
			return order > 0
		}
	}
	return len(a.Recipe.Document) < len(b.Recipe.Document)
}

// webImage is the image people open, "" without a document.
func webImage(draft Draft) string {
	application, err := draft.Recipe.Application()
	if err != nil {
		return ""
	}
	if routed, ok := application.RoutedService(); ok {
		return routed.Image
	}
	return application.Image
}

// lost counts the parts a draft does not carry.
func lost(draft Draft) int {
	count := 0
	for _, finding := range draft.Findings {
		if finding.Effect != EffectNote {
			count++
		}
	}
	return count
}

// FromTemplate drafts one template of the application key.
func FromTemplate(key string, template Template, options Options) (Draft, error) {
	main := ""
	if len(template.Routes) != 0 {
		main = template.Routes[0].Service
	}
	variables, secrets := coolifyVariables(template.Compose, main)
	for name, value := range template.Variables {
		variables[name] = value
	}
	for name, value := range template.Secrets {
		secrets[secretName(name)] = value
	}
	known := describe(key, key)
	for _, source := range appcatalog.Sources() {
		if source.ID == template.Source {
			known.recipe.Sources = append(known.recipe.Sources, Source{ID: source.ID, License: source.License,
				URL: strings.TrimSuffix(source.Repository, "/") + "/blob/" + source.Commit + "/" + template.Path})
		}
	}
	return build(sourceInput{tree: template.Compose, variables: variables, files: template.Files, routes: template.Routes, secrets: secrets}, options, known)
}

// FromCompose drafts a Compose text a person or an agent hands in. Nothing in
// it is contacted or opened.
func FromCompose(raw []byte, options Options) (Draft, error) {
	tree, err := ParseCompose(raw)
	if err != nil {
		return Draft{}, err
	}
	key, id := composeKey(tree, options)
	// A key that is only the name of the first container says nothing.
	named := id != "" || options.Name != "" || text(tree["name"]) != ""
	main, guessed := coolifyMain(tree, key, named)
	if !named && main != "" {
		key = slug(main)
	}
	variables, secrets := coolifyVariables(tree, main)
	known := describe(key, id)
	known.recipe.Sources = []Source{{ID: SourceCompose}}
	return build(sourceInput{tree: tree, variables: variables, secrets: secrets, routes: coolifyRoutes(tree, main), mainGuessed: guessed}, options, known)
}

// coolifyMain is the service a Coolify text gives the main address: the only
// one with an address, else the one named like the application, else a guess.
func coolifyMain(tree map[string]any, key string, named bool) (main string, guessed bool) {
	services, _ := tree["services"].(map[string]any)
	var subjects []string
	for _, name := range sortedNames(scanVariables(tree)) {
		if match := coolifyAddress.FindStringSubmatch(name); match != nil {
			if service := coolifyService(services, match[1]); service != "" && !slices.Contains(subjects, service) {
				subjects = append(subjects, service)
			}
		}
	}
	if len(subjects) == 0 {
		return "", false
	}
	slices.Sort(subjects)
	if at := slices.IndexFunc(subjects, func(service string) bool { return squashName(service) == squashName(key) }); named && at >= 0 {
		return subjects[at], false
	}
	for _, usual := range []string{"web", "app", "frontend", "ui"} {
		if slices.Contains(subjects, usual) {
			return usual, len(subjects) > 1
		}
	}
	return subjects[0], len(subjects) > 1
}

// composeKey names the application of a Compose text: the catalog application
// one of its images belongs to, else its project or first container name.
func composeKey(tree map[string]any, options Options) (key, catalogID string) {
	services, _ := tree["services"].(map[string]any)
	names := sortedNames(services)
	if options.WebService != "" && services[options.WebService] != nil {
		names = []string{options.WebService}
	}
	for _, name := range names {
		fields, _ := services[name].(map[string]any)
		image := text(fields["image"])
		if _, serves := backing(image); serves || image == "" {
			continue
		}
		if entry := appcatalog.Match(appcatalog.Subject{Image: image}); entry != nil && !entry.Infra {
			return slug(entry.ID), entry.ID
		}
	}
	if options.Name != "" {
		return slug(options.Name), ""
	}
	if name := text(tree["name"]); name != "" {
		return slug(name), ""
	}
	for _, name := range names {
		fields, _ := services[name].(map[string]any)
		if _, serves := backing(text(fields["image"])); !serves {
			return slug(name), ""
		}
	}
	return "application", ""
}

// describe collects what the application catalog says about an application.
func describe(key, id string) about {
	recipe := Recipe{Key: key, DisplayName: titleOf(key), Sources: []Source{}, Questions: []Question{}, SecretValues: []SecretValue{}, Secrets: []Secret{},
		Project: Project{License: LicenseUnknown}}
	known := about{key: key}
	entry, found := appcatalog.KnownFacts(id)
	if found {
		known.id = id
		known.webPorts, known.tls = entry.WebPorts(), entry.WebScheme() == "https"
		if entry.DisplayName != "" {
			recipe.DisplayName = entry.DisplayName
		}
		recipe.Category = entry.Category
		recipe.Project.Homepage = publicLink(entry.HomepageURL)
		recipe.Project.SourceRepo = publicLink(entry.SourceRepo)
		if table, err := loadTable(); err == nil && table.Licenses[id] != "" {
			recipe.Project.License = table.Licenses[id]
		}
		if entry.Vendor != nil && spdxPattern.MatchString(entry.Vendor.License) {
			recipe.Project.License = entry.Vendor.License
		}
	}
	recipe.Profile = profileOf(recipe, entry)
	known.recipe = recipe
	return known
}

func titleOf(key string) string {
	words := strings.Split(key, "-")
	for index, word := range words {
		if word != "" {
			words[index] = strings.ToUpper(word[:1]) + word[1:]
		}
	}
	return strings.Join(words, " ")
}

// publicLink keeps a link only when it is a public https address.
func publicLink(link string) string {
	if link == "" {
		return ""
	}
	if _, err := appcatalog.ValidatePublicHTTPSURL(link); err != nil {
		return ""
	}
	return link
}

// profileOf fills the profile with links the catalog already holds. It writes
// no summary: the catalog has none, and none is made up.
func profileOf(recipe Recipe, entry appcatalog.Facts) Profile {
	profile := Profile{DisplayName: recipe.DisplayName, Links: []ProfileLink{}}
	add := func(kind, platform, label, link string) {
		if link = publicLink(link); link == "" || len(profile.Links) == 16 {
			return
		}
		for _, present := range profile.Links {
			if present.URL == link && present.Kind == kind && present.Platform == platform {
				return
			}
		}
		profile.Links = append(profile.Links, ProfileLink{Kind: kind, Platform: platform, Label: label, URL: link})
	}
	if entry.Entry != nil {
		profile.Icon = entry.IconSlug
		switch {
		case entry.GuideURL != "":
			add("guide", "", "Guide", entry.GuideURL)
		case entry.DocsURL != "":
			add("guide", "", "Documentation", entry.DocsURL)
		default:
			add("guide", "", "Website", entry.HomepageURL)
		}
		for _, client := range entry.Clients {
			add("client", client.Platform, clientLabels[client.Platform], client.URL)
		}
		if entry.Vendor != nil {
			for _, support := range entry.Vendor.Support {
				add("support", "", "Support", support.URL)
			}
		}
	}
	add("source", "", "Source code", recipe.Project.SourceRepo)
	return profile
}

var clientLabels = map[string]string{"web": "Web", "ios": "iPhone and iPad", "android": "Android", "windows": "Windows", "macos": "Mac", "linux": "Linux"}
