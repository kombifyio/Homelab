package specv2

import (
	"fmt"
	"regexp"
	"strings"
)

// A build-time template address is not customer intent, so a new deployment
// never inherits the seed's base: the release authors Cloud and Modern seeds
// with a placeholder because their init requires a domain. Resolve the address
// before authoring workloads so their routes use the same domain as the core.
// Joining an existing deployment preserves its already-owned address.
func projectFoundDomain(spec map[string]any, intent WizardIntent) error {
	if intent.KitAssignment.Mode != KitAssignmentFound {
		return nil
	}
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	if domain == nil {
		return fmt.Errorf("specv2: kit seed has no network domain")
	}
	requested := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(intent.DomainBase)), ".")
	if intent.KitAssignment.KitSlug == KitSlugCloud && strings.TrimSpace(intent.Server.Transport) == TransportKombifyCloud {
		if requested != "" && requested != "kombify.me" {
			return fmt.Errorf("specv2: new managed Cloud deployments require platform addressing")
		}
		domain["base"] = "kombify.me"
		return projectFoundDomainConsumers(spec, intent.KitAssignment.KitSlug, "kombify.me")
	}
	if zone := strings.TrimSpace(intent.InstallZone); zone != "" {
		// The registered install zone is the identity origin of a home reached
		// from outside without an own domain; it never replaces a given domain.
		if !RequiresInstallZone(intent) || !IsInstallZone(zone) {
			return fmt.Errorf("specv2: a kombify.me install zone applies only to a home that is reached from outside and has no domain")
		}
		requested = zone
		// The home's own tunnel serves its applications away from home as well.
		if !intent.PlatformHeldZone {
			enableCapability(spec, privateRemoteAccess)
			if intent.KitAssignment.KitSlug == KitSlugModern {
				openSeedRoutesAwayFromHome(spec)
			}
		}
	}
	localAccess := intent.Access.IsLocalOnly()
	if err := ApplySeedDeploymentDomain(spec, intent.KitAssignment.KitSlug, requested, localAccess); err != nil {
		return err
	}
	effectiveBase, _ := domain["base"].(string)
	isLocalDomain := IsLocalOnlyDomain(effectiveBase)
	if !localAccess && !isLocalDomain && intent.KitAssignment.KitSlug == KitSlugBasement && spec["dataProfile"] != "full-local" {
		if placement, ok := spec["placement"].(map[string]any); ok && placement["mode"] == "local-only" {
			delete(spec, "placement")
		}
		if access, ok := spec["access"].(map[string]any); ok {
			if homePrivate, ok := access["home-private"].(map[string]any); ok &&
				homePrivate["privilege"] == "user" && homePrivate["exposure"] == "local-only" {
				homePrivate["exposure"] = "remote-private"
				homePrivate["authentication"] = "human+device"
				homePrivate["enrolledDeviceRequired"] = true
			}
		}
	}
	return nil
}

// openSeedRoutesAwayFromHome opens the applications a Modern seed brings along
// (Photos) where their access policy already allows it. The seed keeps them at
// home because it has no tunnel; applications added later follow the same rule.
func openSeedRoutesAwayFromHome(spec map[string]any) {
	routes, _ := spec["routes"].(map[string]any)
	policies, _ := spec["access"].(map[string]any)
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		ref, _ := route["accessPolicyRef"].(string)
		policy, _ := policies[ref].(map[string]any)
		if route["exposure"] == "local" && policy["exposure"] == AccessModeRemotePrivate {
			route["exposure"] = AccessModeRemotePrivate
		}
	}
}

