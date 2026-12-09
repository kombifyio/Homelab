// Package usecaseready carries what Homelab Runtime records when a wizard run
// adds use cases, and what it announces once such a use case finished rolling
// out: the product event homelab.on_use_case_ready with the first steps the
// owner chose (StackKits catalog firstSteps).
//
// The wizard run records one Entry per added use case in the homelab intent
// document (wizard.use_case_onboarding), keyed by use-case slug. A terminal
// job observer reads it when a rollout of that kit deployment completes and
// enqueues one idempotent event per use case and run. The record installs
// nothing and grants nothing.
package usecaseready

import (
	"encoding/json"
	"sort"
	"strings"
)

const (
	// IntentKey holds the entries in the wizard section of the homelab
	// intent document.
	IntentKey = "use_case_onboarding"
	// FirstStepsKey holds the owner's chosen first-step ids per use case.
	FirstStepsKey = "use_case_first_steps"
	// EventKey is the product event key and the Autopilot product trigger
	// name (`<product>.on_<event>`).
	EventKey = "homelab.on_use_case_ready"
	// Schema versions the event payload.
	Schema = "homelab.use-case-ready/v1"
)

// FirstStep is a chosen first step as the event carries it: enough for Kubi
// and Cloud to offer it without reading the catalog again.
type FirstStep struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Agent      bool   `json:"agent"`
	Optional   bool   `json:"optional"`
	Completion string `json:"completion"`
}

// Entry is one use case a wizard run added to a kit deployment.
type Entry struct {
	RunID       string      `json:"run_id"`
	StackID     string      `json:"stack_id"`
	Title       string      `json:"title,omitempty"`
	Alternative string      `json:"alternative,omitempty"`
	FirstSteps  []FirstStep `json:"first_steps"`
	Release     string      `json:"release,omitempty"`
}

// Valid reports whether an entry can bind a rollout to an event.
func (entry Entry) Valid() bool {
	return strings.TrimSpace(entry.RunID) != "" && strings.TrimSpace(entry.StackID) != ""
}

// Entries decodes the recorded entries of a wizard section. A malformed or
// absent record yields none; it never fails the caller.
func Entries(wizard map[string]any) map[string]Entry {
	raw, ok := wizard[IntentKey]
	if !ok {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var entries map[string]Entry
	if json.Unmarshal(data, &entries) != nil {
		return nil
	}
	for slug, entry := range entries {
		if !entry.Valid() {
			delete(entries, slug)
		}
	}
	return entries
}

// Record stores entries in a wizard section, replacing the entry of each
// named use case so the latest run that added it is the one announced.
func Record(wizard map[string]any, entries map[string]Entry) {
	if len(entries) == 0 {
		return
	}
	stored, _ := wizard[IntentKey].(map[string]any)
	if stored == nil {
		stored = map[string]any{}
	}
	for slug, entry := range entries {
		if !entry.Valid() {
			continue
		}
		data, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		var value map[string]any
		if json.Unmarshal(data, &value) != nil {
			continue
		}
		stored[slug] = value
	}
	wizard[IntentKey] = stored
}

// Slugs returns the entry keys in a stable order.
func Slugs(entries map[string]Entry) []string {
	slugs := make([]string, 0, len(entries))
	for slug := range entries {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	return slugs
}
