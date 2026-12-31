package core

import "time"

// WizardRecommendationRequest is the closed public input for a Wizard
// recommendation evaluation. Tenant, owner and decision context are derived
// from authentication and registry. KitSlug is advisory capacity context only.
type WizardRecommendationRequest struct {
	KitSlug                    string                  `json:"kit_slug,omitempty"`
	ServerCapacity             *WizardServerCapacity   `json:"server_capacity,omitempty"`
	RuntimeOfferingID          string                  `json:"runtime_offering_id,omitempty"`
	ConcurrentWorkloads        int                     `json:"concurrent_workloads,omitempty"`
	IONOSMemoryEnabled         bool                    `json:"-"`
	ExistingServerID           string                  `json:"existing_server_id,omitempty"`
	LANReachable               bool                    `json:"-"`
	OwnServerTarget            bool                    `json:"-"`
	AllowedOfferings           []string                `json:"-"`
	OfferingEntitlementChecked bool                    `json:"-"`
	AdmittedProviders          []string                `json:"-"`
	ProviderAdmissionChecked   bool                    `json:"-"`
	AllYouNeedEntitled         bool                    `json:"-"`
	ServerFit                  *WizardServerFitRequest `json:"server_fit,omitempty"`
	Goals                      []string                `json:"goals"`
	Services                   []string                `json:"services"`
	DeploymentLane             string                  `json:"deployment_lane"`
	ProviderID                 string                  `json:"provider_id,omitempty"`
	Surface                    string                  `json:"surface"`
	// SelectionIntent "all" asks which of AvailableGoals the full-homelab
	// template should preselect for this operator; empty asks for none.
	SelectionIntent string `json:"selection_intent,omitempty"`
	// AvailableGoals are the use cases the released catalog offers.
	AvailableGoals      []string                     `json:"available_goals,omitempty"`
	ComputeProfile      string                       `json:"compute_profile,omitempty"`
	UseCaseSettings     map[string]map[string]any    `json:"use_case_settings,omitempty"`
	UseCaseCapabilities map[string]map[string]string `json:"use_case_capabilities,omitempty"`
	// StorageNeed is the household's own library estimate. Without it the
	// selected use cases' released storage footprints are the whole need.
	StorageNeed *WizardStorageNeed `json:"storage_need,omitempty"`
}

// WizardObservedHostCapacity carries scoped, observed inventory from a
// substrate or SSH probe when a host is not yet enrolled as a Guard worker.
// Managed provider packages never read this field.
type WizardObservedHostCapacity struct {
	CPUCores      int    `json:"cpu_cores,omitempty"`
	MemoryMB      int    `json:"memory_mb,omitempty"`
	DiskGB        int    `json:"disk_gb,omitempty"`
	FreeDiskGB    int    `json:"free_disk_gb,omitempty"`
	Architecture  string `json:"architecture,omitempty"`
	AMD64Level    int    `json:"amd64_level,omitempty"`
	Source        string `json:"source,omitempty"`
	ObservedAt    string `json:"observed_at,omitempty"`
	Stale         bool   `json:"stale,omitempty"`
	UsageObserved bool   `json:"usage_observed,omitempty"`
}

// WizardServerFitRequest names exactly one server; capacity is resolved by the
// server from provider catalog SKUs, scoped Guard registry inventory, or fresh
// scoped substrate/SSH inventory.
type WizardServerFitRequest struct {
	ProviderID       string                      `json:"provider_id,omitempty"`
	OfferingID       string                      `json:"offering_id,omitempty"`
	ServerID         string                      `json:"server_id,omitempty"`
	Source           string                      `json:"source,omitempty"`
	Host             string                      `json:"host,omitempty"`
	ObservedCapacity *WizardObservedHostCapacity `json:"observed_capacity,omitempty"`
}

type WizardServerFitSpecs struct {
	CPUCores     int    `json:"cpu_cores"`
	MemoryMB     int    `json:"memory_mb"`
	DiskGB       int    `json:"disk_gb"`
	Architecture string `json:"architecture,omitempty"`
	AMD64Level   int    `json:"amd64_level,omitempty"`
}

type WizardServerFitFact struct {
	Code      string  `json:"code"`
	Workload  string  `json:"workload,omitempty"`
	Goal      string  `json:"goal,omitempty"`
	Module    string  `json:"module,omitempty"`
	Required  float64 `json:"required,omitempty"`
	Available float64 `json:"available,omitempty"`
	Unit      string  `json:"unit,omitempty"`
}

