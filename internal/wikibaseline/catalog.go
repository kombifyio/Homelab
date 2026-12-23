package wikibaseline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

type pageTemplate struct {
	Slug         string   `json:"slug"`
	Kind         string   `json:"kind"`
	Title        string   `json:"title"`
	Summary      string   `json:"summary"`
	RequiredVars []string `json:"requiredVars"`
	OptionalVars []string `json:"optionalVars"`
	BodyMarkdown *string  `json:"bodyMarkdown"`
	BodyFile     *string  `json:"bodyFile"`
}

type pack struct {
	SchemaVersion string         `json:"schemaVersion"`
	PackID        string         `json:"packId"`
	Layer         string         `json:"layer"`
	TargetID      string         `json:"targetId"`
	Alternatives  []string       `json:"alternatives"`
	Version       string         `json:"version"`
	Pages         []pageTemplate `json:"pages"`
}

type policy struct {
	Kits           map[string]string   `json:"kits"`
	Substrates     map[string]string   `json:"substrates"`
	Selections     map[string][]string `json:"selections"`
	SecretPatterns []string            `json:"secretPatterns"`
}

type catalog struct {
	policy    policy
	variables []string
	secrets   []*regexp.Regexp
	packs     []pack
}

type packSchema struct {
	Properties struct {
		SchemaVersion struct{ Const string }
		Version       struct{ Pattern string }
	}
	Defs struct {
		ID       struct{ Pattern string }
		Variable struct{ Enum []string }
		Page     struct {
			Properties struct {
				Kind     struct{ Enum []string }
				BodyFile struct{ Pattern string }
			}
		}
	} `json:"$defs"`
}

var embeddedCatalog = sync.OnceValues(loadCatalog)

func SupportedKitID(kitID string) (bool, error) {
	catalog, err := embeddedCatalog()
	if err != nil {
		return false, err
	}
	if catalog == nil {
		return false, nil
	}
	_, known := catalog.policy.Kits[kitID]
	return known, nil
}

// KitName answers the display name of a catalog kit. A build without the
// private catalog knows no kit names.
func KitName(kitID string) (string, bool) {
	catalog, err := embeddedCatalog()
	if err != nil || catalog == nil {
		return "", false
	}
	name, known := catalog.policy.Kits[kitID]
	return name, known
}

func MatchUseCaseSelection(ids ...string) (useCase, alternative string) {
	catalog, err := embeddedCatalog()
	if err != nil || catalog == nil {
		return "", ""
	}
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		matched := ""
		for slug, choices := range catalog.policy.Selections {
			if !slices.Contains(choices, id) {
				continue
			}
			if matched != "" {
				matched = ""
				break
			}
			matched = slug
		}
		if matched != "" {
			return matched, id
		}
	}
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if choices, known := catalog.policy.Selections[id]; known && len(choices) <= 1 {
			return id, ""
		}
	}
	return "", ""
}

