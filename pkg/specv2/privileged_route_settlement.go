package specv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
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

// LegacyPrivilegedPolicies returns the access policies of a committed
// StackSpec that the current contract refuses. Sorted.
func LegacyPrivilegedPolicies(spec map[string]any) []string {
	return controlplane.RefusedPrivilegedPolicies(spec)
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
// policy. choices must name exactly the refused policies. The release that
// brought the opt-in also retired access.<policy>.lanStepDown: a StackSpec
// that still stores it is refused whatever its value, so the settlement drops
// it from every policy.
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
	for _, raw := range access {
		if policy, ok := raw.(map[string]any); ok {
			delete(policy, retiredLANStepDownField)
		}
	}
	return candidate, notices, nil
}

// ClassifyPrivilegedRouteSettlement reports the decisions a candidate makes
// about how administration is reached: for each refused legacy policy of the
// committed StackSpec keep-remote when the candidate opts it in and local-only
// when it narrows it, and keep-remote for administration the owner keeps
// local-only and the candidate opens to the outside.
//
// Nothing else is a decision. Administration, the password vault and every
// other application answer at home and away under the same rules
// (D-2026-12-24-13), so adding one, or an opt-in the kit writes, asks nobody.
//
// An empty result means the candidate decides nothing about privileged reach.
// It does not prove the candidate changes nothing else: StackKits refuses that
// on the node, and IsPrivilegedRouteSettlement checks it for Homelab.
func ClassifyPrivilegedRouteSettlement(committed, candidate map[string]any) map[string]string {
	candidateAccess, _ := candidate["access"].(map[string]any)
	choices := map[string]string{}
	for _, ref := range LegacyPrivilegedPolicies(committed) {
		policy, _ := candidateAccess[ref].(map[string]any)
		switch {
		case policy["ownerRemoteOptIn"] == true:
			choices[ref] = PrivilegedRouteKeepRemote
		case policy["exposure"] == "local-only":
			choices[ref] = PrivilegedRouteLocalOnly
		}
	}
	committedAccess, _ := committed["access"].(map[string]any)
	opens := func(before, after string) {
		stored, _ := committedAccess[before].(map[string]any)
		policy, exists := candidateAccess[after].(map[string]any)
		if stored["exposure"] == "local-only" && administrationPrivilege(stored["privilege"]) && exists && policy["exposure"] != "local-only" {
			choices[after] = PrivilegedRouteKeepRemote
		}
	}
	for ref := range committedAccess {
		opens(ref, ref)
	}
	// Administration on the same host opens in the same way, whatever its route
	// and policy are called now.
	committedRoutes, _ := committed["routes"].(map[string]any)
	candidateRoutes, _ := candidate["routes"].(map[string]any)
	for routeRef, raw := range committedRoutes {
		before, _ := raw.(map[string]any)
		beforeRef, _ := before["accessPolicyRef"].(string)
		for candidateRef, raw := range candidateRoutes {
			after, _ := raw.(map[string]any)
			afterRef, _ := after["accessPolicyRef"].(string)
			policy, _ := candidateAccess[afterRef].(map[string]any)
			host, _ := before["host"].(string)
			if candidateRef == routeRef || host != "" && after["host"] == host && administrationPrivilege(policy["privilege"]) {
				opens(beforeRef, afterRef)
			}
		}
	}
	return choices
}

// administrationPrivilege names the privileges of an administration surface.
// The password vault is a person's own application.
func administrationPrivilege(privilege any) bool {
	return privilege == "admin" || privilege == "identity" || privilege == "secrets" || privilege == "recovery"
}

// PrivilegedRouteNotices returns the notice of each choice, sorted by policy,
// with the routes spec has on it.
func PrivilegedRouteNotices(spec map[string]any, choices map[string]string) []PrivilegedRouteNotice {
	notices := make([]PrivilegedRouteNotice, 0, len(choices))
	for _, ref := range slices.Sorted(maps.Keys(choices)) {
		notices = append(notices, privilegedRouteNotice(spec, ref, choices[ref]))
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
		notice.Summary = "Administration through " + where + " is reachable from outside, and every sign-in there asks for an enrolled device and a fresh owner confirmation."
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
	AccessPolicyRefs []string `json:"access_policy_refs"`
	// RefusedFields names every stored setting the current release does not
	// accept, for example access.cloud-public-admin.exposure. Sorted.
	RefusedFields []string                `json:"refused_fields"`
	Options       []PrivilegedRouteOption `json:"options"`
	// Attempt is set once a choice was sent to the server and the server has
	// not applied it yet: "running" while its rollout can still finish, else
	// "failed". After a failed one the choice can be repeated or changed.
	Attempt string `json:"attempt,omitempty"`
}

const (
	PrivilegedRouteAttemptRunning = "running"
	PrivilegedRouteAttemptFailed  = "failed"
)

// WithAttempt returns the decision with the state of the choice already sent.
// The release confirmed that choice when it was sent, so it can be repeated.
func (d *PrivilegedRouteDecision) WithAttempt(attempt string, sent map[string]any) *PrivilegedRouteDecision {
	if d == nil {
		return nil
	}
	copied := *d
	copied.Attempt = attempt
	chosen, known := d.PreparedOption(sent)
	if !known {
		return &copied
	}
	return copied.withCorrection(CorrectionReady, func(option PrivilegedRouteOption) bool { return option.Choice == chosen.Choice })
}

// PrivilegedRouteOption is one choice applied to every refused policy.
type PrivilegedRouteOption struct {
	Choice        string                  `json:"choice"`
	CandidateSpec map[string]any          `json:"candidate_spec"`
	Notices       []PrivilegedRouteNotice `json:"notices"`
	// FreshSecondFactor is true when submitting it needs a multi-factor
	// sign-in from the last five minutes.
	FreshSecondFactor bool `json:"fresh_second_factor"`
	// Changes lists each setting the candidate corrects, with its stored and
	// its proposed value.
	Changes []StackSpecFieldChange `json:"changes"`
	// Correction tells whether the pinned StackKits release replaces the
	// stored StackSpec with this candidate: one of the Correction values.
	Correction string `json:"correction"`
}

// PreparePrivilegedRouteDecision returns the decision a committed StackSpec
// still needs, or nil when no privileged policy waits for the owner.
func PreparePrivilegedRouteDecision(committed map[string]any) *PrivilegedRouteDecision {
	refs := LegacyPrivilegedPolicies(committed)
	if len(refs) == 0 {
		return nil
	}
	decision := &PrivilegedRouteDecision{AccessPolicyRefs: refs, RefusedFields: refusedStackSpecFields(committed, refs)}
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
			Changes:           stackSpecFieldChanges(committed, candidate),
			Correction:        CorrectionUnverified,
		})
	}
	if len(decision.Options) == 0 {
		return nil
	}
	return decision
}