// WizardServerFitBudget breaks down whole-stack demand across the Advanced
// base/shared runtime, per-module reservations, kit host floors, and data
// volume storage.
type WizardServerFitBudget struct {
	KitSlug              string  `json:"kit_slug,omitempty"`
	BaseCPUCores         float64 `json:"base_cpu_cores"`
	BaseRAMGiB           float64 `json:"base_ram_gib"`
	BaseStorageGB        float64 `json:"base_storage_gb"`
	WorkloadCPUCores     float64 `json:"workload_cpu_cores"`
	WorkloadRAMGiB       float64 `json:"workload_ram_gib"`
	WorkloadStorageGB    float64 `json:"workload_storage_gb"`
	TotalCPUCores        float64 `json:"total_cpu_cores"`
	TotalRAMGiB          float64 `json:"total_ram_gib"`
	TotalStorageGB       float64 `json:"total_storage_gb"`
	DataVolumeStorageGB  float64 `json:"data_volume_storage_gb,omitempty"`
	KitFloorCPUCores     float64 `json:"kit_floor_cpu_cores,omitempty"`
	KitFloorRAMGiB       float64 `json:"kit_floor_ram_gib,omitempty"`
	KitFloorStorageGB    float64 `json:"kit_floor_storage_gb,omitempty"`
	ExternalDataVolumeGB int     `json:"external_data_volume_gb,omitempty"`
	ExternalDataMount    string  `json:"external_data_mount,omitempty"`
}

// WizardServerFitRecovery names one concrete actionable recovery for the
// current selection without erasing user choices.
type WizardServerFitRecovery struct {
	Action           string `json:"action"` // switch_offering, switch_provider, use_owned_server, switch_profile, omit_use_case, refresh_inventory, review_selection
	ReasonCode       string `json:"reason_code,omitempty"`
	ProviderID       string `json:"provider_id,omitempty"`
	OfferingID       string `json:"offering_id,omitempty"`
	OfferingName     string `json:"offering_name,omitempty"`
	OfferingSKU      string `json:"offering_sku,omitempty"`
	OfferingMemoryMB int    `json:"offering_memory_mb,omitempty"`
	ServerID         string `json:"server_id,omitempty"`
	ServerName       string `json:"server_name,omitempty"`
	Profile          string `json:"profile,omitempty"`
	Goal             string `json:"goal,omitempty"`
}

// WizardMemoryPeak is a whole-stack memory peak estimate combining base/shared
// runtime overhead (or observed usage) with source-bound workload peaks.
type WizardMemoryPeak struct {
	Status       string  `json:"status"` // available or unknown
	EstimatedGiB float64 `json:"estimated_gib,omitempty"`
	AvailableGiB float64 `json:"available_gib,omitempty"`
	Warning      bool    `json:"warning"`
}

// WizardServerFit evaluates the whole target stack (Advanced base/shared
// runtime, per-module reservations, data volumes, and pinned StackKits
// feasibility constraints) against either a catalog-declared future managed
// SKU or observed owned-host inventory.
type WizardServerFit struct {
	Status            string                   `json:"status"` // fits, tight, does_not_fit, pending, unknown, stale
	Scope             string                   `json:"scope"`
	Advisories        []WizardServerFitFact    `json:"advisories"`
	Evidence          string                   `json:"evidence"`                   // projected or observed
	CapacityOrigin    string                   `json:"capacity_origin,omitempty"`  // catalog_sku, observed_inventory, unmeasured
	InventorySource   string                   `json:"inventory_source,omitempty"` // catalog_sku, guard, ssh, substrate, unknown
	InventoryRevision string                   `json:"inventory_revision,omitempty"`
	PendingReason     string                   `json:"pending_reason,omitempty"`
	RefusalClass      string                   `json:"refusal_class,omitempty"` // hardware_fit, unsupported_runtime, unavailable_provider, entitlement
	ProviderID        string                   `json:"provider_id,omitempty"`
	OfferingID        string                   `json:"offering_id,omitempty"`
	Template          string                   `json:"template,omitempty"`
	SKU               string                   `json:"sku,omitempty"`
	Location          string                   `json:"location,omitempty"`
	ServerID          string                   `json:"server_id,omitempty"`
	CatalogSource     string                   `json:"catalog_source,omitempty"`
	Budget            *WizardServerFitBudget   `json:"budget,omitempty"`
	Recovery          *WizardServerFitRecovery `json:"recovery,omitempty"`
	MemoryPeak        WizardMemoryPeak         `json:"memory_peak"`
	Specs             WizardServerFitSpecs     `json:"specs"`
	Deficits          []WizardServerFitFact    `json:"deficits"`
	Unknowns          []WizardServerFitFact    `json:"unknowns"`
}

// WizardRecommendationStatus is the explicit state of a recommendation
// evaluation. A non-ready state is still a useful response: it tells the
// caller which evidence or input must change before acting on the result.
type WizardRecommendationStatus string

const (
	WizardRecommendationReady      WizardRecommendationStatus = "ready"
	WizardRecommendationIncomplete WizardRecommendationStatus = "incomplete"
	WizardRecommendationStale      WizardRecommendationStatus = "stale"
	WizardRecommendationDegraded   WizardRecommendationStatus = "degraded"
)

// WizardRecommendationReason explains one ranked recommendation without
// exposing implementation-only resolver details.
type WizardRecommendationReason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Source  string `json:"source,omitempty"`
}

// WizardRecommendationDeepLink identifies the Wizard destination that can
// explain or apply the recommendation.
type WizardRecommendationDeepLink struct {
	Step    string `json:"step"`
	Section string `json:"section,omitempty"`
}

