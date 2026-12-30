package homeassistant

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

// ErrExpectedEffectUnknown refuses an owner-supplied expected effect that Home
// Assistant does not currently show with an active automation and valid device
// state.
var ErrExpectedEffectUnknown = errors.New("home Assistant no longer shows this automation or device")

// ExpectedEffectConfig is a declarative owner-confirmed target for post-update
// verification: one trigger, one automation, one device, its steady state and
// an optional single plain device value.
type ExpectedEffectConfig struct {
	TriggerEntityID    string       `json:"trigger_entity_id"`
	AutomationEntityID string       `json:"automation_entity_id"`
	DeviceEntityID     string       `json:"device_entity_id"`
	State              string       `json:"state"`
	Value              *EffectValue `json:"value,omitempty"`
}

// ExpectedEffect validates c against the closed device vocabulary and converts
// it into the runtime target checked against live states.
func (c *ExpectedEffectConfig) ExpectedEffect() (*ExpectedEffect, error) {
	if c == nil {
		return nil, nil
	}
	trigger := strings.TrimSpace(c.TriggerEntityID)
	automation := strings.TrimSpace(c.AutomationEntityID)
	device := strings.TrimSpace(c.DeviceEntityID)
	state := strings.TrimSpace(c.State)
	if trigger == "" || automation == "" || device == "" || trigger == device ||
		entityDomain(trigger) == automationDomain || entityDomain(automation) != automationDomain ||
		!effectDevices[entityDomain(device)].accepts(state, c.Value) {
		return nil, errors.New("invalid Home Assistant expected effect")
	}
	want := &ExpectedEffect{
		TriggerEntityID:    trigger,
		AutomationEntityID: automation,
		DeviceEntityID:     device,
		State:              state,
	}
	if c.Value != nil {
		want.Attributes = map[string]any{c.Value.Kind: c.Value.Amount}
	}
	return want, nil
}

