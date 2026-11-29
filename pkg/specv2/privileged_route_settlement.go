package specv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The owner's two choices for a privileged access policy that a StackSpec
// stored before the owner opt-in rule keeps reachable from outside without
// that opt-in. StackKits admits only their exact settlement of such a stored
// intent; Homelab decides who may ask for it.
const (
	// PrivilegedRouteLocalOnly narrows the policy to local-only. It needs only
	// the owner's own decision.
	PrivilegedRouteLocalOnly = "local-only"

	// PrivilegedRouteKeepRemote keeps the stored exposure with the owner's
	// opt-in, enrolled-device authentication and owner step-up. Publishing an
	// administration surface needs the owner's fresh multi-factor sign-in.
	PrivilegedRouteKeepRemote = "keep-remote"
)

// privilegedAccess reports whether a policy guards a LAN-bound privilege:
// every privilege except an ordinary user route and the sign-in surface
// (StackKits foundation #AccessLANBoundPrivilegesV2).
func privilegedAccess(policy map[string]any) bool {
	privilege, _ := policy["privilege"].(string)
	return privilege != "" && privilege != "user" && privilege != "sign-in"
}

// LegacyPrivilegedPolicies returns the access policies of a committed
// StackSpec that the current contract refuses: privileged, not local-only and
// without ownerRemoteOptIn true. Sorted.
func LegacyPrivilegedPolicies(spec map[string]any) []string {
	access, _ := spec["access"].(map[string]any)
	var refs []string
	for ref, raw := range access {
		policy, _ := raw.(map[string]any)
		exposure, _ := policy["exposure"].(string)
		if !privilegedAccess(policy) || exposure == "" || exposure == "local-only" || policy["ownerRemoteOptIn"] == true {
			continue
		}
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	return refs
}

// PrivilegedRouteChoices returns the choices the StackSpec's kit admits. A
// Cloud Kit has no local network: its access policies may only be
// remote-private or public (StackKits cloud-kit reachability), so its
// administration stays remote with the owner opt-in.
func PrivilegedRouteChoices(spec map[string]any) []string {
	kit, _ := spec["kit"].(map[string]any)
	if kit["slug"] == "cloud-kit" {
		return []string{PrivilegedRouteKeepRemote}
	}
	return []string{PrivilegedRouteLocalOnly, PrivilegedRouteKeepRemote}
}

// PrivilegedRouteNotice is what a settlement changes, shown before the owner
// decides and returned with the refusal of anyone else.
type PrivilegedRouteNotice struct {
	AccessPolicyRef string `json:"access_policy_ref"`
	Choice          string `json:"choice"`

	// Routes are the routes the policy guards, with the host they answer on.
	Routes []PrivilegedRouteNoticeRoute `json:"routes"`

	// EndsOutsideReach is true when the routes stop answering from outside
	// the server's own network after the settlement.
	EndsOutsideReach bool   `json:"ends_outside_reach"`
	Summary          string `json:"summary"`
}

type PrivilegedRouteNoticeRoute struct {
	RouteRef string `json:"route_ref"`
	Host     string `json:"host,omitempty"`
}

// SettlePrivilegedRoutes returns a copy of the committed StackSpec with every
// refused privileged policy settled by the owner's choice, and the notice per
// policy. choices must name exactly the refused policies.
func SettlePrivilegedRoutes(committed map[string]any, choices map[string]string) (map[string]any, []PrivilegedRouteNotice, error) {
	refs := LegacyPrivilegedPolicies(committed)
	if len(refs) == 0 {
		return nil, nil, errors.New("the stack has no privileged access policy that needs the owner's decision")
	}
	if !slices.Equal(refs, slices.Sorted(maps.Keys(choices))) {
		return nil, nil, fmt.Errorf("a decision is needed for exactly these access policies: %s", strings.Join(refs, ", "))
	}
	candidate := cloneSpecValue(committed).(map[string]any)
	access := candidate["access"].(map[string]any)
	notices := make([]PrivilegedRouteNotice, 0, len(refs))
	for _, ref := range refs {
		policy := maps.Clone(access[ref].(map[string]any))
		choice := choices[ref]
		if !slices.Contains(PrivilegedRouteChoices(committed), choice) {
			return nil, nil, fmt.Errorf("this StackKit does not offer %q for access policy %s", choice, ref)
		}
		switch choice {
		case PrivilegedRouteLocalOnly:
			policy["exposure"] = "local-only"
			delete(policy, "ownerRemoteOptIn")
		case PrivilegedRouteKeepRemote:
			policy["ownerRemoteOptIn"] = true
			policy["authentication"] = "human+device"
			policy["enrolledDeviceRequired"] = true
			policy["ownerStepUpRequired"] = true
		default:
			return nil, nil, fmt.Errorf("unknown decision %q for access policy %s", choice, ref)
		}
		access[ref] = policy
		notices = append(notices, privilegedRouteNotice(committed, ref, choice))
	}
	return candidate, notices, nil
}

// ClassifyPrivilegedRouteSettlement reports every decision a candidate makes
// about how a privileged surface is reached, keyed by access policy, compared
// with the committed StackSpec:
//   - keep-remote for a policy whose ownerRemoteOptIn becomes true (any
//     privilege: on a sign-in policy the opt-in publishes the identity
//     administration), and for a policy with the opt-in that a new or changed
//     route now publishes;
//   - local-only for a refused legacy policy the candidate narrows.
//
// An empty result means the candidate decides nothing about privileged reach.
// It does not prove the candidate changes nothing else: StackKits refuses that
// on the node, and IsPrivilegedRouteSettlement checks it for Homelab.
func ClassifyPrivilegedRouteSettlement(committed, candidate map[string]any) map[string]string {
	committedAccess, _ := committed["access"].(map[string]any)
	candidateAccess, _ := candidate["access"].(map[string]any)
	legacy := LegacyPrivilegedPolicies(committed)
	choices := map[string]string{}
	for ref, raw := range candidateAccess {
		policy, _ := raw.(map[string]any)
		before, _ := committedAccess[ref].(map[string]any)
		if policy["ownerRemoteOptIn"] == true && (before == nil || before["ownerRemoteOptIn"] != true) {
			choices[ref] = PrivilegedRouteKeepRemote
			continue
		}
		if slices.Contains(legacy, ref) && policy["exposure"] == "local-only" {
			choices[ref] = PrivilegedRouteLocalOnly
		}
	}
	committedRoutes, _ := committed["routes"].(map[string]any)
	candidateRoutes, _ := candidate["routes"].(map[string]any)
	for routeRef, raw := range candidateRoutes {
		route, _ := raw.(map[string]any)
		ref, _ := route["accessPolicyRef"].(string)
		policy, _ := candidateAccess[ref].(map[string]any)
		if policy["ownerRemoteOptIn"] != true {
			continue
		}
		before, _ := committedRoutes[routeRef].(map[string]any)
		if before == nil || before["accessPolicyRef"] != ref || before["host"] != route["host"] || before["exposure"] != route["exposure"] {
			choices[ref] = PrivilegedRouteKeepRemote
		}
	}
	return choices
}

// PrivilegedRouteNotices returns the notice of each choice, sorted by policy.
func PrivilegedRouteNotices(committed map[string]any, choices map[string]string) []PrivilegedRouteNotice {
	notices := make([]PrivilegedRouteNotice, 0, len(choices))
	for _, ref := range slices.Sorted(maps.Keys(choices)) {
		notices = append(notices, privilegedRouteNotice(committed, ref, choices[ref]))
	}
	return notices
}

// IsPrivilegedRouteSettlement reports whether candidate is exactly the
// committed StackSpec with its refused privileged policies settled, and the
// owner's choice per policy. Any other difference is no settlement.
func IsPrivilegedRouteSettlement(committed, candidate map[string]any) (map[string]string, bool) {
	choices := ClassifyPrivilegedRouteSettlement(committed, candidate)
	if len(choices) == 0 {
		return nil, false
	}
	settled, _, err := SettlePrivilegedRoutes(committed, choices)
	if err != nil {
		return nil, false
	}
	// The node normalizes an omitted ownerRemoteOptIn to false; both spell
	// the local-only choice.
	normalized := cloneSpecValue(candidate).(map[string]any)
	access, _ := normalized["access"].(map[string]any)
	for ref, choice := range choices {
		policy, _ := access[ref].(map[string]any)
		if choice == PrivilegedRouteLocalOnly && policy["ownerRemoteOptIn"] == false {
			delete(policy, "ownerRemoteOptIn")
		}
	}
	want, wantErr := json.Marshal(settled)
	got, gotErr := json.Marshal(normalized)
	if wantErr != nil || gotErr != nil || !bytes.Equal(want, got) {
		return nil, false
	}
	return choices, true
}

func privilegedRouteNotice(committed map[string]any, ref, choice string) PrivilegedRouteNotice {
	notice := PrivilegedRouteNotice{AccessPolicyRef: ref, Choice: choice}
	routes, _ := committed["routes"].(map[string]any)
	for _, routeRef := range slices.Sorted(maps.Keys(routes)) {
		route, _ := routes[routeRef].(map[string]any)
		if route["accessPolicyRef"] != ref {
			continue
		}
		host, _ := route["host"].(string)
		notice.Routes = append(notice.Routes, PrivilegedRouteNoticeRoute{RouteRef: routeRef, Host: host})
	}
	hosts := make([]string, 0, len(notice.Routes))
	for _, route := range notice.Routes {
		if route.Host != "" {
			hosts = append(hosts, route.Host)
		}
	}
	where := "its routes"
	if len(hosts) > 0 {
		where = strings.Join(hosts, ", ")
	}
	switch choice {
	case PrivilegedRouteLocalOnly:
		notice.EndsOutsideReach = true
		notice.Summary = "Administration through " + where + " will no longer be reachable from outside the server's own network. Nothing else changes."
	default:
		notice.Summary = "Administration through " + where + " stays reachable from outside, and every sign-in there asks for an enrolled device and a fresh owner confirmation."
	}
	return notice
}

func cloneSpecValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = cloneSpecValue(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = cloneSpecValue(item)
		}
		return out
	default:
		return typed
	}
}