func loadCatalog() (*catalog, error) {
	if files == nil {
		return nil, nil
	}
	result := &catalog{}
	rawPolicy, err := fs.ReadFile(files, "catalog/policy.json")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(rawPolicy, &result.policy); err != nil {
		return nil, err
	}
	for _, pattern := range result.policy.SecretPatterns {
		compiled, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid secret policy expression")
		}
		result.secrets = append(result.secrets, compiled)
	}
	var schema packSchema
	rawSchema, err := fs.ReadFile(files, "catalog/schema.json")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		return nil, err
	}
	result.variables = schema.Defs.Variable.Enum
	id, idErr := regexp.Compile(schema.Defs.ID.Pattern)
	version, versionErr := regexp.Compile(schema.Properties.Version.Pattern)
	bodyFile, bodyErr := regexp.Compile(schema.Defs.Page.Properties.BodyFile.Pattern)
	if idErr != nil || versionErr != nil || bodyErr != nil {
		return nil, fmt.Errorf("invalid pack schema expression")
	}
	packIDs := map[string]bool{}
	err = fs.WalkDir(files, "catalog/packs", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || path.Ext(name) != ".json" {
			return walkErr
		}
		raw, err := fs.ReadFile(files, name)
		if err != nil {
			return err
		}
		var source pack
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if !json.Valid(raw) || decoder.Decode(&source) != nil {
			return fmt.Errorf("%s: invalid pack JSON", name)
		}
		if source.SchemaVersion != schema.Properties.SchemaVersion.Const || !id.MatchString(source.PackID) ||
			!id.MatchString(source.TargetID) || !version.MatchString(source.Version) || len(source.Pages) == 0 ||
			packIDs[source.PackID] || !result.validTarget(source) {
			return fmt.Errorf("%s: invalid or duplicate pack metadata", name)
		}
		packIDs[source.PackID] = true
		for index := range source.Pages {
			page := &source.Pages[index]
			if !id.MatchString(page.Slug) || !slices.Contains(schema.Defs.Page.Properties.Kind.Enum, page.Kind) ||
				(page.BodyMarkdown == nil) == (page.BodyFile == nil) {
				return fmt.Errorf("%s: invalid page metadata", name)
			}
			if page.BodyFile != nil {
				if !bodyFile.MatchString(*page.BodyFile) {
					return fmt.Errorf("%s: invalid body file", name)
				}
				body, err := fs.ReadFile(files, path.Join(path.Dir(name), *page.BodyFile))
				if err != nil {
					return err
				}
				markdown := string(body)
				page.BodyMarkdown = &markdown
			}
			if err := result.validateTemplate(*page); err != nil {
				return fmt.Errorf("%s: page %s: %w", name, page.Slug, err)
			}
		}
		result.packs = append(result.packs, source)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(result.packs, func(left, right pack) int { return strings.Compare(left.PackID, right.PackID) })
	return result, nil
}

func (catalog *catalog) validTarget(pack pack) bool {
	switch pack.Layer {
	case "core":
		return pack.TargetID == "core" && pack.Alternatives == nil
	case "kit":
		_, known := catalog.policy.Kits[pack.TargetID]
		return known && pack.Alternatives == nil
	case "substrate":
		_, known := catalog.policy.Substrates[pack.TargetID]
		return known && pack.Alternatives == nil
	case "use-case":
		choices, known := catalog.policy.Selections[pack.TargetID]
		if !known || (pack.Alternatives != nil && len(pack.Alternatives) == 0) {
			return false
		}
		for index, alternative := range pack.Alternatives {
			if !slices.Contains(choices, alternative) || slices.Contains(pack.Alternatives[:index], alternative) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (catalog *catalog) validateTemplate(page pageTemplate) error {
	if page.RequiredVars == nil || page.OptionalVars == nil {
		return fmt.Errorf("missing variable declarations")
	}
	declared := map[string]bool{}
	for _, names := range [][]string{page.RequiredVars, page.OptionalVars} {
		for _, name := range names {
			if _, duplicate := declared[name]; duplicate || !slices.Contains(catalog.variables, name) {
				return fmt.Errorf("unknown or duplicate variable declaration")
			}
			declared[name] = false
		}
	}
	if strings.ContainsAny(page.Title+page.Summary, "\r\n\t") {
		return fmt.Errorf("title and summary must be single lines")
	}
	for _, field := range []string{page.Title, page.Summary, *page.BodyMarkdown} {
		if strings.TrimSpace(field) == "" || !catalog.safeText(field) || strings.Contains(field, "{{{") ||
			strings.Contains(field, "}}}") || hasDelimiters(placeholder.ReplaceAllString(field, "\n")) {
			return fmt.Errorf("empty or unsafe content or malformed placeholder")
		}
		for _, match := range placeholder.FindAllStringSubmatch(field, -1) {
			if _, known := declared[match[1]]; !known {
				return fmt.Errorf("unknown or undeclared placeholder")
			}
			declared[match[1]] = true
		}
	}
	for _, used := range declared {
		if !used {
			return fmt.Errorf("unused variable declaration")
		}
	}
	return nil
}

func hasDelimiters(value string) bool {
	return strings.Contains(value, "{{") || strings.Contains(value, "}}")
}

func (catalog *catalog) safeText(value string) bool {
	if !utf8.ValidString(value) || strings.ContainsRune(value, '\ufffd') {
		return false
	}
	for _, char := range value {
		if unicode.IsControl(char) && char != '\t' && char != '\r' && char != '\n' {
			return false
		}
	}
	for _, pattern := range catalog.secrets {
		if pattern.MatchString(value) {
			return false
		}
	}
	return true
}
