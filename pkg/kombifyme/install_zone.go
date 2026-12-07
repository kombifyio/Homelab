package kombifyme

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// baseLabelPattern is one lowercase DNS label.
var baseLabelPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Zone is the DNS zone kombify.me serves every address below.
const Zone = "kombify.me"

// ErrInstallZoneUnproven reports a kombify.me answer that does not prove the
// stack's bound base: a missing identity fingerprint, a base that is not one
// label below kombify.me, or a binding other than the stack's.
var ErrInstallZoneUnproven = errors.New("kombify.me did not prove the stack's bound install zone base")

// ErrInstallZoneFlat reports a base whose routes already use the flat layout
// (<base>-<service>.kombify.me): <base>.kombify.me cannot become its install
// zone without moving those routes, so it is never chosen as an origin.
var ErrInstallZoneFlat = errors.New("kombify.me holds the stack's base in the flat address layout")

// EnsureInstallZoneBase registers the stack's bound base address with the
// platform identity and returns its install zone, <base>.kombify.me (D-72).
//
// The request is the one Guard reach and managed installs send for the same
// stack binding (homelab_name from the binding label, the platform identity's
// device fingerprint, the owner/stack binding), so kombify.me answers every
// caller with the same base: a repeat returns the existing base, and a base
// bound to anyone else is refused (binding_conflict), never handed over.
func EnsureInstallZoneBase(ctx context.Context, client *Client, address ManagedAddress, description string) (string, error) {
	if address.Label == "" || address.OwnerRef == "" || address.StackRef == "" {
		return "", ErrManagedAddressIdentity
	}
	profile, err := client.Forward(ctx, http.MethodGet, "auth/me", nil, "")
	if err != nil {
		return "", err
	}
	fingerprint := bodyString(profile, "device_fingerprint")
	if fingerprint == "" {
		return "", ErrInstallZoneUnproven
	}
	base, err := client.Forward(ctx, http.MethodPost, "subdomains/auto-register", map[string]any{
		"homelab_name": address.Label, "kind": "self-hosted", "device_fingerprint": fingerprint,
		"description": description, "binding": address.Binding(),
	}, "")
	if err != nil {
		return "", err
	}
	name := bodyString(base, "name")
	// Me derives a self-hosted base as sh-<homelab_name>-<fingerprint>; any
	// other name, including the reserved label sh, is not the stack's base.
	if bodyString(base, "id") == "" || !baseLabelPattern.MatchString(name) ||
		!strings.HasPrefix(name, "sh-"+address.Label+"-") ||
		bodyString(base, "subdomain_kind") != "base" || bodyString(base, "fqdn") != name+"."+Zone ||
		bodyString(base, "binding_owner_ref") != address.OwnerRef || bodyString(base, "binding_stack_ref") != address.StackRef {
		return "", ErrInstallZoneUnproven
	}
	// kombify.me reports the layout the base's routes already use; a base
	// without routes has none yet and takes the zone layout with its first
	// zone route.
	body, _ := base.Body.(map[string]any)
	switch layout := body["layout"]; layout {
	case nil, "zone":
	case "flat":
		return "", ErrInstallZoneFlat
	default:
		return "", ErrInstallZoneUnproven
	}
	return name + "." + Zone, nil
}

func bodyString(response *UpstreamResponse, key string) string {
	if response == nil {
		return ""
	}
	body, _ := response.Body.(map[string]any)
	value, _ := body[key].(string)
	return strings.TrimSpace(value)
}

// InstallZoneRegistrationAvailable reports whether this control plane may
// register install zones: zones are switched on (InstallZonesEnv) and the
// platform kombify.me identity is configured. Without it a run that needs a
// zone is refused for a missing domain, as before zones existed.
func InstallZoneRegistrationAvailable() bool {
	return InstallZonesEnabled() && strings.TrimSpace(DefaultConfigFromEnv().APIKey) != ""
}
