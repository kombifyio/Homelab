package stackkitrelease

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
)

// OfferedDigest identifies a pinned catalog and the ordered subset offered
// to this owner. An admission change can change that subset within a release.
// The raw asset digest remains the authority for release verification.
func (catalog UseCaseCatalog) OfferedDigest() string {
	if catalog.RawSHA256 == "" {
		return ""
	}
	digest := sha256.New()
	fmt.Fprint(digest, catalog.RawSHA256)
	for _, entry := range catalog.UseCases {
		fmt.Fprintf(digest, "\x00%s", entry.ID)
	}
	return fmt.Sprintf("%x", digest.Sum(nil))
}

// AcceptsSelection reports whether value is a legal selection for the
// capability and, when not, why. "off" is refused for a required capability
// and a recorded option is refused because the release cannot install it.
func (capability UseCaseCapability) AcceptsSelection(value string) error {
	if value == "off" {
		if capability.Required {
			return fmt.Errorf("capability %q is required and cannot be turned off", capability.ID)
		}
		return nil
	}
	options := []UseCaseCapabilityOption{capability.Default}
	if capability.Alternative != nil {
		options = append(options, *capability.Alternative)
	}
	for _, option := range options {
		if option.ID != value {
			continue
		}
		if option.Realization == "recorded" {
			return fmt.Errorf("capability %q option %q is only recorded by this release and cannot be installed", capability.ID, value)
		}
		return nil
	}
	return fmt.Errorf("capability %q declares no option %q", capability.ID, value)
}

// FindFirstStep returns a first step of a use case.
func (useCase UseCase) FindFirstStep(id string) (UseCaseFirstStep, bool) {
	for _, step := range useCase.FirstSteps {
		if step.ID == id {
			return step, true
		}
	}
	return UseCaseFirstStep{}, false
}

// FirstStepsFor keeps the given first step ids that apply to alternative, in
// catalog order. An unknown id or one for another backend is dropped.
func (useCase UseCase) FirstStepsFor(alternative string, ids []string) []UseCaseFirstStep {
	steps := []UseCaseFirstStep{}
	for _, step := range useCase.FirstSteps {
		if slices.Contains(ids, step.ID) && slices.Contains(step.Alternatives, alternative) {
			steps = append(steps, step)
		}
	}
	return steps
}

// DefaultFirstStepIDs are the first steps preselected for alternative when
// the owner chose none explicitly: those of the recommended template when it
// starts with alternative, otherwise every step that applies to it.
func (useCase UseCase) DefaultFirstStepIDs(alternative string) []string {
	for _, template := range useCase.Templates {
		if template.Recommended && template.Alternative == alternative {
			ids := []string{}
			for _, step := range useCase.FirstStepsFor(alternative, template.FirstSteps) {
				ids = append(ids, step.ID)
			}
			return ids
		}
	}
	ids := []string{}
	for _, step := range useCase.FirstSteps {
		if slices.Contains(step.Alternatives, alternative) {
			ids = append(ids, step.ID)
		}
	}
	return ids
}

// FindCapability returns a capability module of a use case.
func (useCase UseCase) FindCapability(id string) (UseCaseCapability, bool) {
	for _, capability := range useCase.Capabilities {
		if capability.ID == id {
			return capability, true
		}
	}
	return UseCaseCapability{}, false
}

// AcceptsSettingValue reports whether value is a legal value for setting:
// one of the declared option ids for a choice, a bool for a toggle, a string
// for text. The intent contract is closed, so anything else is rejected.
func (setting UseCaseSetting) AcceptsSettingValue(value any) bool {
	switch setting.Kind {
	case "choice":
		id, ok := value.(string)
		if !ok {
			return false
		}
		for _, option := range setting.Options {
			if option.ID == id {
				return true
			}
		}
		return false
	case "toggle":
		_, ok := value.(bool)
		return ok
	case "text":
		text, ok := value.(string)
		return ok && len(text) <= 253
	default:
		return false
	}
}

// FindUseCase returns the catalog entry for a use-case slug.
func (catalog UseCaseCatalog) FindUseCase(id string) (UseCase, bool) {
	for _, useCase := range catalog.UseCases {
		if useCase.ID == id {
			return useCase, true
		}
	}
	return UseCase{}, false
}

// FindSetting returns a configuration setting of a use case.
func (useCase UseCase) FindSetting(id string) (UseCaseSetting, bool) {
	for _, setting := range useCase.ConfigurationSettings() {
		if setting.ID == id {
			return setting, true
		}
	}
	return UseCaseSetting{}, false
}