// ApplySeedDeploymentDomain gives a spec materialized from a kit seed its
// deployment address and rewrites the seed endpoints derived from it. It
// never keeps the seed's template address: without a domain only a local
// Basement gets its canonical LAN domain, and every other spec is refused.
func ApplySeedDeploymentDomain(spec map[string]any, kitSlug, domainBase string, localAccess bool) error {
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	if domain == nil {
		return fmt.Errorf("specv2: kit seed has no network domain")
	}
	requested := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domainBase)), ".")
	if reservedDomain(requested) {
		return fmt.Errorf("specv2: choose a usable domain; .invalid addresses cannot serve an installed StackKit")
	}
	if requested == "" {
		if kitSlug != KitSlugBasement || !localAccess {
			return fmt.Errorf("specv2: remote access is the default and requires a domain or kombify.me install zone before creating this StackKit (choose access.mode=%q explicitly for local-only lab.home)", AccessModeLocal)
		}
		// StackKits Basement's canonical LAN domain (stackfile.cue), the
		// local-only identity origin. Its internal TLS and LAN DNS owners
		// implement this path.
		requested = "lab.home"
	}
	domain["base"] = requested
	return projectFoundDomainConsumers(spec, kitSlug, requested)
}

// These concrete seed endpoints cannot be re-evaluated by CUE after authoring.
// Mirror the pinned release's initial domain projection, only for new stacks.
func projectFoundDomainConsumers(spec map[string]any, kitSlug, domainBase string) error {
	switch kitSlug {
	case KitSlugCloud:
		routes, ok := spec["routes"].(map[string]any)
		if !ok || len(routes) == 0 {
			return fmt.Errorf("specv2: Cloud seed has no service routes")
		}
		for id, raw := range routes {
			route, ok := raw.(map[string]any)
			if !ok || route == nil {
				return fmt.Errorf("specv2: Cloud route %s is not an object", id)
			}
			if route["exposure"] != "public" {
				continue
			}
			service, _ := route["serviceRef"].(string)
			if strings.TrimSpace(service) == "" {
				return fmt.Errorf("specv2: Cloud route %s has no service reference", id)
			}
			route["host"] = service + "." + domainBase
		}
	case KitSlugModern:
		// A seed may carry no publication. Each publication it carries is
		// served under its service name and must be one of its workloads.
		bridge, _ := spec["bridge"].(map[string]any)
		if bridge == nil {
			return fmt.Errorf("specv2: Modern seed has no bridge")
		}
		publications, isList := bridge["publications"].([]any)
		if bridge["publications"] != nil && !isList {
			return fmt.Errorf("specv2: Modern seed bridge publications are not a list")
		}
		workloads, _ := spec["workloads"].(map[string]any)
		for index, raw := range publications {
			publication, _ := raw.(map[string]any)
			if publication == nil {
				return fmt.Errorf("specv2: Modern seed publication %d is not an object", index)
			}
			service, _ := publication["serviceRef"].(string)
			if strings.TrimSpace(service) == "" || workloads[service] == nil {
				return fmt.Errorf("specv2: Modern seed publication %d does not publish a selected workload", index)
			}
			publication["host"] = service + "." + domainBase
		}
		if routes, ok := spec["routes"].(map[string]any); ok {
			for id, raw := range routes {
				route, ok := raw.(map[string]any)
				if !ok || route == nil {
					return fmt.Errorf("specv2: Modern route %s is not an object", id)
				}
				service, _ := route["serviceRef"].(string)
				if strings.TrimSpace(service) == "" {
					return fmt.Errorf("specv2: Modern route %s has no service reference", id)
				}
				route["host"] = service + "." + domainBase
			}
		}
	}
	return nil
}

// installZonePattern is one DNS label directly below kombify.me, the shape of
// an install zone kombify.me registers for a stack's base (D-72).
var installZonePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.kombify\.me$`)

// InstallZonePreview stands in for the install zone in a side-effect free
// preview: the reserved kombify.me label "sh" that no stack is ever given, so
// a preview never shows an address that someone could hold.
const InstallZonePreview = "sh.kombify.me"

// IsInstallZone reports whether domain is a kombify.me install zone,
// <base>.kombify.me with a single base label.
func IsInstallZone(domain string) bool {
	return installZonePattern.MatchString(domain)
}

func reservedDomain(domain string) bool {
	return domain == "invalid" || strings.HasSuffix(domain, ".invalid")
}
