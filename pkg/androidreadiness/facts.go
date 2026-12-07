// Package androidreadiness evaluates Android facts independently of Linux readiness.
package androidreadiness

import "time"

const SchemaVersion = "homelab.android-readiness/v1"

// Fact distinguishes an unobserved value from an observed zero value.
type Fact[T any] struct {
	Observed bool `json:"observed"`
	Value    T    `json:"value"`
}

type Facts struct {
	SchemaVersion     string      `json:"schema_version"`
	ObservedAt        time.Time   `json:"observed_at"`
	API               Fact[int]   `json:"api"`
	QPR2              Fact[bool]  `json:"qpr2"`
	RAMBytes          Fact[int64] `json:"ram_bytes"`
	FreeBytes         Fact[int64] `json:"free_bytes"`
	NonUPSOutlet      Fact[bool]  `json:"non_ups_outlet"`
	BurnIn            Fact[bool]  `json:"burn_in_24h_gap_free"`
	VoiceReady        Fact[bool]  `json:"voice_ready"`
	CoinstallVerified Fact[bool]  `json:"coinstall_verified"`
	TrackAReady       Fact[bool]  `json:"track_a_ready"`
	FlashWriteCap     Fact[bool]  `json:"flash_write_cap"`
	GuestReady        Fact[bool]  `json:"guest_ready"`
	SpikePassed       Fact[bool]  `json:"spike_passed"`

	// Survivability and advisory facts (never silently pass when unobserved).
	IgnoringBatteryOptimizations Fact[bool]    `json:"ignoring_battery_optimizations"`
	BackgroundRestricted         Fact[bool]    `json:"background_restricted"`
	AppStandbyBucket             Fact[string]  `json:"app_standby_bucket"`
	OEMKillerClass               Fact[string]  `json:"oem_killer_class"`
	LocalNetworkPermitted        Fact[bool]    `json:"local_network_permitted"`
	DeviceOwner                  Fact[bool]    `json:"device_owner"`
	LockTaskSupported            Fact[bool]    `json:"lock_task_supported"`
	BatteryCycleCount            Fact[int]     `json:"battery_cycle_count"`
	PluggedSoC24hMaxPct          Fact[float64] `json:"plugged_soc_24h_max_pct"`
}

type Verdict struct {
	Eligible     bool     `json:"eligible"`
	AvailableNow bool     `json:"available_now"`
	Status       string   `json:"status"`
	ReasonCodes  []string `json:"reason_codes"`
	Placement    string   `json:"placement,omitempty"`
}
type Report struct {
	SchemaVersion string             `json:"schema_version"`
	UseCases      map[string]Verdict `json:"use_cases"`
	AITracks      map[string]string  `json:"ai_tracks"`
	Advisories    map[string]string  `json:"advisories"`
}
