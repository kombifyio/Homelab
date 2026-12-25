package specv2

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// privateRemoteAccessCapability is what StackKits adds to the setup of a home
// when its applications open away from home.
const privateRemoteAccessCapability = "private-remote-access"

// publicPublishCapability lets a home publish an application to everybody. A
// home that becomes home-only gives it up.
const publicPublishCapability = "public-publish-egress"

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

// ErrOtherHome reports that a setup a server returned is not the saved home at
// another address.
var ErrOtherHome = errors.New("the setup on the server is not the one saved here")

// SameHomeAtNewAddress checks the setup a server returned after its home
// switched between "only at home" and its own address, before it replaces the
// saved one. The home has to be the same: its identity, its kit and its sign-in
// key, which signIn names (the saved setup may lack it; the node pins it).
// Besides that only the address may differ and what follows from it: the hosts
// and the reach of its routes, who reaches an application from away, and the
// local-only placement. StackKits writes its own defaults into the setup while
// it changes it; those may be added, an application, a route, a rule or a
// capability may not. saved are the setups known to be the one stored here.
func SameHomeAtNewAddress(signIn, server map[string]any, saved ...map[string]any) error {
	key, host := signInOf(signIn)
	serverKey, serverHost := signInOf(server)
	if key == "" || serverKey != key || serverHost != host {
		return fmt.Errorf("%w: its sign-in differs", ErrOtherHome)
	}
	for _, spec := range saved {
		if id := StackKitInstanceID(spec); id == "" || id != StackKitInstanceID(server) {
			return fmt.Errorf("%w: its identity differs", ErrOtherHome)
		}
		if savedKey, _ := signInOf(spec); savedKey != "" && savedKey != key {
			return fmt.Errorf("%w: its sign-in differs", ErrOtherHome)
		}
		// A change that is taken back returns the setup as it was written before,
		// which may say less than the saved one.
		before, now := withoutAddress(spec), withoutAddress(server)
		if sameBesidesDefaults("", before, now) || sameBesidesDefaults("", now, before) {
			return nil
		}
	}
	return ErrOtherHome
}

