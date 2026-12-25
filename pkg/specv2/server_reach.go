package specv2

import (
	"reflect"
	"slices"
)

// privateRemoteAccessCapability is what StackKits adds to the setup of a home
// when its applications open away from home.
const privateRemoteAccessCapability = "private-remote-access"

// policyReachFields are the fields of an access policy that change when its
// applications open away from home or are set back to the home network.
var policyReachFields = []string{
	"exposure", "authentication", "enrolledDeviceRequired", "ownerStepUpRequired", "ownerRemoteOptIn", "appAccessAway",
}

// MatchesServer reports whether the setup saved here is the one the server
// holds. Where the applications answer is not compared: a StackKits update
// opens them away from home on the server, and the owner may set one back
// there. Homelab then takes the server's setup over, because every change is
// authored from it and its result is what gets saved. Public exposure, the
// audience and every other setting still have to be equal.
func MatchesServer(saved, server map[string]any) bool {
	if reflect.DeepEqual(saved, server) {
		return true
	}
	return reflect.DeepEqual(withoutPrivateReach(saved), withoutPrivateReach(server))
}

func withoutPrivateReach(spec map[string]any) map[string]any {
	out, _ := cloneSpecValue(spec).(map[string]any)
	if capabilities, ok := out["capabilities"].(map[string]any); ok {
		if enabled, ok := capabilities["enable"].([]any); ok {
			enabled = slices.DeleteFunc(enabled, func(id any) bool { return id == privateRemoteAccessCapability })
			if capabilities["enable"] = enabled; len(enabled) == 0 {
				delete(capabilities, "enable")
			}
		}
	}
	routes, _ := out["routes"].(map[string]any)
	for _, raw := range routes {
		if route, _ := raw.(map[string]any); route["exposure"] == "local" || route["exposure"] == AccessModeRemotePrivate {
			delete(route, "exposure")
		}
	}
	policies, _ := out["access"].(map[string]any)
	for _, raw := range policies {
		policy, _ := raw.(map[string]any)
		if policy["exposure"] != "local-only" && policy["exposure"] != AccessModeRemotePrivate {
			continue
		}
		for _, field := range policyReachFields {
			delete(policy, field)
		}
	}
	return out
}
