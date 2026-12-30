package specv2

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// privateRemoteAccess is the kit capability of a Basement that is reached
// through its own tunnel: the applications a person uses are then served to
// that person's enrolled devices away from home, everything else stays home.
const privateRemoteAccess = "private-remote-access"

func enablesCapability(spec map[string]any, capability string) bool {
	capabilities, _ := spec["capabilities"].(map[string]any)
	enabled, _ := capabilities["enable"].([]any)
	return slices.Contains(enabled, any(capability))
}

// enableCapability adds one optional kit capability to capabilities.enable,
// keeping the seed's existing selections. The pinned CLI validates the result.
// The list is a set that StackKits keeps sorted; written in any other order, the
// setup a server holds has a spec hash this homelab does not know, and after
// one failed change no further change reaches that server.
func enableCapability(spec map[string]any, capability string) {
	capabilities, _ := spec["capabilities"].(map[string]any)
	if capabilities == nil {
		capabilities = map[string]any{"enable": []any{}, "disable": []any{}}
		spec["capabilities"] = capabilities
	}
	enabled, _ := capabilities["enable"].([]any)
	if !slices.Contains(enabled, any(capability)) {
		enabled = append(slices.Clone(enabled), capability)
	}
	capabilities["enable"] = sortedCapabilities(enabled)
}

func sortedCapabilities(enabled []any) []any {
	enabled = slices.Clone(enabled)
	slices.SortStableFunc(enabled, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	return enabled
}

// WithSortedCapabilities returns the setup with its capabilities in StackKits'
// order, so that a setup saved in another order equals the same setup.
func WithSortedCapabilities(spec map[string]any) map[string]any {
	capabilities, _ := spec["capabilities"].(map[string]any)
	enabled, _ := capabilities["enable"].([]any)
	if len(enabled) < 2 {
		return spec
	}
	out, sorted := maps.Clone(spec), maps.Clone(capabilities)
	sorted["enable"] = sortedCapabilities(enabled)
	out["capabilities"] = sorted
	return out
}

type modernPublicationsKey struct{}

// WithModernPublications marks a projection the owner's modern_homelab_founding
// flag admits Modern publications for. Without it every explicit publication
// is refused, Modern included, exactly as before the flag existed.
func WithModernPublications(ctx context.Context) context.Context {
	return context.WithValue(ctx, modernPublicationsKey{}, true)
}

func modernPublicationsAdmitted(ctx context.Context) bool {
	admitted, _ := ctx.Value(modernPublicationsKey{}).(bool)
	return admitted
}

// Reason codes of a refused Modern Homelab service publication.
const (
	PublicationRefusedServiceID       = "publication_service_id_invalid"
	PublicationRefusedNotSelected     = "publication_service_not_selected"
	PublicationRefusedContractMissing = "publication_contract_missing"
	PublicationRefusedReadOnlyFlow    = "publication_contract_read_only"
)

// PublicationProjectionError refuses one requested service publication with
// its reason code.
type PublicationProjectionError struct {
	ServiceID string
	Code      string
	Reason    string
}

func (e *PublicationProjectionError) Error() string {
	return fmt.Sprintf("specv2: public publication of %q is refused (%s): %s", e.ServiceID, e.Code, e.Reason)
}

// publicationServiceIDPattern is one DNS label: a service id becomes the
// first label of its public host name.
var publicationServiceIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// seedKitSlug is the kit a seed or a stored spec names.
func seedKitSlug(seed map[string]any) string {
	kit, _ := seed["kit"].(map[string]any)
	slug, _ := kit["slug"].(string)
	return strings.TrimSpace(slug)
}

// admitModernPublications admits an explicit public publication only where
// the pinned Modern Homelab contract already defines it: the service is a
// DNS label, a selected workload of this stack, and the release's bridge
// carries both its edge publication and an allowed Cloud-to-Home flow with
// ports and methods. Homelab never authors a publication, port or flow; what
// the contract does not provide is refused with a reason code. The admitted
// publication stays exactly as the contract states it (default closed behind
// the owner-device policy).
func admitModernPublications(spec map[string]any, intent WizardIntent) error {
	if len(intent.Access.Publications) == 0 {
		return nil
	}
	if seedKitSlug(spec) != KitSlugModern {
		return fmt.Errorf("specv2: explicit public service publication is unavailable in the pinned StackKits release")
	}
	workloads, _ := spec["workloads"].(map[string]any)
	bridge, _ := spec["bridge"].(map[string]any)
	publications, _ := bridge["publications"].([]any)
	policy, _ := bridge["policy"].(map[string]any)
	flows, _ := policy["allowedFlows"].([]any)
	for _, request := range intent.Access.Publications {
		id := request.ServiceID
		switch {
		case !publicationServiceIDPattern.MatchString(id):
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedServiceID, Reason: "a service id is one lowercase DNS label"}
		case workloads[id] == nil:
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedNotSelected, Reason: "the service is not a selected workload of this stack"}
		case !bridgeDefinesPublication(publications, id) || bridgeFlowMethods(flows, id) == nil:
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedContractMissing,
				Reason: "the pinned Modern Homelab release defines no edge publication with an allowed flow for this service"}
		case !slices.Contains(bridgeFlowMethods(flows, id), "POST"):
			// A read-only flow cannot carry a sign-in or an upload: publishing
			// it would show a page nobody can use.
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedReadOnlyFlow,
				Reason: "the pinned Modern Homelab release admits only read requests for this service, so it could not sign in or upload"}
		}
	}
	return nil
}

func bridgeDefinesPublication(publications []any, serviceID string) bool {
	for _, raw := range publications {
		if publication, ok := raw.(map[string]any); ok && publication["serviceRef"] == serviceID {
			return true
		}
	}
	return false
}

// bridgeFlowMethods returns the methods the contract admits from the Cloud
// edge to the service, nil when no flow with ports and methods exists.
func bridgeFlowMethods(flows []any, serviceID string) []string {
	var methods []string
	for _, raw := range flows {
		flow, ok := raw.(map[string]any)
		if !ok || flow["serviceRef"] != serviceID {
			continue
		}
		ports, _ := flow["ports"].([]any)
		admitted, _ := flow["methods"].([]any)
		if len(ports) == 0 {
			continue
		}
		for _, method := range admitted {
			if name, ok := method.(string); ok && name != "" {
				methods = append(methods, name)
			}
		}
	}
	return methods
}
