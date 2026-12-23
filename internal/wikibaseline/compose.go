package wikibaseline

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const ComposedSchema = "kombify.wiki.baseline-composed.v1"

type Config struct {
	KitID    string
	UseCases map[string]string
	Vars     map[string]string
	// Substrate selects hypervisor guidance for a substrate node ("proxmox").
	// It is independent of KitID: a substrate node is not a kit target.
	Substrate string
}

type PackRef struct {
	PackID  string `json:"packId"`
	Version string `json:"version"`
}

type Page struct {
	Slug         string `json:"slug"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Summary      string `json:"summary"`
	BodyMarkdown string `json:"bodyMarkdown"`
	ContentSHA   string `json:"contentSha256"`
	PackID       string `json:"packId"`
}

type Bundle struct {
	SchemaVersion string    `json:"schemaVersion"`
	Packs         []PackRef `json:"packs"`
	Pages         []Page    `json:"pages"`
	ContentSHA    string    `json:"contentSha256"`
}

var (
	ErrCatalogUnavailable = errors.New("wiki baseline: catalog unavailable")

	placeholder = regexp.MustCompile(`\{\{([a-z][a-z0-9_]*)\}\}`)
	labelValue  = regexp.MustCompile(`^[\p{L}\p{M}\p{N} ._-]+$`)
	httpValue   = regexp.MustCompile(`^https?://[a-zA-Z0-9.\[\]:-]+(/[a-zA-Z0-9._~/+-]*)?$`)
)

func Compose(config Config) (Bundle, error) {
	catalog, err := embeddedCatalog()
	if err != nil {
		return Bundle{}, fmt.Errorf("wiki baseline catalog: %w", err)
	}
	if catalog == nil {
		return Bundle{}, ErrCatalogUnavailable
	}
	return catalog.compose(config)
}

func (catalog *catalog) compose(config Config) (Bundle, error) {
	kitName, known := catalog.policy.Kits[config.KitID]
	if config.KitID != "" && !known {
		return Bundle{}, fmt.Errorf("wiki baseline: unknown kit")
	}
	if _, known := catalog.policy.Substrates[config.Substrate]; config.Substrate != "" && !known {
		return Bundle{}, fmt.Errorf("wiki baseline: unknown substrate")
	}
	useCases := make(map[string]string, len(config.UseCases))
	for _, useCase := range slices.Sorted(maps.Keys(config.UseCases)) {
		choices, known := catalog.policy.Selections[useCase]
		if !known {
			return Bundle{}, fmt.Errorf("wiki baseline: unknown use case")
		}
		selection := config.UseCases[useCase]
		if selection != "" && !slices.Contains(choices, selection) {
			return Bundle{}, fmt.Errorf("wiki baseline: invalid selection for %s", useCase)
		}
		if selection == "" && len(choices) > 0 {
			selection = choices[0]
		}
		useCases[useCase] = selection
	}
	vars := map[string]string{"kit_id": config.KitID, "kit_name": kitName}
	for _, name := range slices.Sorted(maps.Keys(config.Vars)) {
		if !slices.Contains(catalog.variables, name) {
			return Bundle{}, fmt.Errorf("wiki baseline: unknown config variable")
		}
		value := strings.TrimSpace(config.Vars[name])
		if derived, exists := vars[name]; exists && derived != value {
			return Bundle{}, fmt.Errorf("wiki baseline: %s does not match the selected kit", name)
		}
		if value != "" && !catalog.safeValue(name, value) {
			return Bundle{}, fmt.Errorf("wiki baseline: unsafe value for %s", name)
		}
		vars[name] = value
	}

	bundle := Bundle{SchemaVersion: ComposedSchema}
	pageSlugs := map[string]bool{}
	for _, pack := range catalog.packs {
		if !pack.matches(config.KitID, config.Substrate, useCases) {
			continue
		}
		bundle.Packs = append(bundle.Packs, PackRef{PackID: pack.PackID, Version: pack.Version})
		for _, template := range pack.Pages {
			if pageSlugs[template.Slug] {
				return Bundle{}, fmt.Errorf("wiki baseline: duplicate composed slug %s", template.Slug)
			}
			page, err := catalog.render(template, pack.PackID, vars)
			if err != nil {
				return Bundle{}, err
			}
			pageSlugs[page.Slug] = true
			bundle.Pages = append(bundle.Pages, page)
		}
	}
	slices.SortFunc(bundle.Pages, func(left, right Page) int { return strings.Compare(left.Slug, right.Slug) })
	parts := []string{ComposedSchema}
	for _, pack := range bundle.Packs {
		parts = append(parts, "pack", pack.PackID, pack.Version)
	}
	for _, page := range bundle.Pages {
		parts = append(parts, "page", page.Slug, page.PackID, page.ContentSHA)
	}
	bundle.ContentSHA = digest(parts...)
	return bundle, nil
}

func (pack pack) matches(kitID, substrate string, useCases map[string]string) bool {
	switch pack.Layer {
	case "core":
		return true
	case "kit":
		return pack.TargetID == kitID
	case "substrate":
		return pack.TargetID == substrate
	case "use-case":
		selection, active := useCases[pack.TargetID]
		return active && (len(pack.Alternatives) == 0 || slices.Contains(pack.Alternatives, selection))
	default:
		return false
	}
}

func (catalog *catalog) render(template pageTemplate, packID string, vars map[string]string) (Page, error) {
	for _, name := range template.RequiredVars {
		if vars[name] == "" {
			return Page{}, fmt.Errorf("wiki baseline: page %s requires %s", template.Slug, name)
		}
	}
	replace := func(text string) string {
		return placeholder.ReplaceAllStringFunc(text, func(token string) string {
			return vars[token[2:len(token)-2]]
		})
	}
	page := Page{
		Slug: template.Slug, Kind: template.Kind, PackID: packID,
		Title: strings.TrimSpace(replace(template.Title)), Summary: strings.TrimSpace(replace(template.Summary)),
		BodyMarkdown: renderBody(*template.BodyMarkdown, template.OptionalVars, vars, replace),
	}
	for _, value := range []string{page.Title, page.Summary, page.BodyMarkdown} {
		if strings.TrimSpace(value) == "" || !catalog.safeText(value) || hasDelimiters(value) {
			return Page{}, fmt.Errorf("wiki baseline: page %s rendered empty or unsafe content", template.Slug)
		}
	}
	page.ContentSHA = digest(page.Slug, page.Kind, page.Title, page.Summary, page.BodyMarkdown)
	return page, nil
}

func renderBody(body string, optionalVars []string, vars map[string]string, replace func(string) string) string {
	body = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(body)
	paragraphs := strings.Split(body, "\n\n")
	paragraphs = slices.DeleteFunc(paragraphs, func(paragraph string) bool {
		return slices.ContainsFunc(optionalVars, func(name string) bool {
			return vars[name] == "" && strings.Contains(paragraph, "{{"+name+"}}")
		})
	})
	return strings.TrimRight(replace(strings.Join(paragraphs, "\n\n")), "\n") + "\n"
}

func (catalog *catalog) safeValue(name, value string) bool {
	if len(value) > 512 || !catalog.safeText(value) {
		return false
	}
	if name == "service_url" {
		parsed, err := url.Parse(value)
		return httpValue.MatchString(value) && err == nil && parsed.Hostname() != ""
	}
	return labelValue.MatchString(value)
}

func ValidVariable(name, value string) bool {
	catalog, err := embeddedCatalog()
	return err == nil && catalog != nil && slices.Contains(catalog.variables, name) && catalog.safeValue(name, value)
}

func digest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}