func expectedEffectConfigFrom(want *ExpectedEffect) (*ExpectedEffectConfig, error) {
	if want == nil {
		return nil, nil
	}
	if len(want.Attributes) > 1 {
		return nil, errors.New("invalid Home Assistant expected effect")
	}
	cfg := &ExpectedEffectConfig{
		TriggerEntityID:    strings.TrimSpace(want.TriggerEntityID),
		AutomationEntityID: strings.TrimSpace(want.AutomationEntityID),
		DeviceEntityID:     strings.TrimSpace(want.DeviceEntityID),
		State:              strings.TrimSpace(want.State),
	}
	for kind, raw := range want.Attributes {
		amount, ok := raw.(float64)
		if !ok {
			return nil, errors.New("invalid Home Assistant expected effect")
		}
		cfg.Value = &EffectValue{Kind: kind, Amount: amount}
	}
	if _, err := cfg.ExpectedEffect(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *ExpectedEffectConfig) sameTarget(other *ExpectedEffectConfig) bool {
	if c == nil || other == nil {
		return c == other
	}
	if strings.TrimSpace(c.TriggerEntityID) != strings.TrimSpace(other.TriggerEntityID) ||
		strings.TrimSpace(c.AutomationEntityID) != strings.TrimSpace(other.AutomationEntityID) ||
		strings.TrimSpace(c.DeviceEntityID) != strings.TrimSpace(other.DeviceEntityID) ||
		strings.TrimSpace(c.State) != strings.TrimSpace(other.State) {
		return false
	}
	if c.Value == nil || other.Value == nil {
		return c.Value == other.Value
	}
	return c.Value.Kind == other.Value.Kind && c.Value.Amount == other.Value.Amount
}

func (c *ExpectedEffectConfig) confirmIn(inventory EffectInventory) (*ExpectedEffect, error) {
	want, err := c.ExpectedEffect()
	if err != nil {
		return nil, err
	}
	if _, ok := inventory.Confirm(want.TriggerEntityID, want.AutomationEntityID, want.DeviceEntityID, want.State, c.Value); !ok {
		return nil, ErrExpectedEffectUnknown
	}
	return want, nil
}

func (i EffectInventory) latestUpdated() time.Time {
	var latest time.Time
	for _, s := range i.states {
		if s.LastUpdated.After(latest) {
			latest = s.LastUpdated.UTC()
		}
	}
	return latest
}

// ObservedEffect is one automation run that Home Assistant itself still shows:
// what started it, the automation, and what it did to one device.
type ObservedEffect struct {
	Trigger, Automation, Device EffectEntity
	State                       string
	// Value is the one plain number of the device in that state, if it has one.
	Value *EffectValue
	RanAt time.Time
}

type EffectEntity struct{ EntityID, Name string }

type EffectValue struct {
	Kind   string
	Amount float64
}

// EffectInventory is one read of an adopted instance: the runs it shows and the
// entities a confirmation is held against. States are never kept.
type EffectInventory struct {
	Observed []ObservedEffect
	states   []functionalState
}

// effectDevice is what a household can recognize as the outcome on one kind of
// device: its steady states and the one number that belongs to them.
type effectDevice struct {
	states   []string
	value    string
	min, max float64
}

var effectDevices = map[string]effectDevice{
	"light":   {states: []string{"on", stateOff}, value: "brightness", min: 1, max: 255},
	"switch":  {states: []string{"on", stateOff}},
	"fan":     {states: []string{"on", stateOff}, value: "percentage", min: 1, max: 100},
	"cover":   {states: []string{"open", "closed"}, value: "current_position", min: 1, max: 100},
	"climate": {states: []string{stateOff, "heat", "cool", "heat_cool", "auto", "dry", "fan_only"}, value: "temperature", min: -50, max: 100},
}

const (
	automationDomain = "automation"
	stateOff         = "off"
)

// maxObservedEffects bounds what one read may offer.
const maxObservedEffects = 50

func entityDomain(id string) string {
	domain, _, _ := strings.Cut(id, ".")
	return domain
}

func effectEntity(s functionalState) EffectEntity {
	name, _ := s.Attributes["friendly_name"].(string)
	if name = strings.TrimSpace(name); name == "" {
		name = s.EntityID
	}
	if runes := []rune(name); len(runes) > 200 {
		name = string(runes[:200])
	}
	return EffectEntity{EntityID: s.EntityID, Name: name}
}

func (d effectDevice) accepts(state string, value *EffectValue) bool {
	if !slices.Contains(d.states, state) {
		return false
	}
	if value == nil {
		return true
	}
	return d.value != "" && value.Kind == d.value && state != stateOff && state != "closed" &&
		!math.IsNaN(value.Amount) && value.Amount >= d.min && value.Amount <= d.max
}

// observedEffects finds the runs whose three parts Home Assistant links to each
// other. A run with more than one possible trigger is left out, not guessed.
func observedEffects(states []functionalState) []ObservedEffect {
	byContext := map[string][]functionalState{}
	for _, s := range states {
		if s.Context.ID != "" {
			byContext[s.Context.ID] = append(byContext[s.Context.ID], s)
		}
	}
	found := []ObservedEffect{}
	for _, automation := range states {
		if entityDomain(automation.EntityID) != automationDomain || automation.State != "on" || automation.Context.ParentID == "" {
			continue
		}
		triggers := byContext[automation.Context.ParentID]
		if len(triggers) != 1 || entityDomain(triggers[0].EntityID) == automationDomain {
			continue
		}
		for _, device := range byContext[automation.Context.ID] {
			if effect, ok := observedEffect(triggers[0], automation, device); ok {
				found = append(found, effect)
			}
		}
	}
	slices.SortFunc(found, func(a, b ObservedEffect) int {
		return cmp.Or(b.RanAt.Compare(a.RanAt), cmp.Compare(a.Device.EntityID, b.Device.EntityID))
	})
	return found[:min(len(found), maxObservedEffects)]
}

func observedEffect(trigger, automation, device functionalState) (ObservedEffect, bool) {
	kind, known := effectDevices[entityDomain(device.EntityID)]
	ran, dated := lastTriggered(automation)
	if !known || !dated || !ranInOrder(trigger, automation, device, ran) || !kind.accepts(device.State, nil) {
		return ObservedEffect{}, false
	}
	effect := ObservedEffect{Trigger: effectEntity(trigger), Automation: effectEntity(automation), Device: effectEntity(device), State: device.State, RanAt: ran.UTC()}
	if amount, ok := device.Attributes[kind.value].(float64); ok {
		if value := (&EffectValue{Kind: kind.value, Amount: amount}); kind.accepts(device.State, value) {
			effect.Value = value
		}
	}
	return effect, true
}

// Confirm holds a named target against the entities that exist now and returns
// it under the names they carry. It proves nothing about the installation.
func (i EffectInventory) Confirm(trigger, automation, device, state string, value *EffectValue) (ObservedEffect, bool) {
	found := map[string]functionalState{}
	for _, s := range i.states {
		found[s.EntityID] = s
	}
	t, a, d := found[trigger], found[automation], found[device]
	if t.EntityID == "" || a.EntityID == "" || d.EntityID == "" || trigger == device ||
		entityDomain(trigger) == automationDomain || entityDomain(automation) != automationDomain || a.State != "on" ||
		!effectDevices[entityDomain(device)].accepts(state, value) {
		return ObservedEffect{}, false
	}
	return ObservedEffect{Trigger: effectEntity(t), Automation: effectEntity(a), Device: effectEntity(d), State: state, Value: value}, true
}

// ReadAdoptedTargetEffects reads once which runs the adopted instance shows. It
// uses the same connection and the same two reads as the functional check, and
// its result is passed only when the instance could be read.
func (s *EnrollmentStore) ReadAdoptedTargetEffects(ctx context.Context, target AdoptedTarget, opts FunctionalCheckOptions) (EffectInventory, FunctionalCheckResult) {
	var inventory EffectInventory
	result := s.readAdoptedTarget(ctx, target, opts, func(ctx context.Context, client *Client) FunctionalCheckResult {
		read, failure := client.Effects(ctx)
		if failure != nil {
			return *failure
		}
		inventory = read
		return FunctionalCheckResult{Status: FunctionalCheckPassed, Classification: FunctionalCheckClassPassed}
	})
	return inventory, result
}

// Effects reads the inventory of this one instance.
func (c *Client) Effects(ctx context.Context) (EffectInventory, *FunctionalCheckResult) {
	version, state, failure := c.checkFunctionalConfig(ctx)
	if failure != nil {
		return EffectInventory{}, failure
	}
	states, failure := c.checkFunctionalStates(ctx, version, state)
	if failure != nil {
		return EffectInventory{}, failure
	}
	return EffectInventory{Observed: observedEffects(states), states: states}, nil
}
