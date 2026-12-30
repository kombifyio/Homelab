package jobs

import (
	"encoding/json"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// ApplicationSetupResultField records what a StackKits Apply reported about
// setting its applications up for the household: per workload an
// ApplicationSetup, or null for an application of a lower bootstrap level.
// The deployment's runtime summary keeps it until a later Apply reports the
// same workload again (MergeApplicationSetup).
const ApplicationSetupResultField = "application_setup"

const (
	lifecycleTiersSchema      = "stackkit.lifecycle-tiers/v1"
	applicationSettingsTarget = "personalize/application-settings"
	maxApplicationSetups      = 64
)

var applicationSetupRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ApplicationSetup is the receipt of one application. Complete is false when
// the application did not answer or did not take a setting.
type ApplicationSetup struct {
	Complete   bool                 `json:"complete"`
	Settings   []ApplicationSetting `json:"settings"`
	ReportedAt time.Time            `json:"reported_at"`
}

// ApplicationSetting is one setting of the receipt (stackkit.lifecycle-tiers/v1,
// tier2.personalization[].settings) and what became of it, never its value.
type ApplicationSetting struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// applicationSetupReport reads the receipts of one command result. It returns
// nil when the result carries no lifecycle report. Everything but the closed
// ids and states, such as the report's free text, stays behind.
func applicationSetupReport(commandResult map[string]interface{}, at time.Time) map[string]interface{} {
	lifecycle := mapFromInterface(mapFromInterface(commandResult["data"])["lifecycle"])
	if stringFromInterface(lifecycle["schemaVersion"]) != lifecycleTiersSchema {
		return nil
	}
	tier := mapFromInterface(lifecycle["tier2"])
	applications, _ := tier["applications"].([]interface{})
	receipts, _ := tier["personalization"].([]interface{})
	report := map[string]interface{}{}
	admit := func(ref string, setup interface{}) {
		if _, named := report[ref]; applicationSetupRef.MatchString(ref) && (named || len(report) < maxApplicationSetups) {
			report[ref] = setup
		}
	}
	for _, raw := range applications {
		application := mapFromInterface(raw)
		if level := stringFromInterface(application["bootstrapLevel"]); level != "" && level != "tailored" {
			admit(stringFromInterface(application["application"]), nil)
		}
	}
	for _, raw := range receipts {
		receipt := mapFromInterface(raw)
		if stringFromInterface(receipt["target"]) != applicationSettingsTarget {
			continue
		}
		status := stringFromInterface(receipt["status"])
		if status != "passed" && status != "personalization_degraded" && status != "recovery-required" {
			continue
		}
		admit(stringFromInterface(receipt["workloadRef"]), map[string]interface{}{
			"complete": status == "passed", "settings": applicationSettings(receipt["settings"]), "reported_at": at.UTC().Format(time.RFC3339),
		})
	}
	if len(report) == 0 {
		return nil
	}
	return report
}

func applicationSettings(raw interface{}) []interface{} {
	items, _ := raw.([]interface{})
	settings := make([]interface{}, 0, min(len(items), stackkitcommand.MaxTailoredSettings))
	for _, item := range items {
		setting := mapFromInterface(item)
		id, state := stringFromInterface(setting["id"]), stringFromInterface(setting["state"])
		if len(settings) < stackkitcommand.MaxTailoredSettings && stackkitcommand.ValidTailoredSetting(id, state) {
			settings = append(settings, map[string]interface{}{"id": id, "state": state})
		}
	}
	return settings
}

// MergeApplicationSetup is the record after a job: what it reported replaces
// the record of the same workloads, and every other workload keeps its own.
func MergeApplicationSetup(recorded, reported interface{}) map[string]interface{} {
	merged := map[string]interface{}{}
	for _, source := range []interface{}{recorded, reported} {
		for ref, setup := range mapFromInterface(source) {
			if setup == nil {
				delete(merged, ref)
				continue
			}
			merged[ref] = setup
		}
	}
	return merged
}

// addRolloutApplicationSetup keeps the receipts of a rollout on its job: Home's
// and, for a Modern home, those of its Cloud member.
func addRolloutApplicationSetup(job, result map[string]interface{}) {
	report := map[string]interface{}{}
	maps.Copy(report, mapFromInterface(result[ApplicationSetupResultField]))
	for ref, setup := range mapFromInterface(mapFromInterface(result[modernCloudNodeApplyField])[ApplicationSetupResultField]) {
		if report[ref] == nil {
			report[ref] = setup
		}
	}
	if len(report) > 0 {
		job[ApplicationSetupResultField] = report
	}
}

// RecordedApplicationSetups reads the record of a runtime summary. An entry it
// cannot read is left out.
func RecordedApplicationSetups(summary map[string]interface{}) map[string]ApplicationSetup {
	setups := map[string]ApplicationSetup{}
	for ref, raw := range mapFromInterface(summary[ApplicationSetupResultField]) {
		var setup ApplicationSetup
		data, err := json.Marshal(raw)
		if raw == nil || err != nil || json.Unmarshal(data, &setup) != nil || strings.TrimSpace(ref) == "" {
			continue
		}
		if setup.Settings == nil {
			setup.Settings = []ApplicationSetting{}
		}
		setups[ref] = setup
	}
	return setups
}
