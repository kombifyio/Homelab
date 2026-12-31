package core

import "time"

// WizardServerCapacity is planning input, never host attestation or allocation authority.
type WizardServerCapacity struct {
	RAMMB    int `json:"ram_mb"`
	CPUCores int `json:"cpu_cores,omitempty"`
	DiskGB   int `json:"disk_gb,omitempty"`
}

type WizardCapacityUseCase struct {
	Goal                  string `json:"goal"`
	ResidentRAMMB         int    `json:"resident_ram_mb"`
	WorkingIncrementRAMMB *int   `json:"working_increment_ram_mb"`
	RequiredRAMMB         int    `json:"required_ram_mb"`
}

// WizardCapacityDriver names a concrete use case or setting choice that
// materially changes capacity demand (for Goals Configure explanations).
type WizardCapacityDriver struct {
	Goal    string `json:"goal"`
	Code    string `json:"code"`
	Setting string `json:"setting,omitempty"`
	Value   string `json:"value,omitempty"`
	RAMMB   int    `json:"ram_mb,omitempty"`
}

type WizardCapacityAssessment struct {
	Status                 string                       `json:"status"`
	Advisory               bool                         `json:"advisory"`
	Source                 string                       `json:"source"`
	Model                  string                       `json:"model"`
	AvailableRAMMB         int                          `json:"available_ram_mb"`
	RequiredRAMMB          int                          `json:"required_ram_mb"`
	ResidentRAMMB          int                          `json:"resident_ram_mb"`
	WorkingIncrementRAMMB  *int                         `json:"working_increment_ram_mb"`
	ConcurrentWorkloads    int                          `json:"concurrent_workloads"`
	SuggestedOfferingRAMMB int                          `json:"suggested_offering_ram_mb,omitempty"`
	SuggestedOfferingID    string                       `json:"suggested_offering_id,omitempty"`
	SuggestedRAMMB         int                          `json:"suggested_ram_mb"`
	OmitGoals              []string                     `json:"omit_goals"`
	Reasons                []WizardRecommendationReason `json:"reasons"`
	PerUseCase             []WizardCapacityUseCase      `json:"per_use_case"`
	Drivers                []WizardCapacityDriver       `json:"drivers,omitempty"`
	// StorageRecommendation is absent when no server or no storage need is known.
	StorageRecommendation *WizardStorageRecommendation `json:"storageRecommendation,omitempty"`
}

// WizardStorageNeed is the household library being placed, in decimal bytes.
// It carries aggregate sizes only. Supply either EstimatedBytes or Counts.
// The JSON shape is capacityfit.HouseholdNeed of the pinned StackKits release.
type WizardStorageNeed struct {
	InventoryBytes     *int64               `json:"inventory_bytes,omitempty"`
	EstimatedBytes     *int64               `json:"estimated_bytes,omitempty"`
	Counts             *WizardStorageCounts `json:"counts,omitempty"`
	GrowthBytes        int64                `json:"growth_bytes"`
	BackupHistoryBytes int64                `json:"backup_history_bytes"`
	GrowthBytesPerDay  int64                `json:"growth_bytes_per_day"`
}

type WizardStorageCounts struct {
	Photos            int64 `json:"photos"`
	Films             int64 `json:"films"`
	Files             int64 `json:"files"`
	Cameras           int64 `json:"cameras"`
	RetentionDays     int64 `json:"retention_days"`
	BytesPerPhoto     int64 `json:"bytes_per_photo"`
	BytesPerFilm      int64 `json:"bytes_per_film"`
	BytesPerFile      int64 `json:"bytes_per_file"`
	BytesPerCameraDay int64 `json:"bytes_per_camera_day"`
}

// WizardStorageForecast is the measured trend of one filesystem. A planned
// growth rate never appears here.
type WizardStorageForecast struct {
	State             string                   `json:"state"`
	Reason            string                   `json:"reason,omitempty"`
	BucketCount       int                      `json:"bucket_count"`
	ObservedFrom      time.Time                `json:"observed_from"`
	LatestAt          time.Time                `json:"latest_at"`
	FreeBytes         *float64                 `json:"free_bytes"`
	GrowthBytesPerDay float64                  `json:"growth_bytes_per_day"`
	Exhaustion        *WizardStorageExhaustion `json:"exhaustion"`
}

type WizardStorageExhaustion struct {
	EarliestDays float64  `json:"earliest_days"`
	LatestDays   *float64 `json:"latest_days,omitempty"`
}

// WizardStorageEvidence is the byte budget of one free-space pool. Mounts
// that share a pool share one entry. FreeBytes is nil when nothing measured
// it; CapacityBytes is the size of the pool and never a free-space reading.
type WizardStorageEvidence struct {
	NodeRef             string                 `json:"node_ref"`
	VolumeRef           string                 `json:"volume_ref"`
	TargetRefs          []string               `json:"target_refs"`
	Host                string                 `json:"host"`   // home_server or rental
	Medium              string                 `json:"medium"` // internal or usb
	Status              string                 `json:"status"` // pass, unverified or fail
	Reason              string                 `json:"reason"`
	Source              string                 `json:"source"`
	FreeBytes           *int64                 `json:"free_bytes"`
	CapacityBytes       *int64                 `json:"capacity_bytes,omitempty"`
	ReservedBytes       int64                  `json:"reserved_bytes"`
	PlannedDataBytes    *int64                 `json:"planned_data_bytes"`
	RetainedGrowthBytes int64                  `json:"retained_growth_bytes"`
	RequiredBytes       *int64                 `json:"required_bytes"`
	RemainingBytes      *int64                 `json:"remaining_bytes"`
	PlanningDays        *float64               `json:"planning_days"`
	DaysRemaining       *float64               `json:"days_remaining,omitempty"`
	Forecast            *WizardStorageForecast `json:"forecast"`
	Uncertainty         []string               `json:"uncertainty"`
}

type WizardStorageAlternative struct {
	Host           string `json:"host"`
	TargetRef      string `json:"target_ref,omitempty"`
	Action         string `json:"action"`
	RemainingBytes *int64 `json:"remaining_bytes,omitempty"`
}

// WizardStorageRecommendation is advisory; Apply revalidates placement and
// free space. Reasons and actions are stable localization keys. ApplyBlocked
// is set only for a proven shortfall, so a server nobody measured yet can
// still be set up.
type WizardStorageRecommendation struct {
	SelectedTarget string                     `json:"selected_target"`
	NodeRef        string                     `json:"node_ref"`
	Status         string                     `json:"status"`
	Need           WizardStorageNeed          `json:"need"`
	Reasons        []string                   `json:"reasons"`
	Actions        []string                   `json:"actions"`
	Alternatives   []WizardStorageAlternative `json:"alternatives"`
	Evidence       []WizardStorageEvidence    `json:"evidence"`
	Uncertainty    []string                   `json:"uncertainty"`
	DraftAllowed   bool                       `json:"draft_allowed"`
	ApplyBlocked   bool                       `json:"apply_blocked"`
}