// WithAddressOf returns the saved setup at the address the server's setup names,
// with everything that follows from the address and nothing else of it. It is
// for a saved setup that holds a change the server has not got yet: what only
// the saved one names stays at home in a home-only home.
func WithAddressOf(signIn, server, saved map[string]any) (map[string]any, error) {
	key, _ := signInOf(signIn)
	savedKey, _ := signInOf(saved)
	id := StackKitInstanceID(saved)
	if id == "" || id != StackKitInstanceID(server) || savedKey != "" && savedKey != key {
		return nil, fmt.Errorf("%w: its identity differs", ErrOtherHome)
	}
	out, _ := cloneSpecValue(saved).(map[string]any)
	at, _ := cloneSpecValue(server).(map[string]any)
	from, to := domainBaseOf(out), domainBaseOf(at)
	if from == "" || to == "" {
		return nil, fmt.Errorf("%w: it names no address", ErrOtherHome)
	}
	out["network"].(map[string]any)["domain"].(map[string]any)["base"] = to
	takeEntry(out, at, "placement")
	placement, _ := at["placement"].(map[string]any)
	homeOnly := placement["mode"] == "local-only"
	takeReachCapabilities(out, at)
	routes, _ := out["routes"].(map[string]any)
	serverRoutes, _ := at["routes"].(map[string]any)
	for ref, raw := range routes {
		route, _ := raw.(map[string]any)
		if route == nil {
			continue
		}
		if host, _ := route["host"].(string); strings.HasSuffix(host, "."+from) {
			route["host"] = strings.TrimSuffix(host, from) + to
		}
		if other, known := serverRoutes[ref].(map[string]any); known {
			takeEntry(route, other, "exposure")
		} else if homeOnly {
			route["exposure"] = "local"
		}
	}
	policies, _ := out["access"].(map[string]any)
	serverPolicies, _ := at["access"].(map[string]any)
	for ref, raw := range policies {
		policy, _ := raw.(map[string]any)
		if policy == nil {
			continue
		}
		if other, known := serverPolicies[ref].(map[string]any); known {
			for _, field := range policyReachFields {
				takeEntry(policy, other, field)
			}
			takeEntry(policy, other, "anonymousRateLimit")
		} else if homeOnly && policy["exposure"] != "local-only" {
			// As StackKits closes a policy for a home-only home.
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

func domainBaseOf(spec map[string]any) string {
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	base, _ := domain["base"].(string)
	return base
}

func takeEntry(to, from map[string]any, key string) {
	if value, ok := from[key]; ok {
		to[key] = value
	} else {
		delete(to, key)
	}
}

// takeReachCapabilities gives a setup the two capabilities of the server that
// follow from its address.
func takeReachCapabilities(to, from map[string]any) {
	reach := func(id any) bool { return id == privateRemoteAccessCapability || id == publicPublishCapability }
	capabilities, _ := to["capabilities"].(map[string]any)
	enabled, _ := capabilities["enable"].([]any)
	enabled = slices.DeleteFunc(slices.Clone(enabled), reach)
	serverCapabilities, _ := from["capabilities"].(map[string]any)
	serverEnabled, _ := serverCapabilities["enable"].([]any)
	for _, id := range serverEnabled {
		if reach(id) {
			enabled = append(enabled, id)
		}
	}
	switch {
	case capabilities != nil:
		capabilities["enable"] = enabled
	case len(enabled) != 0:
		to["capabilities"] = map[string]any{"enable": enabled}
	}
}

// signInOf is what decides the sign-in host of a home: its key, or the own
// domain its owner chose for signing in.
func signInOf(spec map[string]any) (key, host string) {
	identity, _ := spec["identity"].(map[string]any)
	key, _ = identity["signInOwnerKey"].(string)
	host, _ = identity["signInDomainOverride"].(string)
	return key, host
}

// withoutAddress leaves out what a change of the address changes. The sign-in
// key is compared on its own.
func withoutAddress(spec map[string]any) map[string]any {
	out, _ := cloneSpecValue(spec).(map[string]any)
	base := ""
	if network, _ := out["network"].(map[string]any); network != nil {
		if domain, _ := network["domain"].(map[string]any); domain != nil {
			base, _ = domain["base"].(string)
			delete(domain, "base")
		}
	}
	if placement, _ := out["placement"].(map[string]any); placement["mode"] == "local-only" {
		// The other two say the same of a local-only home.
		for key, value := range map[string]string{"mode": "local-only", "coupling": "cloudless", "exposure": "private"} {
			if placement[key] == value {
				delete(placement, key)
			}
		}
		if len(placement) == 0 {
			delete(out, "placement")
		}
	}
	if identity, _ := out["identity"].(map[string]any); identity != nil {
		if delete(identity, "signInOwnerKey"); len(identity) == 0 {
			delete(out, "identity")
		}
	}
	if capabilities, _ := out["capabilities"].(map[string]any); capabilities != nil {
		if enabled, ok := capabilities["enable"].([]any); ok {
			enabled = slices.DeleteFunc(enabled, func(id any) bool { return id == privateRemoteAccessCapability || id == publicPublishCapability })
			if capabilities["enable"] = enabled; len(enabled) == 0 {
				delete(capabilities, "enable")
			}
		}
		if len(capabilities) == 0 {
			delete(out, "capabilities")
		}
	}
	routes, _ := out["routes"].(map[string]any)
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if route == nil {
			continue
		}
		delete(route, "exposure")
		// The name of the application stays; the address behind it follows.
		if host, _ := route["host"].(string); base != "" && strings.HasSuffix(host, "."+base) {
			route["host"] = strings.TrimSuffix(host, base)
		}
	}
	policies, _ := out["access"].(map[string]any)
	for _, raw := range policies {
		policy, _ := raw.(map[string]any)
		for _, field := range policyReachFields {
			delete(policy, field)
		}
		delete(policy, "anonymousRateLimit")
	}
	return out
}

// ownerChoices are the parts of a setup whose entries somebody chose. An entry
// only the server has is a change there, not a default.
var ownerChoices = map[string]bool{
	"access": true, "addons": true, "bridge": true, "capabilities": true, "data": true, "data.bindings": true,
	"modules": true, "platformServices": true, "routes": true, "useCases": true, "workloads": true,
}

// sameBesidesDefaults reports that everything saved says stands in server too,
// and that server adds nothing somebody would have to choose.
func sameBesidesDefaults(path string, saved, server any) bool {
	switch typed := saved.(type) {
	case nil:
		return server == nil || !ownerChoices[path]
	case map[string]any:
		other, ok := server.(map[string]any)
		if !ok {
			return len(typed) == 0 && server == nil
		}
		for key, entry := range typed {
			child := strings.TrimPrefix(path+"."+key, ".")
			if child == "generation.target" {
				continue // where the server renders, not what it runs
			}
			if !sameBesidesDefaults(child, entry, other[key]) {
				return false
			}
		}
		for key, entry := range other {
			child := strings.TrimPrefix(path+"."+key, ".")
			if _, known := typed[key]; !known && (ownerChoices[path] || ownerChoices[child]) && !emptySpecValue(entry) {
				return false
			}
		}
		return true
	case []any:
		other, _ := server.([]any)
		if len(typed) != len(other) {
			return false
		}
		for index := range typed {
			if !sameBesidesDefaults(path+"[]", typed[index], other[index]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(saved, server)
}

// observabilityAgentBudgetByProfile mirrors #ModuleOTLPAgentBudgetByProfileV1
// in foundation/architecture_v2.cue so CUE-filled agentBudget defaults are
// admitted only when they match the exact governed budget for observability.profile.
var observabilityAgentBudgetByProfile = map[string]map[string]float64{
	"pi":          {"cpuMilli": 100, "memoryMiB": 128, "ephemeralMiB": 256},
	"single-node": {"cpuMilli": 200, "memoryMiB": 256, "ephemeralMiB": 512},
	"multi-node":  {"cpuMilli": 250, "memoryMiB": 384, "ephemeralMiB": 1024},
}

// SameSetupBesidesRouteAddresses reports whether candidate is the same setup
// as the node's CUE-normalized server document except for routes.*.addresses
// (which additional domains author) and identity.signInOwnerKey (which the
// node pins and Homelab preserves). Comparison is deny-by-default: only the
// exact CUE normalization outputs (profile-matched observability.agentBudget,
// access.*.ownerRemoteOptIn: false, and sorted capabilities.enable/disable)
// may differ between the raw candidate and the normalized node document. Any
// other difference or extra node-only field is refused so foreign edits on the
// node are never overwritten.
func SameSetupBesidesRouteAddresses(candidate, server map[string]any) bool {
	if candidate == nil || server == nil {
		return false
	}
	return sameBesidesRouteAddressDefaults("", stripRouteAddressesAndSignInKey(candidate), stripRouteAddressesAndSignInKey(server))
}

// SavedSetupAt returns the saved setup at the address server names, or nil when
// a rollout of saved cannot have led there. A saved setup names that address
// itself, or still the shared kombify.me: then a rollout bound it to the home's
// own zone as StackKits BindZone does, where every public route answers as its
// service.
func SavedSetupAt(saved, server map[string]any) map[string]any {
	from, to := domainBaseOf(saved), domainBaseOf(server)
	if from == "" || to == "" {
		return nil
	}
	out, _ := cloneSpecValue(saved).(map[string]any)
	if from == to {
		return out
	}
	zone, ownZone := strings.CutSuffix(to, "."+platformAddressBase)
	if from != platformAddressBase || !ownZone || zone == "" || strings.Contains(zone, ".") {
		return nil
	}
	out["network"].(map[string]any)["domain"].(map[string]any)["base"] = to
	routes, _ := out["routes"].(map[string]any)
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if route["exposure"] != "public" {
			continue
		}
		service, _ := route["serviceRef"].(string)
		route["host"] = service + "." + to
		addresses, _ := route["addresses"].([]any)
		for _, raw := range addresses {
			if address, _ := raw.(map[string]any); address["primary"] == true {
				address["host"] = route["host"]
			}
		}
	}
	return out
}

// SameSetupOnServer reports whether server holds exactly the saved setup, which
// SavedSetupAt brought to its address. Every address of every route counts, and
// so does a sign-in key the saved setup names; one it does not name is the
// server's to pin. Only what the server's own StackKits writes may differ: the
// CUE defaults of sameBesidesRouteAddressDefaults, the generation target and an
// update that opened the applications away from home (withServedAwayFromHome).
func SameSetupOnServer(saved, server map[string]any) bool {
	if saved == nil || server == nil {
		return false
	}
	key, _ := signInOf(saved)
	if serverKey, _ := signInOf(server); key != "" && key != serverKey {
		return false
	}
	mine, theirs := withServedAwayFromHome(saved, server), cloneSpecValue(server).(map[string]any)
	for _, spec := range []map[string]any{mine, theirs} {
		if generation, _ := spec["generation"].(map[string]any); generation != nil {
			delete(generation, "target")
		}
		if identity, _ := spec["identity"].(map[string]any); identity != nil {
			if delete(identity, "signInOwnerKey"); len(identity) == 0 {
				delete(spec, "identity")
			}
		}
	}
	return sameBesidesRouteAddressDefaults("", mine, theirs)
}

// withServedAwayFromHome returns the saved setup with what StackKits
// ServeAwayFromHome wrote into it on the server. That happens once, to a home
// that did not say anything about its remote reach: it gets the capability, the
// vault rule its kit wrote for a home nobody reaches becomes the one the kit
// writes today, and the home routes under an open rule answer away from home.
// What the server kept at home stays as saved, because the owner may have
// decided so there. Nothing else of a route, a rule or a capability changes.
func withServedAwayFromHome(saved, server map[string]any) map[string]any {
	out, _ := cloneSpecValue(saved).(map[string]any)
	kit, _ := out["kit"].(map[string]any)
	placement, _ := out["placement"].(map[string]any)
	capabilities, _ := out["capabilities"].(map[string]any)
	enabled, _ := capabilities["enable"].([]any)
	disabled, _ := capabilities["disable"].([]any)
	serverCapabilities, _ := server["capabilities"].(map[string]any)
	serverEnabled, _ := serverCapabilities["enable"].([]any)
	if kit["slug"] != KitSlugBasement && kit["slug"] != KitSlugModern || placement["mode"] == "local-only" ||
		slices.Contains(enabled, any(privateRemoteAccessCapability)) || slices.Contains(disabled, any(privateRemoteAccessCapability)) ||
		!slices.Contains(serverEnabled, any(privateRemoteAccessCapability)) {
		return out
	}
	if capabilities == nil {
		capabilities = map[string]any{}
		out["capabilities"] = capabilities
	}
	capabilities["enable"] = append(slices.Clone(enabled), privateRemoteAccessCapability)
	policies, _ := out["access"].(map[string]any)
	serverPolicies, _ := server["access"].(map[string]any)
	for ref, raw := range policies {
		policy, _ := raw.(map[string]any)
		held, _ := serverPolicies[ref].(map[string]any)
		if held["exposure"] == AccessModeRemotePrivate && isHomeOnlyVaultDefault(policy) {
			policies[ref] = map[string]any{
				"exposure": AccessModeRemotePrivate, "privilege": "vault", "authentication": "human+device",
				"enrolledDeviceRequired": true, "ownerStepUpRequired": true, "ownerRemoteOptIn": true, "appAccessAway": false,
			}
		}
	}
	routes, _ := out["routes"].(map[string]any)
	serverRoutes, _ := server["routes"].(map[string]any)
	for ref, raw := range routes {
		route, _ := raw.(map[string]any)
		held, _ := serverRoutes[ref].(map[string]any)
		policyRef, _ := route["accessPolicyRef"].(string)
		policy, _ := policies[policyRef].(map[string]any)
		if route["exposure"] == "local" && held["exposure"] == AccessModeRemotePrivate && policy["exposure"] == AccessModeRemotePrivate {
			route["exposure"] = AccessModeRemotePrivate
		}
	}
	return out
}

// isHomeOnlyVaultDefault reports the vault rule a kit wrote for a home nobody
// reaches from outside, with no field somebody set differently.
func isHomeOnlyVaultDefault(policy map[string]any) bool {
	written := map[string]any{
		"exposure": "local-only", "privilege": "vault", "authentication": "human+device",
		"enrolledDeviceRequired": true, "ownerStepUpRequired": true, "ownerRemoteOptIn": false, "appAccessAway": false,
	}
	for field, value := range policy {
		if expected, known := written[field]; !known || value != expected {
			return false
		}
	}
	return policy["exposure"] != nil && policy["privilege"] != nil && policy["authentication"] != nil
}

// SameDomain reports whether two setups name the same address of the home.
func SameDomain(one, other map[string]any) bool {
	base := domainBaseOf(one)
	return base != "" && base == domainBaseOf(other)
}

// SignInKeyOf is the sign-in key a setup names, or "".
func SignInKeyOf(spec map[string]any) string {
	key, _ := signInOf(spec)
	return key
}

func stripRouteAddressesAndSignInKey(spec map[string]any) map[string]any {
	out, _ := cloneSpecValue(spec).(map[string]any)
	if out == nil {
		return nil
	}
	if identity, ok := out["identity"].(map[string]any); ok && identity != nil {
		delete(identity, "signInOwnerKey")
		if len(identity) == 0 {
			delete(out, "identity")
		}
	}
	if routes, ok := out["routes"].(map[string]any); ok {
		for id, raw := range routes {
			if route, ok := raw.(map[string]any); ok && route != nil {
				delete(route, "addresses")
				routes[id] = route
			}
		}
	}
	return out
}

func sameBesidesRouteAddressDefaults(path string, candidate, server any) bool {
	switch typed := candidate.(type) {
	case nil:
		return server == nil
	case map[string]any:
		other, ok := server.(map[string]any)
		if !ok {
			return len(typed) == 0 && server == nil
		}
		for key, entry := range typed {
			child := strings.TrimPrefix(path+"."+key, ".")
			if child == "capabilities.enable" || child == "capabilities.disable" {
				if !sameSortedStringList(entry, other[key]) {
					return false
				}
				continue
			}
			if !sameBesidesRouteAddressDefaults(child, entry, other[key]) {
				return false
			}
		}
		for key, entry := range other {
			if _, known := typed[key]; known {
				continue
			}
			child := strings.TrimPrefix(path+"."+key, ".")
			switch {
			case child == "observability.agentBudget":
				profile, _ := typed["profile"].(string)
				if !matchesAgentBudgetDefault(profile, entry) {
					return false
				}
			case strings.HasPrefix(path, "access.") && key == "ownerRemoteOptIn":
				if entry != false {
					return false
				}
			case (child == "capabilities.disable" || child == "capabilities.enable") && emptySpecValue(entry):
				// CUE materializes empty disable/enable lists.
			default:
				return false
			}
		}
		return true
	case []any:
		other, ok := server.([]any)
		if !ok {
			return len(typed) == 0 && server == nil
		}
		if len(typed) != len(other) {
			return false
		}
		for index := range typed {
			if !sameBesidesRouteAddressDefaults(path+"[]", typed[index], other[index]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(candidate, server)
}

func sameSortedStringList(a, b any) bool {
	sa, okA := stringListValues(a)
	sb, okB := stringListValues(b)
	if !okA || !okB {
		return false
	}
	slices.Sort(sa)
	slices.Sort(sb)
	return slices.Equal(sa, sb)
}

func stringListValues(raw any) ([]string, bool) {
	if raw == nil {
		return nil, true
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func matchesAgentBudgetDefault(profile string, raw any) bool {
	want, ok := observabilityAgentBudgetByProfile[profile]
	if !ok {
		return false
	}
	got, ok := raw.(map[string]any)
	if !ok || len(got) != len(want) {
		return false
	}
	for key, wantVal := range want {
		val, exists := got[key]
		if !exists {
			return false
		}
		switch num := val.(type) {
		case float64:
			if num != wantVal {
				return false
			}
		case int:
			if float64(num) != wantVal {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// emptySpecValue reports a value that says nothing.
func emptySpecValue(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case map[string]any:
		return len(typed) == 0
	case []any:
		return len(typed) == 0
	}
	return false
}
