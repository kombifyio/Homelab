package stackkitrelease

import "encoding/json"

// UseCaseComponent is one product a use case is built from. The role vocabulary
// is StackKits' (#UseCaseCatalogComponent.role) and is passed through verbatim;
// Homelab does not reinterpret or collapse it.
type UseCaseComponent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
	Kind string `json:"kind"`
	// Realization is set on alternative components: "install" when the
	// pinned release can install it, "recorded" when it only keeps the choice.
	Realization string `json:"realization,omitempty"`
	// Maturity is the release's maturity of the application's own
	// Architecture v2 alternative (see ApplicationMaturity); empty when the
	// release has no executable alternative for it.
	Maturity string `json:"maturity,omitempty"`
}

// UseCaseProfileFacts is StackKits' declared fact set of one module compute
// profile. Sizing remains release-owned, including the distinction between a
// supported host floor, the workload's reservation and recommended headroom.
type UseCaseProfileFacts struct {
	Maturity    string                               `json:"maturity,omitempty"`
	Executable  bool                                 `json:"executable"`
	Realization string                               `json:"realization,omitempty"`
	HostFloor   *UseCaseHostFloor                    `json:"hostFloor,omitempty"`
	Reservation *UseCaseResources                    `json:"reservation,omitempty"`
	Recommended *UseCaseResources                    `json:"recommended,omitempty"`
	Provenance  map[string]UseCaseResourceProvenance `json:"provenance,omitempty"`
}

// UseCaseModule is one module an Architecture v2 alternative is built from.
type UseCaseModule struct {
	StorageProfiles         []string                           `json:"storageProfiles,omitempty"`
	AcceleratorProfiles     []string                           `json:"acceleratorProfiles,omitempty"`
	ID                      string                             `json:"id"`
	ComputeProfiles         []string                           `json:"computeProfiles,omitempty"`
	ComputeProfileFacts     map[string]UseCaseProfileFacts     `json:"computeProfileFacts,omitempty"`
	AcceleratorProfileFacts map[string]UseCaseAcceleratorFacts `json:"acceleratorProfileFacts,omitempty"`
	// CloudEligible is StackKits' verdict that the module may run on a Cloud
	// site of a multi-site kit. Absent means false.
	CloudEligible bool `json:"cloudEligible,omitempty"`
}

// UseCaseConfigurationSetting describes one value of an application its owner
// can change. A release before the owner settings names only the key, type,
// label and options; every other field is then absent.
type UseCaseConfigurationSetting struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Label string `json:"label"`
	Help  string `json:"help,omitempty"`
	// Default is what the application runs with while the setting is unset.
	Default any   `json:"default,omitempty"`
	Options []any `json:"options,omitempty"`
	// OptionLabels are the words for options whose value is not one itself.
	OptionLabels map[string]string `json:"optionLabels,omitempty"`
	Min          *float64          `json:"min,omitempty"`
	Max          *float64          `json:"max,omitempty"`
	Step         *float64          `json:"step,omitempty"`
	Unit         string            `json:"unit,omitempty"`
	MaxLength    int               `json:"maxLength,omitempty"`
	Pattern      string            `json:"pattern,omitempty"`
	// Format names a text the reader knows how to offer, such as "time-zone".
	Format string `json:"format,omitempty"`
	// Widens names what a value other than the default opens up.
	Widens string `json:"widens,omitempty"`
}
type UseCaseConfigurationInputs struct {
	Settings   []UseCaseConfigurationSetting `json:"settings"`
	SecretRefs []string                      `json:"secretRefs"`
	// NotApplicable says why the release offers no settings for an application.
	NotApplicable *struct {
		Reason string `json:"reason"`
	} `json:"notApplicable,omitempty"`
}

// UseCaseAlternative is one Architecture v2 alternative of a workload.
type UseCaseAlternative struct {
	Configuration             *UseCaseConfigurationInputs `json:"configuration,omitempty"`
	ID                        string                      `json:"id"`
	Modules                   []UseCaseModule             `json:"modules,omitempty"`
	ProvidesRuntimeAdapterRef string                      `json:"providesRuntimeAdapterRef,omitempty"`
}

