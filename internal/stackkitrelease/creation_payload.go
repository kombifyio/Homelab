package stackkitrelease

// CreationCatalogPayload is the Wizard's view of one release catalog: the
// response GET /api/v1/stackkits/use-cases serves and, rendered from the
// release assets at repin, the per-release Creation preview reads. Both share
// this one projection so the preview shows exactly what that Wizard offers.
//
// deliverable and statuses come from the release's compatibility manifest
// (specv2.DeliverableGoals, specv2.GoalDeliveryStatuses); deliverabilityKnown
// is false when no manifest is configured, and then nothing is claimed.
func CreationCatalogPayload(
	catalog UseCaseCatalog,
	deliverable map[string]string,
	deliverabilityKnown bool,
	statuses map[string]string,
) map[string]any {
	useCases := make([]map[string]any, 0, len(catalog.UseCases))
	platformWorkloads := make([]map[string]any, 0)
	for _, useCase := range catalog.UseCases {
		entry := map[string]any{
			"layer":       useCase.Layer,
			"id":          useCase.ID,
			"title":       useCase.Title,
			"description": useCase.Description,
			"components":  useCase.Components,
		}
		if useCase.Components == nil {
			entry["components"] = []UseCaseComponent{}
		}
		// StackKits' own per-tier verdict with its own reason. This is what the
		// large card's advanced drawer shows at the technical depth level; the
		// compact card never sees it.
		if len(useCase.ComputeTiers) > 0 {
			entry["compute_tiers"] = useCase.ComputeTiers
		}
		// What an operator decides about this use case, and where to read
		// more. Both come from the catalog and differ per use case.
		if settings := useCase.ConfigurationSettings(); len(settings) > 0 {
			entry["settings"] = settings
		}
		if len(useCase.Capabilities) > 0 {
			entry["capabilities"] = useCase.Capabilities
		}
		if len(useCase.Bundles) > 0 {
			entry["bundles"] = useCase.Bundles
		}
		// Ready-made starts and the first steps after the rollout, when the
		// pinned release declares them for this use case.
		if len(useCase.Templates) > 0 {
			entry["templates"] = useCase.Templates
		}
		if len(useCase.FirstSteps) > 0 {
			entry["first_steps"] = useCase.FirstSteps
		}
		if useCase.Docs != "" {
			entry["docs"] = useCase.Docs
		}
		// Deliverability comes from the same compatibility manifest that
		// AuthorGoals gates on, so the card cannot promise something the
		// authoring path will drop.
		if deliverabilityKnown {
			_, ok := deliverable[useCase.ID]
			entry["deliverable"] = ok
		}
		// The release's own status, per use case and per application, so the
		// Wizard labels beta and experimental choices instead of hiding them.
		if status := statuses[useCase.ID]; status != "" {
			entry["delivery_status"] = status
		}
		if maturity := useCase.Maturity(); maturity != "" {
			entry["maturity"] = maturity
		}
		if useCase.DefaultAlternative != "" {
			entry["default_alternative"] = useCase.DefaultAlternative
		}
		if len(useCase.Alternatives) > 0 {
			entry["alternatives"] = useCase.Alternatives
		}
		if len(useCase.AddOns) > 0 {
			entry["add_ons"] = useCase.AddOns
		}
		if useCase.Layer == "platform" {
			platformWorkloads = append(platformWorkloads, entry)
			continue
		}
		useCases = append(useCases, entry)
	}
	payload := map[string]any{
		"configured":           true,
		"deliverability_known": deliverabilityKnown,
		"release":              catalog.Release,
		"platform_catalog":     catalog.OfferedPlatformCatalog(),
		"platform_workloads":   platformWorkloads,
		"use_cases":            useCases,
	}
	// The multi-goal profiles the release declares. The field is absent when
	// the pinned release has none, and the Wizard then offers no profile.
	if len(catalog.BlueprintProfiles) > 0 {
		payload["blueprint_profiles"] = catalog.BlueprintProfiles
	}
	// What each application is, whether or not a homelab runs it: our guide,
	// its official clients and its upstream project, from the SDK registry
	// snapshot of this same release and keyed by the components' application
	// id. A service record carries the same facts on its catalog entry; this
	// list lets the Companion and the Wizard describe an application before it
	// is installed. Another pin's facts are never borrowed.
	if metadata, err := PinnedApplicationMetadata(); err == nil &&
		metadata.Source.MatchesCatalog(catalog.Release) && len(metadata.Applications) > 0 {
		payload["applications"] = metadata.Applications
	}
	return payload
}

// UseCaseSummaryPayload names every offered use case with the applications it
// brings, without settings, tiers and modules. A component the release only
// records, and one it does not run as an application, is left out.
func UseCaseSummaryPayload(catalog UseCaseCatalog, deliverable map[string]string, deliverabilityKnown bool) map[string]any {
	useCases := make([]map[string]any, 0, len(catalog.UseCases))
	for _, useCase := range catalog.UseCases {
		applications := make([]map[string]any, 0, len(useCase.Components))
		for _, component := range useCase.Components {
			if component.Kind != "application" || component.Realization == "recorded" {
				continue
			}
			applications = append(applications, map[string]any{
				"id": component.ID, "name": component.Name, "recommended": component.Role == "primary",
			})
		}
		entry := map[string]any{
			"id": useCase.ID, "title": useCase.Title, "description": useCase.Description, "applications": applications,
		}
		if deliverabilityKnown {
			_, ok := deliverable[useCase.ID]
			entry["deliverable"] = ok
		}
		useCases = append(useCases, entry)
	}
	return map[string]any{"release": catalog.Release, "use_cases": useCases}
}