// WizardRecommendation is one ranked StackKit choice.
type WizardRecommendation struct {
	ID           string                       `json:"id"`
	StackKit     string                       `json:"stackkit"`
	Rank         int                          `json:"rank"`
	Score        float64                      `json:"score"`
	Recommended  bool                         `json:"recommended"`
	Reasons      []WizardRecommendationReason `json:"reasons"`
	Alternatives []string                     `json:"alternatives"`
	DeepLink     WizardRecommendationDeepLink `json:"deep_link"`
}

// DocumentsMediaWorkloadEnvelope documents the supported Pro Standard VPS
// operating envelope for full Documents & Media (Cloudreve + full Immich with
// smart search + Jellyfin) with zero surcharge.
type DocumentsMediaWorkloadEnvelope struct {
	SupportedPlaybackModes []string `json:"supported_playback_modes"`
	MaxConcurrentWorkloads int      `json:"max_concurrent_workloads"`
	MinRootDiskGB          int      `json:"min_root_disk_gb"`
	BackupWorkingSpaceGB   int      `json:"backup_working_space_gb"`
	RequiresFullImmich     bool     `json:"requires_full_immich"`
}

// WizardProStarterAlternative describes a concrete, explicit alternative when
// the full starter preset does not fit the target host.
type WizardProStarterAlternative struct {
	Kind                 string         `json:"kind"` // "switch_profile" | "switch_offering" | "switch_provider" | "use_owned_server" | "defer_goal"
	Goal                 string         `json:"goal,omitempty"`
	Profile              string         `json:"profile,omitempty"`
	ProviderID           string         `json:"provider_id,omitempty"`
	OfferingID           string         `json:"offering_id,omitempty"`
	OfferingSKU          string         `json:"offering_sku,omitempty"`
	ServerID             string         `json:"server_id,omitempty"`
	ServerName           string         `json:"server_name,omitempty"`
	RequiresConfirmation bool           `json:"requires_confirmation"`
	LostFunctions        []string       `json:"lost_functions,omitempty"`
	Settings             map[string]any `json:"settings,omitempty"`
}

// WizardProStarter describes what starts now, what is deferred for later,
// whether the full choice already fits, and concrete reversible alternatives.
type WizardProStarter struct {
	ID                   string                          `json:"id"`
	RecommendedFull      bool                            `json:"recommended_full"`
	StartsWith           []string                        `json:"starts_with"`
	DeferredGoals        []string                        `json:"deferred_goals,omitempty"`
	DefaultSettings      map[string]map[string]any       `json:"default_settings,omitempty"`
	RequiresConfirmation bool                            `json:"requires_confirmation,omitempty"`
	ConfirmationReasons  []string                        `json:"confirmation_reasons,omitempty"`
	Fit                  *WizardServerFit                `json:"fit,omitempty"`
	Alternatives         []WizardProStarterAlternative   `json:"alternatives,omitempty"`
	WorkloadEnvelope     *DocumentsMediaWorkloadEnvelope `json:"workload_envelope,omitempty"`
}

// WizardRecommendationResponse is the stable response boundary consumed by
// both Wizard depths. DecisionContext is always server-constructed and its
// hash binds the recommendation to the evidence used for evaluation.
type WizardRecommendationResponse struct {
	Capacity            *WizardCapacityAssessment   `json:"capacity,omitempty"`
	ServerFit           *WizardServerFit            `json:"server_fit,omitempty"`
	ProStarters         map[string]WizardProStarter `json:"pro_starters,omitempty"`
	Status              WizardRecommendationStatus  `json:"status"`
	GeneratedAt         time.Time                   `json:"generated_at"`
	DecisionContext     *DecisionContext            `json:"decision_context"`
	DecisionContextHash string                      `json:"decision_context_hash"`
	CatalogSource       string                      `json:"catalog_source"`
	MissingInputs       []string                    `json:"missing_inputs"`
	StaleInputs         []string                    `json:"stale_inputs"`
	Recommendations     []WizardRecommendation      `json:"recommendations"`
	Selection           *WizardSelectionGuidance    `json:"selection,omitempty"`
}

// WizardSelectionGuidance is the server-side answer to "which use cases fit
// what we know" and "what does this selection need" (CREATION-EXPERIENCE-
// STANDARD 3c). It never blocks a selection; Withheld goals stay selectable.
type WizardSelectionGuidance struct {
	// Preselect is set only for selection_intent "all", in card order.
	Preselect []string `json:"preselect,omitempty"`
	// Withheld lists goals left out of Preselect and why.
	Withheld []WizardSelectionWithheld `json:"withheld,omitempty"`
	// Context names the evidence the preselection read; "none" selects all.
	Context []string `json:"context"`
	// Tip is the single most useful consequence of the selection, if any.
	Tip *WizardSelectionTip `json:"tip,omitempty"`
}

// WizardSelectionWithheld explains one goal left out of a preselection.
type WizardSelectionWithheld struct {
	Goal string `json:"goal"`
	Code string `json:"code"`
}

// WizardSelectionTip is a positively framed, localizable consequence. Code
// selects the client message; Params fill its placeholders.
type WizardSelectionTip struct {
	Code   string         `json:"code"`
	Params map[string]int `json:"params,omitempty"`
}
