package stackkitrelease

import "slices"

// PrivateReleaseTokenRef is the secret an alternative names when it installs
// from a private release archive. A customer's server has no such token, so
// the alternative cannot start there (kombify Workbench host, platform-cmwlgb).
const PrivateReleaseTokenRef = "release-token"

func (alternative UseCaseAlternative) needsPrivateReleaseToken() bool {
	return alternative.Configuration != nil &&
		slices.Contains(alternative.Configuration.SecretRefs, PrivateReleaseTokenRef)
}

// WithoutPrivateTokenWorkloads is the catalog a customer can be offered: no
// alternative that installs from a private archive with a private token, until
// the pinned release installs it from the public archive. It returns a copy
// and never edits the pinned catalog. A capability whose default is withheld
// continues with its alternative; one with nothing left is dropped.
func (catalog UseCaseCatalog) WithoutPrivateTokenWorkloads() UseCaseCatalog {
	catalog.UseCases = slices.Clone(catalog.UseCases)
	for index := range catalog.UseCases {
		catalog.UseCases[index] = catalog.UseCases[index].withoutPrivateTokenWorkloads()
	}
	return catalog
}

func (useCase UseCase) withoutPrivateTokenWorkloads() UseCase {
	withheld := map[string]bool{}
	for _, alternative := range useCase.Alternatives {
		if alternative.needsPrivateReleaseToken() {
			withheld[alternative.ID] = true
		}
	}
	for _, addOn := range useCase.AddOns {
		for _, alternative := range addOn.Alternatives {
			if alternative.needsPrivateReleaseToken() {
				withheld[alternative.ID] = true
			}
		}
	}
	if len(withheld) == 0 {
		return useCase
	}
	offered := func(id string) bool { return !withheld[id] }

	useCase.Components = slices.DeleteFunc(slices.Clone(useCase.Components), func(component UseCaseComponent) bool {
		return withheld[component.ID]
	})
	useCase.Settings = slices.DeleteFunc(slices.Clone(useCase.Settings), func(setting UseCaseSetting) bool {
		return withheld[setting.ID]
	})
	useCase.Alternatives = slices.DeleteFunc(slices.Clone(useCase.Alternatives), func(alternative UseCaseAlternative) bool {
		return withheld[alternative.ID]
	})
	if withheld[useCase.DefaultAlternative] && len(useCase.Alternatives) > 0 {
		useCase.DefaultAlternative = useCase.Alternatives[0].ID
	}

	addOns := make([]UseCaseAddOn, 0, len(useCase.AddOns))
	for _, addOn := range useCase.AddOns {
		addOn.Alternatives = slices.DeleteFunc(slices.Clone(addOn.Alternatives), func(alternative UseCaseAlternative) bool {
			return withheld[alternative.ID]
		})
		if len(addOn.Alternatives) == 0 {
			continue
		}
		if !offered(addOn.DefaultAlternative) {
			addOn.DefaultAlternative = addOn.Alternatives[0].ID
		}
		addOns = append(addOns, addOn)
	}
	useCase.AddOns = addOns

	dropped := map[string]bool{}
	capabilities := make([]UseCaseCapability, 0, len(useCase.Capabilities))
	for _, capability := range useCase.Capabilities {
		if !offered(capability.Default.ID) {
			if capability.Alternative == nil || !offered(capability.Alternative.ID) {
				dropped[capability.ID] = true
				continue
			}
			capability.Default = *capability.Alternative
			capability.Alternative = nil
		} else if capability.Alternative != nil && !offered(capability.Alternative.ID) {
			capability.Alternative = nil
		}
		capabilities = append(capabilities, capability)
	}
	useCase.Capabilities = capabilities

	if len(dropped) > 0 {
		bundles := make([]UseCaseBundle, 0, len(useCase.Bundles))
		for _, bundle := range useCase.Bundles {
			bundle.Capabilities = slices.DeleteFunc(slices.Clone(bundle.Capabilities), func(id string) bool { return dropped[id] })
			bundle.Defaults = slices.DeleteFunc(slices.Clone(bundle.Defaults), func(id string) bool { return dropped[id] })
			if len(bundle.Capabilities) > 0 {
				bundles = append(bundles, bundle)
			}
		}
		useCase.Bundles = bundles
	}
	return useCase
}