// UseCaseAddOn is an optional application workload of a use case. Its ID is
// the workload ID an installing setting names in workloadRef.
type UseCaseAddOn struct {
	ExclusiveNode      bool                 `json:"exclusiveNode,omitempty"`
	ID                 string               `json:"id"`
	DefaultAlternative string               `json:"defaultAlternative"`
	Alternatives       []UseCaseAlternative `json:"alternatives,omitempty"`
}

// UseCaseLoad is StackKits' declared residency/baseline/burst for one tier.
type UseCaseLoad struct {
	Residency string `json:"residency,omitempty"`
	Baseline  string `json:"baseline,omitempty"`
	Burst     string `json:"burst,omitempty"`
}

// UseCaseComputeTier is StackKits' verdict on one compute tier for one use
// case: whether the pinned release includes it there, and its own reason when
// it does not. The reason is engineering prose, not customer copy - surfaces
// show it at the technical depth level, not on the compact card.
type UseCaseComputeTier struct {
	Included   bool         `json:"included"`
	Reason     string       `json:"reason,omitempty"`
	ModuleSlug string       `json:"moduleSlug,omitempty"`
	Load       *UseCaseLoad `json:"load,omitempty"`
}

// UseCaseSettingOption is one choice of a choice-kind setting.
type UseCaseSettingOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
	// Realization overrides the setting's realization for this option, so a
	// service choice can mix installing and recorded alternatives.
	Realization string `json:"realization,omitempty"`
	// MinMemoryGB is the server memory this option needs to run well.
	MinMemoryGB int `json:"minMemoryGb,omitempty"`
	// NeedsAccelerator marks an option that needs a GPU in practice.
	NeedsAccelerator bool `json:"needsAccelerator,omitempty"`
}

// UseCaseSetting is a decision an operator makes about a use case before it
// is installed. StackKits' #UseCaseSetting declarations are decoded verbatim;
// ConfigurationSettings can add recorded preferences derived from other
// release-catalog facts. Default is a string for choice and text settings and
// a bool for toggles.
// Realization says whether the pinned release applies the decision at install
// ("install") or only records it against the homelab for a later release
// ("recorded"); a surface shows a recorded setting as such and never hides it.
type UseCaseSetting struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Kind        string                 `json:"kind"`
	Group       string                 `json:"group"`
	Depth       string                 `json:"depth"`
	Help        string                 `json:"help,omitempty"`
	Options     []UseCaseSettingOption `json:"options,omitempty"`
	Default     any                    `json:"default"`
	Placeholder string                 `json:"placeholder,omitempty"`
	Realization string                 `json:"realization"`
	// WorkloadRef names the application workload an installing toggle adds.
	WorkloadRef string `json:"workloadRef,omitempty"`
}

// UseCaseCapabilityOption is one realization of a capability module: the
// default, or its single alternative. Realization is "install" when the pinned
// release can install it and "recorded" when it only keeps the choice.
type UseCaseCapabilityOption struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Note            string   `json:"note,omitempty"`
	Realization     string   `json:"realization"`
	Pending         string   `json:"pending,omitempty"`
	WorkloadRef     string   `json:"workloadRef,omitempty"`
	AlternativeRef  string   `json:"alternativeRef,omitempty"`
	AlternativeRefs []string `json:"alternativeRefs,omitempty"`
}

// UseCaseCapability is one independently selectable capability module of a
// use case (StackKits #UseCaseCapability). "off" is a legal selection unless
// the capability is Required.
type UseCaseCapability struct {
	ID                  string                   `json:"id"`
	Name                string                   `json:"name"`
	Help                string                   `json:"help,omitempty"`
	Required            bool                     `json:"required"`
	EnabledByDefault    bool                     `json:"enabledByDefault"`
	Requires            []string                 `json:"requires,omitempty"`
	RequiresAccelerator bool                     `json:"requiresAccelerator"`
	Default             UseCaseCapabilityOption  `json:"default"`
	Alternative         *UseCaseCapabilityOption `json:"alternative,omitempty"`
}

