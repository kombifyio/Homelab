package specv2

import (
	"fmt"
	"strings"
)

// BindPendingInstallZone binds a Basement Kit StackSpec that was projected with
// InstallZonePreview (for a Proxmox VE guest created by the run itself before
// the guest could ask for its own kombify.me address) onto the real confirmed
// <base>.kombify.me address once the owner confirmed it.
func BindPendingInstallZone(saved map[string]any, confirmedDomain string) (map[string]any, error) {
	if saved == nil {
		return nil, fmt.Errorf("specv2: pending stack spec is required")
	}
	if domainBaseOf(saved) != InstallZonePreview {
		return nil, fmt.Errorf("specv2: stack spec is not awaiting a confirmed kombify.me address")
	}
	domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(confirmedDomain)), ".")
	if !IsInstallZone(domain) || domain == InstallZonePreview {
		return nil, fmt.Errorf("specv2: confirmed address %q is not a usable kombify.me install zone", confirmedDomain)
	}
	out, _ := cloneSpecValue(saved).(map[string]any)
	out["network"].(map[string]any)["domain"].(map[string]any)["base"] = domain
	if routes, ok := out["routes"].(map[string]any); ok {
		for _, raw := range routes {
			route, _ := raw.(map[string]any)
			if route == nil {
				continue
			}
			host, _ := route["host"].(string)
			switch {
			case host == InstallZonePreview:
				route["host"] = domain
			case strings.HasSuffix(host, "."+InstallZonePreview):
				route["host"] = strings.TrimSuffix(host, InstallZonePreview) + domain
			}
		}
	}
	return out, nil
}

// SwitchPendingInstallZoneToHomeOnly turns a Basement Kit StackSpec awaiting a
// kombify.me confirmation (InstallZonePreview) into a home-only lab.home spec
// when the owner decides to stay at home only.
func SwitchPendingInstallZoneToHomeOnly(saved map[string]any) (map[string]any, error) {
	if saved == nil {
		return nil, fmt.Errorf("specv2: pending stack spec is required")
	}
	if domainBaseOf(saved) != InstallZonePreview {
		return nil, fmt.Errorf("specv2: stack spec is not awaiting a confirmed kombify.me address")
	}
	out, _ := cloneSpecValue(saved).(map[string]any)
	out["network"].(map[string]any)["domain"].(map[string]any)["base"] = "lab.home"
	out["placement"] = map[string]any{"mode": "local-only"}

	if rawCaps, ok := out["capabilities"].([]any); ok {
		kept := make([]any, 0, len(rawCaps))
		for _, item := range rawCaps {
			if item == privateRemoteAccessCapability || item == publicPublishCapability {
				continue
			}
			kept = append(kept, item)
		}
		out["capabilities"] = kept
	}
	if ps, ok := out["platformServices"].(map[string]any); ok {
		for id, value := range ps {
			if value == "kombify-me" {
				delete(ps, id)
			}
		}
		if len(ps) == 0 {
			delete(out, "platformServices")
		}
	}
	if routes, ok := out["routes"].(map[string]any); ok {
		for _, raw := range routes {
			route, _ := raw.(map[string]any)
			if route == nil {
				continue
			}
			host, _ := route["host"].(string)
			switch {
			case host == InstallZonePreview:
				route["host"] = "lab.home"
			case strings.HasSuffix(host, "."+InstallZonePreview):
				route["host"] = strings.TrimSuffix(host, InstallZonePreview) + "lab.home"
			}
			route["exposure"] = "local"
		}
	}
	if policies, ok := out["access"].(map[string]any); ok {
		for _, raw := range policies {
			policy, _ := raw.(map[string]any)
			if policy == nil || policy["exposure"] == "local-only" {
				continue
			}
			policy["exposure"] = "local-only"
			delete(policy, "ownerRemoteOptIn")
			delete(policy, "appAccessAway")
			delete(policy, "anonymousRateLimit")
			if policy["privilege"] == "user" && policy["authentication"] == "human+device" {
				policy["authentication"], policy["enrolledDeviceRequired"] = "human", false
			}
		}
	}
	return out, nil
}
