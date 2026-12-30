package monitoring

import (
	"fmt"
	"math/big"

	"github.com/kombifyio/homelab/pkg/drivehealth"
)

func severityRank(s string) int {
	switch s {
	case "critical":
		return 3
	case "warning":
		return 2
	case "info":
		return 1
	}
	return 0
}
func driveRisk(r drivehealth.Reading, alerts []DriveAlert) string {
	status := r.Status
	if status != "available" && status != "incomplete" {
		return "unknown"
	}
	risk := "healthy"
	if status == "incomplete" || !driveEvidenceAvailable(r) {
		risk = "unknown"
	}
	for _, a := range alerts {
		if a.ResolvedAt == nil && a.Category == "hardware" {
			if a.Severity == "critical" {
				return "critical"
			}
			risk = "warning"
		}
	}
	return risk
}
func driveConditions(r drivehealth.Reading, previous *drivehealth.Reading) (map[string]DriveAlert, map[string]bool) {
	out := map[string]DriveAlert{}
	covered := map[string]bool{}
	if r.Status != drivehealth.Available && r.Status != drivehealth.Incomplete {
		return out, covered
	}
	add := func(code, severity string, evidence map[string]string, step string) {
		out[code] = condition("hardware", code, severity, driveMessageHardwareCondition, evidence, step)
	}
	boolCheck := func(code string, value *bool, bad bool) {
		if value == nil {
			return
		}
		covered[code] = true
		if *value == bad {
			add(code, "critical", map[string]string{"reported": fmt.Sprint(*value)}, driveStepBackUpAndReplace)
		}
	}
	boolCheck("smart_failed", r.SmartPassed, false)
	boolCheck("self_test_failed", r.SelfTestFailed, true)
	boolCheck("attribute_failed", r.AttributeFailed, true)
	if r.CriticalWarning != nil {
		covered["nvme_warning"] = true
		if *r.CriticalWarning != 0 {
			add("nvme_warning", "critical", map[string]string{"critical_warning": fmt.Sprint(*r.CriticalWarning)}, driveStepInspectNVMeWarning)
		}
	}
	if r.PercentageUsed != nil {
		covered["wear"] = true
		if *r.PercentageUsed >= 90 {
			add("wear", "warning", map[string]string{"percentage_used": fmt.Sprint(*r.PercentageUsed), "interpretation": "estimated_rated_endurance_consumed"}, driveStepPlanReplacement)
		}
	}
	if r.TemperatureCelsius != nil {
		covered["temperature"] = true
		warning, critical := 65.0, 80.0
		warningSource, criticalSource := "guard_policy", "guard_policy"
		if r.TemperatureWarningCelsius != nil {
			warning = *r.TemperatureWarningCelsius
			warningSource = "device"
		}
		if r.TemperatureCriticalCelsius != nil {
			critical = *r.TemperatureCriticalCelsius
			criticalSource = "device"
		}
		if critical <= warning {
			if r.TemperatureCriticalCelsius == nil {
				critical = warning + 15
			} else if r.TemperatureWarningCelsius == nil {
				warning = critical - 10
			}
		}
		severity, threshold, source := "", warning, warningSource
		if *r.TemperatureCelsius >= critical {
			severity = "critical"
			threshold = critical
			source = criticalSource
		} else if *r.TemperatureCelsius >= warning {
			severity = "warning"
		}
		if severity != "" {
			add("temperature", severity, map[string]string{"temperature_celsius": fmt.Sprint(*r.TemperatureCelsius), "threshold_celsius": fmt.Sprint(threshold), "threshold_source": source}, driveStepCheckCooling)
		}
	}
	if r.AvailableSpare != nil && r.SpareThreshold != nil {
		covered["spare"] = true
		if *r.AvailableSpare < *r.SpareThreshold {
			add("spare", "critical", map[string]string{"available_spare": fmt.Sprint(*r.AvailableSpare), "spare_threshold": fmt.Sprint(*r.SpareThreshold)}, driveStepReplaceSpareDepleted)
		}
	}
	counter := func(code string, value, old *string, severity string, historical bool) {
		if value == nil {
			return
		}
		v, ok := new(big.Int).SetString(*value, 10)
		if !ok || v.Sign() < 0 {
			return
		}
		covered[code] = true
		covered[code+"_increase"] = true
		if historical && v.Sign() > 0 {
			add(code, severity, map[string]string{"cumulative": *value, "interpretation": "historical_total"}, driveStepMonitorCounter)
		}
		if old != nil {
			p, valid := new(big.Int).SetString(*old, 10)
			if valid && v.Cmp(p) > 0 {
				increaseSeverity, step := "critical", driveStepInvestigateIncrease
				if code == "error_log_entries" {
					increaseSeverity = "warning"
					step = driveStepInspectNVMeErrorLog
				}
				add(code+"_increase", increaseSeverity, map[string]string{"previous": *old, "current": *value, "increase": new(big.Int).Sub(v, p).String()}, step)
			}
		}
	}
	var media, logs, reallocated, pending, uncorrectable *string
	if previous != nil {
		media = previous.MediaErrors
		logs = previous.ErrorLogEntries
		reallocated = previous.ReallocatedSectors
		pending = previous.PendingSectors
		uncorrectable = previous.UncorrectableSectors
	}
	counter("media_errors", r.MediaErrors, media, "warning", true)
	counter("error_log_entries", r.ErrorLogEntries, logs, "warning", false)
	counter("reallocated_sectors", r.ReallocatedSectors, reallocated, "warning", true)
	counter("pending_sectors", r.PendingSectors, pending, "warning", true)
	counter("uncorrectable_sectors", r.UncorrectableSectors, uncorrectable, "critical", true)
	return out, covered
}

func driveEvidenceAvailable(r drivehealth.Reading) bool {
	if len(r.Missing) > 0 {
		return false
	}
	switch r.Protocol {
	case "NVMe":
		return r.CriticalWarning != nil && r.PercentageUsed != nil && r.AvailableSpare != nil && r.SpareThreshold != nil && r.MediaErrors != nil && r.ErrorLogEntries != nil && r.TemperatureCelsius != nil
	case "ATA":
		return r.SmartPassed != nil && r.SelfTestFailed != nil && r.TemperatureCelsius != nil
	case "SCSI":
		return r.SmartPassed != nil && r.SelfTestFailed != nil && r.TemperatureCelsius != nil
	}
	return false
}