// UseCaseBundle groups capability modules of one use case under one
// customer-facing goal (StackKits #UseCaseBundle). It is catalog grouping
// only: turning a bundle on selects its Defaults through the same capability
// selection, so authoring never sees a bundle. A module several bundles need
// appears in each and installs once.
type UseCaseBundle struct {
	ID                    string   `json:"id"`
	Name                  string   `json:"name"`
	Help                  string   `json:"help,omitempty"`
	Examples              []string `json:"examples,omitempty"`
	Capabilities          []string `json:"capabilities"`
	Defaults              []string `json:"defaults"`
	Required              bool     `json:"required"`
	EnabledByDefault      bool     `json:"enabledByDefault"`
	Advanced              bool     `json:"advanced"`
	RecommendsAccelerator bool     `json:"recommendsAccelerator"`
	RequiresSandbox       bool     `json:"requiresSandbox"`
}

// UseCaseCopy is customer copy in both product languages (StackKits
// #UseCaseCopy). A surface shows its locale's text and falls back to En.
type UseCaseCopy struct {
	De string `json:"de"`
	En string `json:"en"`
}

// UseCaseTemplate is a ready-made start of a use case (StackKits
// #UseCaseTemplate): the backend alternative, fixed values of declared
// settings and the preselected first steps. It only sets start values.
type UseCaseTemplate struct {
	ID          string         `json:"id"`
	Label       UseCaseCopy    `json:"label"`
	Summary     UseCaseCopy    `json:"summary"`
	Alternative string         `json:"alternative"`
	Settings    map[string]any `json:"settings,omitempty"`
	FirstSteps  []string       `json:"firstSteps,omitempty"`
	Recommended bool           `json:"recommended,omitempty"`
}

// UseCaseFirstStep is one task after the rollout that gets a use case into
// real use (StackKits #UseCaseFirstStep). Kind is a closed vocabulary; Agent
// says Kubi can do it; Completion names the derived predicate that ticks it
// off.
type UseCaseFirstStep struct {
	ID           string      `json:"id"`
	Kind         string      `json:"kind"`
	Label        UseCaseCopy `json:"label"`
	Summary      UseCaseCopy `json:"summary"`
	Alternatives []string    `json:"alternatives"`
	Agent        bool        `json:"agent"`
	Optional     bool        `json:"optional"`
	Completion   string      `json:"completion"`
	Source       string      `json:"source,omitempty"`
}

// MaxUseCaseFirstSteps is the most first steps a use case offers.
const MaxUseCaseFirstSteps = 4

// UseCase is one catalog entry. The ID is the use-case slug the Wizard already
// speaks, so no translation table is needed on either side.
type UseCase struct {
	WorkloadRef  string                        `json:"workloadRef,omitempty"`
	ID           string                        `json:"id"`
	Layer        string                        `json:"layer,omitempty"`
	Title        string                        `json:"title"`
	Description  string                        `json:"description"`
	Components   []UseCaseComponent            `json:"components"`
	ComputeTiers map[string]UseCaseComputeTier `json:"computeTiers,omitempty"`
	Settings     []UseCaseSetting              `json:"settings,omitempty"`
	// Capabilities are the use case's independently selectable modules.
	Capabilities []UseCaseCapability `json:"capabilities,omitempty"`
	// Bundles group the capability modules by customer goal. A module in no
	// bundle stays selectable by id but the guided setup does not offer it.
	Bundles []UseCaseBundle `json:"bundles,omitempty"`
	// Templates and FirstSteps are the use case's onboarding. A pin from
	// before StackKits declared them has neither; every reader tolerates that.
	Templates  []UseCaseTemplate  `json:"templates,omitempty"`
	FirstSteps []UseCaseFirstStep `json:"firstSteps,omitempty"`
	// Docs is the path of the use case's guide on docs.kombify.io, when the
	// catalog names one. Empty means "no guide yet", never "guess one".
	Docs               string               `json:"docs,omitempty"`
	DefaultAlternative string               `json:"defaultAlternative,omitempty"`
	Alternatives       []UseCaseAlternative `json:"alternatives,omitempty"`
	AddOns             []UseCaseAddOn       `json:"addOns,omitempty"`
	AgentSurface       json.RawMessage      `json:"-"`
}
