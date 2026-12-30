package specv2

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// LocalOnlyCanonicalDomain is the canonical local-only Authority domain.
const LocalOnlyCanonicalDomain = "lab.home"

var (
	localOnlyChildZonePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.lab\.home$`)
	localOnlyDNSNamePattern   = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	localOnlyCoreHosts        = []string{"lab.home", "id.lab.home", "base.lab.home", "auth.lab.home", "ca.lab.home"}
)

// IsLocalOnlyChildZone reports whether domain is an isolated single-label
// child zone directly below lab.home (for example office.lab.home) reserved
// for a local-only joined server. Authority core hosts (id, base, auth, ca)
// are excluded so a child zone never collides with the Authority.
func IsLocalOnlyChildZone(domain string) bool {
	lower := NormalizeLocalOnlyName(domain)
	if !localOnlyChildZonePattern.MatchString(lower) {
		return false
	}
	switch strings.TrimSuffix(lower, "."+LocalOnlyCanonicalDomain) {
	case "id", "base", "auth", "ca":
		return false
	default:
		return true
	}
}

// IsLocalOnlyDomain reports whether domain is lab.home or an isolated
// single-label child zone directly below lab.home.
func IsLocalOnlyDomain(domain string) bool {
	lower := NormalizeLocalOnlyName(domain)
	return lower == LocalOnlyCanonicalDomain || IsLocalOnlyChildZone(domain)
}

// LocalOnlyChildZoneOfHost returns the isolated single-label child zone below
// lab.home that contains host (for example media.office.lab.home ->
// office.lab.home). It returns false for lab.home itself, Authority core hosts,
// reserved names outside lab.home and public domains.
func LocalOnlyChildZoneOfHost(host string) (string, bool) {
	lower := NormalizeLocalOnlyName(host)
	if len(lower) > 253 || !localOnlyDNSNamePattern.MatchString(lower) {
		return "", false
	}
	suffix := "." + LocalOnlyCanonicalDomain
	if !strings.HasSuffix(lower, suffix) {
		return "", false
	}
	prefix := strings.TrimSuffix(lower, suffix)
	labels := strings.Split(prefix, ".")
	child := labels[len(labels)-1] + suffix
	if !IsLocalOnlyChildZone(child) {
		return "", false
	}
	return child, true
}

// ValidateLocalOnlyChildHostnames admits only hostnames inside one isolated
// single-label child zone owned by the local-only lab.home Authority. It
// refuses lab.home, Authority core hosts, sibling zones, arbitrary reserved
// names and public domains, and always includes the child zone itself so the
// joining server's own core (ca.<child>, auth.<child>) stays covered.
func ValidateLocalOnlyChildHostnames(authorityDomain string, hostnames []string) (string, []string, error) {
	if NormalizeLocalOnlyName(authorityDomain) != LocalOnlyCanonicalDomain {
		return "", nil, fmt.Errorf("local-only child zones apply only under %s, not %q", LocalOnlyCanonicalDomain, authorityDomain)
	}
	if len(hostnames) == 0 {
		return "", nil, errors.New("at least one hostname inside an isolated child zone below lab.home is required")
	}
	childZone := ""
	normalized := make([]string, 0, len(hostnames)+1)
	for _, raw := range hostnames {
		host := NormalizeLocalOnlyName(raw)
		zone, ok := LocalOnlyChildZoneOfHost(host)
		if !ok {
			return "", nil, fmt.Errorf("hostname %q must lie inside one isolated child zone below %s (not %s, an Authority core host, or another reserved/public domain)", raw, LocalOnlyCanonicalDomain, LocalOnlyCanonicalDomain)
		}
		if childZone == "" {
			childZone = zone
		} else if zone != childZone {
			return "", nil, fmt.Errorf("joining server hostnames must stay inside one isolated child zone (%s), not also %s", childZone, zone)
		}
		if !slices.Contains(normalized, host) {
			normalized = append(normalized, host)
		}
	}
	if !slices.Contains(normalized, childZone) {
		normalized = append(normalized, childZone)
	}
	slices.Sort(normalized)
	return childZone, normalized, nil
}

// LocalOnlyZonesOverlap reports whether two DNS names are identical or one is
// a descendant of the other.
func LocalOnlyZonesOverlap(a, b string) bool {
	a, b = NormalizeLocalOnlyName(a), NormalizeLocalOnlyName(b)
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

// HasLocalOnlyZoneCollision reports whether candidate overlaps lab.home, any
// Authority core host, or any already occupied zone or route host in the
// homelab.
func HasLocalOnlyZoneCollision(candidate string, occupied []string) (string, bool) {
	candidate = NormalizeLocalOnlyName(candidate)
	for _, core := range localOnlyCoreHosts {
		if core == LocalOnlyCanonicalDomain {
			if candidate == LocalOnlyCanonicalDomain {
				return core, true
			}
			continue
		}
		if LocalOnlyZonesOverlap(candidate, core) {
			return core, true
		}
	}
	for _, held := range occupied {
		held = NormalizeLocalOnlyName(held)
		if held == "" || held == LocalOnlyCanonicalDomain {
			continue
		}
		if LocalOnlyZonesOverlap(candidate, held) {
			return held, true
		}
	}
	return "", false
}

// StackDomainBase returns the normalized DNS base in a stored v2 document.
func StackDomainBase(spec map[string]any) string {
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	base, _ := domain["base"].(string)
	return NormalizeLocalOnlyName(base)
}

// IsLocalChildBasement identifies a local server that needs its Authority
// join before a deployment may run.
func IsLocalChildBasement(spec map[string]any) bool {
	kit, _ := spec["kit"].(map[string]any)
	return kit["slug"] == KitSlugBasement && IsLocalOnlyChildZone(StackDomainBase(spec))
}

// CollectOccupiedStackHosts extracts a deployment's domain base and the explicit
// or service-derived route hosts and addresses from a canonical Architecture v2 StackSpec.
func CollectOccupiedStackHosts(spec map[string]any) []string {
	if spec == nil {
		return nil
	}
	hosts := []string{}
	add := func(raw string) {
		name := NormalizeLocalOnlyName(raw)
		if name != "" && !slices.Contains(hosts, name) {
			hosts = append(hosts, name)
		}
	}
	base := StackDomainBase(spec)
	add(base)
	if routes, ok := spec["routes"].(map[string]any); ok {
		for _, raw := range routes {
			route, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if host, _ := route["host"].(string); strings.TrimSpace(host) != "" {
				add(host)
			} else if service, _ := route["serviceRef"].(string); base != "" && strings.TrimSpace(service) != "" {
				add(strings.TrimSpace(service) + "." + base)
			}
			if addresses, ok := route["addresses"].([]any); ok {
				for _, addr := range addresses {
					address, _ := addr.(map[string]any)
					if host, ok := address["host"].(string); ok {
						add(host)
					}
				}
			}
		}
	}
	slices.Sort(hosts)
	return hosts
}

// DeriveLocalOnlyChildZone chooses a deterministic, collision-free isolated
// child zone (<label>.lab.home) for a second local-only server in a homelab
// owned by the lab.home Authority.
func DeriveLocalOnlyChildZone(stackName, stackID string, occupied []string) (string, error) {
	label := sanitizeLocalOnlyLabel(stackName, 48)
	if label != "" && label != "lab" {
		candidate := label + "." + LocalOnlyCanonicalDomain
		if IsLocalOnlyChildZone(candidate) {
			if _, collides := HasLocalOnlyZoneCollision(candidate, occupied); !collides {
				return candidate, nil
			}
		}
	}
	seed := strings.TrimSpace(stackID)
	if seed == "" {
		seed = strings.TrimSpace(stackName)
	}
	if seed == "" {
		return "", errors.New("a stack name or id is required to derive an isolated local-only child zone")
	}
	sum := sha256.Sum256([]byte("kombify-local-child-zone/v1\x00" + seed))
	short := hex.EncodeToString(sum[:4])
	prefix := sanitizeLocalOnlyLabel(stackName, 36)
	if prefix == "" || prefix == "lab" || prefix == "id" || prefix == "base" || prefix == "auth" || prefix == "ca" {
		prefix = "node"
	}
	candidate := prefix + "-" + short + "." + LocalOnlyCanonicalDomain
	if !IsLocalOnlyChildZone(candidate) {
		return "", fmt.Errorf("derived local-only child zone %q is invalid", candidate)
	}
	if clash, collides := HasLocalOnlyZoneCollision(candidate, occupied); collides {
		return "", fmt.Errorf("derived local-only child zone %q collides with %s", candidate, clash)
	}
	return candidate, nil
}

// RewriteLocalOnlyChildZoneSpec moves the hosts of an unbound local Basement
// under the selected child. Joining never changes the deployment identity,
// credentials, access policy, or exposure of an existing route.
func RewriteLocalOnlyChildZoneSpec(spec map[string]any, childZone, instanceID string) ([]byte, error) {
	childZone = NormalizeLocalOnlyName(childZone)
	if !IsLocalOnlyChildZone(childZone) || instanceID == "" || StackKitInstanceID(spec) != instanceID {
		return nil, errors.New("the local child zone or StackKit instance does not match the joining deployment")
	}
	if err := RequireCanonicalV2(spec); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var cloned map[string]any
	if err := json.Unmarshal(raw, &cloned); err != nil {
		return nil, err
	}
	kit, _ := cloned["kit"].(map[string]any)
	placement, _ := cloned["placement"].(map[string]any)
	network, _ := cloned["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	base, _ := domain["base"].(string)
	base = NormalizeLocalOnlyName(base)
	if kit["slug"] != KitSlugBasement || placement["mode"] != "local-only" ||
		(base != LocalOnlyCanonicalDomain && base != childZone) || domain["subdomainPrefix"] != nil {
		return nil, errors.New("joining requires an unprefixed local-only Basement on lab.home or the selected child zone")
	}
	if identity, ok := cloned["identity"].(map[string]any); cloned["identity"] != nil && (!ok || len(identity) != 0) {
		return nil, errors.New("the joining deployment already declares an independent sign-in identity")
	}
	access, ok := cloned["access"].(map[string]any)
	if !ok && cloned["access"] != nil {
		return nil, errors.New("invalid joining deployment access policies")
	}
	for _, rawPolicy := range access {
		policy, _ := rawPolicy.(map[string]any)
		if policy["exposure"] != "local-only" || policy["ownerRemoteOptIn"] == true || policy["appAccessAway"] == true {
			return nil, errors.New("a joining local deployment cannot provide remote access")
		}
	}
	routes, ok := cloned["routes"].(map[string]any)
	if !ok && cloned["routes"] != nil {
		return nil, errors.New("invalid joining deployment routes")
	}
	for _, rawRoute := range routes {
		route, _ := rawRoute.(map[string]any)
		if route["exposure"] != "local" {
			return nil, errors.New("a joining server requires local routes")
		}
		if _, present := route["host"]; present {
			if err := moveLocalRouteHost(route, base, childZone); err != nil {
				return nil, err
			}
		}
		addresses, ok := route["addresses"].([]any)
		if !ok && route["addresses"] != nil {
			return nil, errors.New("invalid joining deployment route addresses")
		}
		for _, rawAddress := range addresses {
			address, _ := rawAddress.(map[string]any)
			if err := moveLocalRouteHost(address, base, childZone); err != nil {
				return nil, err
			}
		}
	}
	domain["base"] = childZone
	return json.Marshal(cloned)
}

func moveLocalRouteHost(record map[string]any, base, childZone string) error {
	raw, _ := record["host"].(string)
	host := NormalizeLocalOnlyName(raw)
	if !localOnlyDNSNamePattern.MatchString(host) || (host != base && !strings.HasSuffix(host, "."+base)) {
		return errors.New("a joining route is outside the deployment's local zone")
	}
	if host != childZone && !strings.HasSuffix(host, "."+childZone) {
		host = strings.TrimSuffix(host, base) + childZone
	}
	if len(host) > 253 {
		return errors.New("the joined route hostname is too long")
	}
	record["host"] = host
	return nil
}

// NormalizeLocalOnlyName canonicalizes case, whitespace and a final DNS root
// dot for comparison. Callers must still validate the domain and its scope.
func NormalizeLocalOnlyName(raw string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
}

func sanitizeLocalOnlyLabel(raw string, maxLen int) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if b.Len() > 0 && !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
