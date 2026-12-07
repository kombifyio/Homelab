package androidreadiness

import "time"

// Evaluate accepts trust only from a server-side VerifyAdmission result. Only VerifyAdmission can produce a passing trust result.
func Evaluate(f Facts, trust Trust, now time.Time) Report {
	r := Report{
		SchemaVersion: SchemaVersion,
		UseCases:      make(map[string]Verdict),
		AITracks:      map[string]string{"track_a": "blocked", "track_b": "same_device_only"},
		Advisories:    evaluateAdvisories(f),
	}
	type requirement struct {
		id           string
		api          int
		ram, storage int64
	}
	requirements := []requirement{{"U1", 29, 2, 512}, {"U2", 33, 3, 4096}, {"U3", 34, 6, 2048}, {"U4", 34, 6, 4096}, {"U5", 34, 8, 10240}, {"U6", 35, 8, 16384}}
	for _, req := range requirements {
		v := Verdict{Status: "pass", Eligible: true, AvailableNow: true, ReasonCodes: []string{}}
		deny := func(reason string) {
			v.Eligible = false
			v.AvailableNow = false
			v.Status = "blocked"
			v.ReasonCodes = append(v.ReasonCodes, reason)
		}
		if f.SchemaVersion != SchemaVersion || f.ObservedAt.IsZero() || f.ObservedAt.After(now.Add(5*time.Minute)) || now.Sub(f.ObservedAt) > 24*time.Hour {
			deny("facts_missing_or_stale")
		}
		if !f.API.Observed || f.API.Value < req.api {
			deny("api_insufficient_or_unknown")
		}
		if !f.RAMBytes.Observed || f.RAMBytes.Value < req.ram*1000*1000*1000 {
			deny("ram_insufficient_or_unknown")
		}
		if !f.FreeBytes.Observed || f.FreeBytes.Value < req.storage*1024*1024 {
			deny("storage_insufficient_or_unknown")
		}
		if req.id != "U1" {
			if trust.status != "pass" && trust.status != "warning" {
				deny("attestation_untrusted")
			} else if trust.status == "warning" && v.Status == "pass" {
				v.Status = "warning"
				v.ReasonCodes = append(v.ReasonCodes, "patch_age_warning")
			}
		}
		need := func(fact Fact[bool], code string) {
			if !fact.Observed || !fact.Value {
				deny(code)
			}
		}
		switch req.id {
		case "U2":
			need(f.NonUPSOutlet, "non_ups_outlet_unconfirmed")
			if !f.BurnIn.Observed || !f.BurnIn.Value {
				if v.Eligible {
					v.AvailableNow = false
					v.Status = "provisional"
				}
				v.ReasonCodes = append(v.ReasonCodes, "burn_in_incomplete_or_unknown")
			}
		case "U3":
			need(f.VoiceReady, "voice_not_ready")
		case "U4":
			need(f.CoinstallVerified, "coinstall_unverified")
			if !f.BurnIn.Observed || !f.BurnIn.Value {
				if v.Eligible {
					v.AvailableNow = false
					v.Status = "provisional"
				}
				v.ReasonCodes = append(v.ReasonCodes, "burn_in_incomplete_or_unknown")
			}
		case "U5":
			need(f.TrackAReady, "track_a_not_ready")
			need(f.FlashWriteCap, "flash_write_cap_unknown")
		case "U6":
			v.Placement = "attended-only"
			if f.API.Observed && f.API.Value == 35 {
				need(f.QPR2, "qpr2_unconfirmed")
			}
			need(f.GuestReady, "guest_not_ready")
			need(f.SpikePassed, "substrate_not_admitted")
		}
		r.UseCases[req.id] = v
	}
	if r.UseCases["U5"].AvailableNow {
		r.AITracks["track_a"] = "available"
	}
	return r
}

func evaluateAdvisories(f Facts) map[string]string {
	out := map[string]string{
		"oem_charge_limit":     "unknown",
		"battery_state_health": "unknown",
		"flash_wear":           "unknown",
	}
	if f.PluggedSoC24hMaxPct.Observed && f.PluggedSoC24hMaxPct.Value > 0 && f.PluggedSoC24hMaxPct.Value <= 85 {
		out["oem_charge_limit"] = "heuristic_capped_le_85pct"
	}
	if f.API.Observed && f.API.Value <= 33 {
		out["battery_cycle_count"] = "skipped"
	} else if f.BatteryCycleCount.Observed {
		out["battery_cycle_count"] = "observed"
	} else {
		out["battery_cycle_count"] = "unknown"
	}
	boolAdv := func(key string, fact Fact[bool], goodVal bool) {
		if !fact.Observed {
			out[key] = "unknown"
			return
		}
		if fact.Value == goodVal {
			out[key] = "pass"
		} else {
			out[key] = "warning"
		}
	}
	boolAdv("ignoring_battery_optimizations", f.IgnoringBatteryOptimizations, true)
	boolAdv("background_restricted", f.BackgroundRestricted, false)
	boolAdv("local_network_permitted", f.LocalNetworkPermitted, true)
	if f.AppStandbyBucket.Observed && f.AppStandbyBucket.Value != "" {
		out["app_standby_bucket"] = f.AppStandbyBucket.Value
	} else {
		out["app_standby_bucket"] = "unknown"
	}
	if f.OEMKillerClass.Observed && f.OEMKillerClass.Value != "" {
		out["oem_killer_class"] = f.OEMKillerClass.Value
	} else {
		out["oem_killer_class"] = "unknown"
	}
	if f.DeviceOwner.Observed {
		if f.DeviceOwner.Value {
			out["device_owner"] = "true"
		} else {
			out["device_owner"] = "false"
		}
	} else {
		out["device_owner"] = "unknown"
	}
	if f.LockTaskSupported.Observed {
		if f.LockTaskSupported.Value {
			out["lock_task_supported"] = "true"
		} else {
			out["lock_task_supported"] = "false"
		}
	} else {
		out["lock_task_supported"] = "unknown"
	}
	return out
}
