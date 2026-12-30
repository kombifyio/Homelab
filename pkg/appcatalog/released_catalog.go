package appcatalog

import (
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

var pinnedApplicationCatalog = sync.OnceValues(stackkitrelease.PinnedUseCaseCatalog)
var pinnedApplicationMetadata = sync.OnceValues(func() (stackkitrelease.ApplicationMetadataCatalog, error) {
	metadata, err := stackkitrelease.PinnedApplicationMetadata()
	if err != nil {
		slog.Error("published SDK application metadata is invalid", "error", err)
	}
	return metadata, err
})

var pinnedApplications = sync.OnceValue(func() map[string]Entry {
	catalog, err := pinnedApplicationCatalog()
	if err != nil {
		return nil
	}
	return applicationsFromRelease(catalog)
})

// releasedPresentationSet is the pinned snapshot's application presentation
// keyed by catalog application id, with the slug alias of every id for the
// name join of presentationForEntry.
type releasedPresentationSet struct {
	byID    map[string]stackkitrelease.ApplicationPresentation
	byAlias map[string][]string
}

// releasedPresentations returns the pinned snapshot's application
// presentation, or nil when this deployment's catalog is not the snapshot's
// own release. The snapshot describes applications no use case lists (the Node
// Hub, Dokploy, Komodo), so every consumer joins on this set instead of only on
// use-case components.
//
// Without the development catalog override every input is a pinned, process-
// wide value, so that set is built once; callers only read it.
func releasedPresentations() *releasedPresentationSet {
	if strings.TrimSpace(os.Getenv(stackkitrelease.UseCaseCatalogEnv)) == "" {
		return pinnedReleasedPresentations()
	}
	metadata, err := pinnedApplicationMetadata()
	if err != nil {
		return nil
	}
	catalog, _, err := stackkitrelease.UseCaseCatalogFromEnv()
	if err != nil {
		return nil
	}
	return releasedPresentationsFor(metadata, catalog)
}

var pinnedReleasedPresentations = sync.OnceValue(func() *releasedPresentationSet {
	metadata, err := pinnedApplicationMetadata()
	if err != nil {
		return nil
	}
	catalog, err := pinnedApplicationCatalog()
	if err != nil {
		return nil
	}
	return releasedPresentationsFor(metadata, catalog)
})

func releasedPresentationsFor(metadata stackkitrelease.ApplicationMetadataCatalog, catalog stackkitrelease.UseCaseCatalog) *releasedPresentationSet {
	if !metadata.Source.MatchesCatalog(catalog.Release) {
		return nil
	}
	set := &releasedPresentationSet{
		byID:    make(map[string]stackkitrelease.ApplicationPresentation, len(metadata.Applications)),
		byAlias: map[string][]string{},
	}
	for _, presentation := range metadata.Applications {
		set.byID[presentation.ID] = presentation
	}
	for id := range set.byID {
		if alias := slugify(id); alias != "" {
			set.byAlias[alias] = append(set.byAlias[alias], id)
		}
	}
	return set
}

func (s *releasedPresentationSet) has(id string) bool {
	if s == nil {
		return false
	}
	_, ok := s.byID[id]
	return ok
}

// releasedCatalogIdentity resolves only DisplayName, Category and BrandDomain
// for a released application ID, avoiding redundant presentation/spectrum
// attachment when copyEntry immediately attaches them on the hand entry.
func releasedCatalogIdentity(id string) (displayName, category, brandDomain string, ok bool) {
	if strings.TrimSpace(os.Getenv(stackkitrelease.UseCaseCatalogEnv)) != "" {
		catalog, _, err := stackkitrelease.UseCaseCatalogFromEnv()
		if err != nil {
			return "", "", "", false
		}
		for _, useCase := range catalog.UseCases {
			for _, component := range useCase.Components {
				if component.Kind == "application" && component.ID == id {
					return component.Name, useCase.ID, "", true
				}
			}
		}
		return "", "", "", false
	}
	entry, found := pinnedApplications()[id]
	if !found {
		entry, found = releasedSnapshotEntry(id)
		if !found {
			return "", "", "", false
		}
	}
	return entry.DisplayName, entry.Category, entry.BrandDomain, true
}

// releasedApplication reports whether the StackKits release Homelab reads
// installs this application itself. An unreadable catalog rules nothing out, so
// it answers yes: the answer keeps a running application from being rebuilt.
func releasedApplication(id string) bool {
	if id == "ntfy" {
		id = "ntfy-live" // the catalog's name for the same application
	}
	if strings.TrimSpace(os.Getenv(stackkitrelease.UseCaseCatalogEnv)) == "" {
		if _, err := pinnedApplicationCatalog(); err != nil {
			return true
		}
		_, ok := pinnedApplications()[id]
		return ok
	}
	catalog, _, err := stackkitrelease.UseCaseCatalogFromEnv()
	if err != nil {
		return true
	}
	return slices.ContainsFunc(catalog.UseCases, func(useCase stackkitrelease.UseCase) bool {
		return slices.ContainsFunc(useCase.Components, func(component stackkitrelease.UseCaseComponent) bool {
			return component.Kind == "application" && component.ID == id
		})
	})
}

// Runtime recognition retains image/name hints for custom installations. The
// exact released application ID joins presentation facts from the same catalog
// the wizard reads; recognition never grants installation availability.
func releasedCatalogEntry(id string) *Entry {
	if strings.TrimSpace(os.Getenv(stackkitrelease.UseCaseCatalogEnv)) != "" {
		catalog, _, err := stackkitrelease.UseCaseCatalogFromEnv()
		if err != nil {
			return nil
		}
		for _, useCase := range catalog.UseCases {
			for _, component := range useCase.Components {
				if component.Kind == "application" && component.ID == id {
					entry := &Entry{ID: id, DisplayName: component.Name, Category: useCase.ID}
					attachReleasedApplicationPresentation(entry)
					attachPresentation(entry)
					attachSpectrum(entry)
					return entry
				}
			}
		}
		return nil
	}
	entry, ok := pinnedApplications()[id]
	if !ok {
		entry, ok = releasedSnapshotEntry(id)
		if !ok {
			return nil
		}
	}
	attachReleasedApplicationPresentation(&entry)
	attachPresentation(&entry)
	attachSpectrum(&entry)
	return &entry
}

// releasedSnapshotEntry serves an application the pinned snapshot describes
// but no use case lists. Its id is still the catalog application id, so
// recognition by that name resolves the same guide, clients and vendor facts
// as an application a use case brings; nothing grants installation support.
func releasedSnapshotEntry(id string) (Entry, bool) {
	if !releasedPresentations().has(id) {
		return Entry{}, false
	}
	displayName, category := titleFromSlug(id), defaultCategory
	if generated := loadGeneratedTable().apps[id]; generated != nil {
		displayName = firstNonEmpty(generated.Name, displayName)
		category = firstNonEmpty(generated.Category, category)
	}
	return Entry{ID: id, DisplayName: displayName, Category: category}, true
}

// Display links follow the same public source as the use-case catalog. A
// development catalog override cannot borrow another pin's client/vendor data.
func attachReleasedApplicationPresentation(entry *Entry) {
	entry.GuideURL = ""
	entry.Clients = nil
	entry.Vendor = nil
	entry.Embed = ""
	presentation, ok := presentationForEntry(entry, releasedPresentations())
	if !ok {
		return
	}
	if presentation.Embed == stackkitrelease.ApplicationEmbedAllowed {
		entry.Embed = stackkitrelease.ApplicationEmbedAllowed
	}
	entry.GuideURL = presentation.GuideURL
	entry.Clients = append([]stackkitrelease.ApplicationClient(nil), presentation.Clients...)
	if presentation.Vendor != nil {
		vendor := *presentation.Vendor
		vendor.Support = append([]stackkitrelease.ApplicationSupportLink(nil), presentation.Vendor.Support...)
		entry.Vendor = &vendor
	}
}

// presentationForEntry joins on the catalog application id. Homelab's hand
// catalog still carries a few historical ids (pocket-id for pocketid); the
// catalog id wins through the names the entry already declares, and an
// ambiguous match (two catalog ids whose slug equals a declared name's slug)
// attaches nothing.
func presentationForEntry(entry *Entry, presentations *releasedPresentationSet) (stackkitrelease.ApplicationPresentation, bool) {
	if entry == nil || presentations == nil || presentations.byID == nil {
		return stackkitrelease.ApplicationPresentation{}, false
	}
	if presentation, ok := presentations.byID[entry.ID]; ok {
		return presentation, true
	}
	matchedID := ""
	for _, name := range entry.names {
		for _, id := range presentations.byAlias[slugify(name)] {
			if matchedID != "" && matchedID != id {
				return stackkitrelease.ApplicationPresentation{}, false
			}
			matchedID = id
		}
	}
	if matchedID == "" {
		return stackkitrelease.ApplicationPresentation{}, false
	}
	return presentations.byID[matchedID], true
}

func applicationsFromRelease(catalog stackkitrelease.UseCaseCatalog) map[string]Entry {
	applications := map[string]Entry{}
	for _, useCase := range catalog.UseCases {
		for _, component := range useCase.Components {
			if component.Kind != "application" {
				continue
			}
			if _, present := applications[component.ID]; present {
				continue
			}
			applications[component.ID] = Entry{
				ID: component.ID, DisplayName: component.Name,
				Category: useCase.ID,
			}
		}
	}
	return applications
}