// PrivilegedRouteDecision is the prepared owner decision for a StackSpec
// stored before the owner opt-in rule: the refused policies and, per choice
// the kit offers, the exact settled candidate and its notices. Anyone who may
// read the stack, an agent included, can prepare it; only the owner submits
// one option through the exact rollout retry.
type PrivilegedRouteDecision struct {
	AccessPolicyRefs []string                `json:"access_policy_refs"`
	Options          []PrivilegedRouteOption `json:"options"`
}

// PrivilegedRouteOption is one choice applied to every refused policy.
type PrivilegedRouteOption struct {
	Choice        string                  `json:"choice"`
	CandidateSpec map[string]any          `json:"candidate_spec"`
	Notices       []PrivilegedRouteNotice `json:"notices"`
	// FreshSecondFactor is true when submitting it needs a multi-factor
	// sign-in from the last five minutes.
	FreshSecondFactor bool `json:"fresh_second_factor"`
}

// PreparePrivilegedRouteDecision returns the decision a committed StackSpec
// still needs, or nil when no privileged policy waits for the owner.
func PreparePrivilegedRouteDecision(committed map[string]any) *PrivilegedRouteDecision {
	refs := LegacyPrivilegedPolicies(committed)
	if len(refs) == 0 {
		return nil
	}
	decision := &PrivilegedRouteDecision{AccessPolicyRefs: refs}
	for _, choice := range PrivilegedRouteChoices(committed) {
		choices := make(map[string]string, len(refs))
		for _, ref := range refs {
			choices[ref] = choice
		}
		candidate, notices, err := SettlePrivilegedRoutes(committed, choices)
		if err != nil {
			continue
		}
		decision.Options = append(decision.Options, PrivilegedRouteOption{
			Choice: choice, CandidateSpec: candidate, Notices: notices,
			FreshSecondFactor: choice == PrivilegedRouteKeepRemote,
		})
	}
	if len(decision.Options) == 0 {
		return nil
	}
	return decision
}

// SettledPrivilegedRouteChoices returns keep-remote for every privileged
// access policy of a StackSpec that is reachable from outside with the owner
// opt-in. A replay of an approved settlement needs the same fresh second
// factor for them as the decision itself; a local-only settlement names none.
func SettledPrivilegedRouteChoices(spec map[string]any) map[string]string {
	access, _ := spec["access"].(map[string]any)
	choices := map[string]string{}
	for ref, raw := range access {
		policy, _ := raw.(map[string]any)
		exposure, _ := policy["exposure"].(string)
		if privilegedAccess(policy) && exposure != "" && exposure != "local-only" && policy["ownerRemoteOptIn"] == true {
			choices[ref] = PrivilegedRouteKeepRemote
		}
	}
	return choices
}
