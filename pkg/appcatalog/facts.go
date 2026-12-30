package appcatalog

import "strings"

// Facts is what the catalog holds on one application of the generated table,
// for a recipe that sets it up.
type Facts struct {
	*Entry
	// SourceRepo is the address of the project's source code.
	SourceRepo string
	// IconSlug names the mirrored logo, "" when there is none.
	IconSlug string
}

// KnownFacts looks an application up by its catalog id.
func KnownFacts(id string) (Facts, bool) {
	entry := lookupKnown(id, false)
	if entry == nil {
		return Facts{}, false
	}
	facts := Facts{Entry: entry}
	if app, ok := loadGeneratedTable().apps[entry.ID]; ok && app.SourceRepo != "" {
		facts.SourceRepo = "https://github.com/" + app.SourceRepo
	}
	if slug := entry.iconSlug(); entry.Logo != nil && !strings.HasPrefix(slug, simpleIconsPrefix) {
		facts.IconSlug = slug
	}
	return facts, true
}
