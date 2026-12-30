package homeassistant

import (
	"testing"
)

// A grant stands for exactly the one target the owner confirmed in Home Assistant.
func TestLocalReadGrantCoversOnlyItsOwnTarget(t *testing.T) {
	amount := float64(128)
	grant := LocalReadGrant{TriggerEntityID: "binary_sensor.motion", AutomationEntityID: "automation.evening", DeviceEntityID: "light.lamp", State: "on", Amount: &amount}
	want := func(change func(*ExpectedEffect)) *ExpectedEffect {
		w := &ExpectedEffect{TriggerEntityID: "binary_sensor.motion", AutomationEntityID: "automation.evening", DeviceEntityID: "light.lamp", State: "on", Attributes: map[string]any{"brightness": amount}}
		change(w)
		return w
	}
	if !grant.named() || !grant.covers(want(func(*ExpectedEffect) {})) {
		t.Fatal("the confirmed target was refused")
	}
	for name, change := range map[string]func(*ExpectedEffect){
		"trigger": func(w *ExpectedEffect) { w.TriggerEntityID = "binary_sensor.door" }, "automation": func(w *ExpectedEffect) { w.AutomationEntityID = "automation.other" },
		"device": func(w *ExpectedEffect) { w.DeviceEntityID = "light.other" }, "state": func(w *ExpectedEffect) { w.State = "off" },
		"value": func(w *ExpectedEffect) { w.Attributes = map[string]any{"brightness": float64(127)} }, "no value": func(w *ExpectedEffect) { w.Attributes = nil },
	} {
		if grant.covers(want(change)) {
			t.Errorf("another %s was accepted", name)
		}
	}
	grant.DeviceEntityID = "lock.door"
	if grant.named() {
		t.Error("a device Homelab does not know as an effect was accepted")
	}
}