// ValidateUseCaseSettings checks both read-only previews and run submissions
// against the configuration projection of their own catalog.
func (catalog UseCaseCatalog) ValidateUseCaseSettings(settings map[string]map[string]any) error {
	for slug, values := range settings {
		useCase, ok := catalog.FindUseCase(slug)
		if !ok {
			return fmt.Errorf("use case %q is not in the catalog", slug)
		}
		for id, value := range values {
			setting, ok := useCase.FindSetting(id)
			if !ok {
				return fmt.Errorf("use case %q declares no setting %q", slug, id)
			}
			if !setting.AcceptsSettingValue(value) {
				return fmt.Errorf("use case %q setting %q does not accept the given value", slug, id)
			}
		}
	}
	return nil
}

// DefaultWorkloadBinding resolves the default alternative and its module for
// a workload the catalog declares, either a use case or an add-on. It is the
// release-owned binding an installing setting's workloadRef selects.
func (catalog UseCaseCatalog) DefaultWorkloadBinding(workloadID string) (UseCaseAlternative, bool) {
	return catalog.WorkloadBinding(workloadID, "")
}

// WorkloadBinding resolves only a declared, single-module application or
// add-on. An empty alternative selects the release default.
func (catalog UseCaseCatalog) WorkloadBinding(workloadID, alternative string) (UseCaseAlternative, bool) {
	resolve := func(options []UseCaseAlternative, fallback string) (UseCaseAlternative, bool) {
		if alternative != "" {
			return singleModuleAlternative(options, alternative)
		}
		return singleModuleAlternative(options, fallback)
	}
	for _, useCase := range catalog.UseCases {
		if useCase.ID == workloadID {
			return resolve(useCase.Alternatives, useCase.DefaultAlternative)
		}
		for _, addOn := range useCase.AddOns {
			if addOn.ID == workloadID {
				return resolve(addOn.Alternatives, addOn.DefaultAlternative)
			}
		}
	}
	return UseCaseAlternative{}, false
}

// UseCasesForModule lists, in catalog order, the use case slugs whose
// alternatives or add-on alternatives are built from the catalog module id:
// the slug `stackkit use-cases upgrade` takes for that module's application.
func (catalog UseCaseCatalog) UseCasesForModule(moduleID string) []string {
	var slugs []string
	for _, useCase := range catalog.UseCases {
		alternatives := append([]UseCaseAlternative(nil), useCase.Alternatives...)
		for _, addOn := range useCase.AddOns {
			alternatives = append(alternatives, addOn.Alternatives...)
		}
	search:
		for _, alternative := range alternatives {
			for _, module := range alternative.Modules {
				if moduleID != "" && module.ID == moduleID {
					slugs = append(slugs, useCase.ID)
					break search
				}
			}
		}
	}
	return slugs
}

// AddOnForModule is the add-on application the catalog module id builds, "" for
// a main application, an unknown module, or one that builds several add-ons.
func (catalog UseCaseCatalog) AddOnForModule(moduleID string) string {
	found := ""
	for _, useCase := range catalog.UseCases {
		for _, alternative := range useCase.Alternatives {
			if alternative.builds(moduleID) {
				return ""
			}
		}
		for _, addOn := range useCase.AddOns {
			if !slices.ContainsFunc(addOn.Alternatives, func(a UseCaseAlternative) bool { return a.builds(moduleID) }) {
				continue
			}
			if found != "" && found != addOn.ID {
				return ""
			}
			found = addOn.ID
		}
	}
	return found
}

func (alternative UseCaseAlternative) builds(moduleID string) bool {
	return moduleID != "" && slices.ContainsFunc(alternative.Modules, func(m UseCaseModule) bool { return m.ID == moduleID })
}

// ModuleCloudEligible reports whether every catalog entry of moduleID is
// declared Cloud-eligible. An unknown or empty module is not eligible.
func (catalog UseCaseCatalog) ModuleCloudEligible(moduleID string) bool {
	if strings.TrimSpace(moduleID) == "" {
		return false
	}
	found := false
	for _, useCase := range catalog.UseCases {
		alternatives := append([]UseCaseAlternative(nil), useCase.Alternatives...)
		for _, addOn := range useCase.AddOns {
			alternatives = append(alternatives, addOn.Alternatives...)
		}
		for _, alternative := range alternatives {
			for _, module := range alternative.Modules {
				if module.ID != moduleID {
					continue
				}
				if !module.CloudEligible {
					return false
				}
				found = true
			}
		}
	}
	return found
}

func singleModuleAlternative(alternatives []UseCaseAlternative, id string) (UseCaseAlternative, bool) {
	for _, alternative := range alternatives {
		if alternative.ID == id && id != "" && len(alternative.Modules) == 1 && alternative.Modules[0].ID != "" {
			return alternative, true
		}
	}
	return UseCaseAlternative{}, false
}
