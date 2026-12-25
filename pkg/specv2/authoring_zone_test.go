package specv2

import "testing"

// A managed Cloud stack authors under a stand-in zone; only a route whose host
// is its own serviceRef in that zone returns to the platform address.
func TestRebaseAuthoredRoutesKeepsPlatformAddressing(t *testing.T) {
	route := func(service, host string) map[string]map[string]any {
		return map[string]map[string]any{"vault": {"vault-initial-https": map[string]any{"serviceRef": service, "host": host}}}
	}
	routes := route("vault", "vault."+authoringInstallZone)
	if err := rebaseAuthoredRoutes(routes, authoringInstallZone, platformAddressBase); err != nil {
		t.Fatalf("rebase: %v", err)
	}
	if host := routes["vault"]["vault-initial-https"].(map[string]any)["host"]; host != "vault.kombify.me" {
		t.Fatalf("host = %v, want vault.kombify.me", host)
	}
	for name, host := range map[string]string{
		"other zone":         "vault.example.com",
		"bare zone":          authoringInstallZone,
		"nested label":       "a.vault." + authoringInstallZone,
		"another service":    "id." + authoringInstallZone,
		"shared parent only": "vault.kombify.me",
	} {
		if err := rebaseAuthoredRoutes(route("vault", host), authoringInstallZone, platformAddressBase); err == nil {
			t.Errorf("%s: host %q was rebased, want refusal", name, host)
		}
	}
}

func TestBindAndSwitchPendingInstallZone(t *testing.T) {
	pending := map[string]any{
		"kit":          map[string]any{"slug": KitSlugBasement},
		"network":      map[string]any{"domain": map[string]any{"base": InstallZonePreview}},
		"capabilities": []any{"local-dns", privateRemoteAccessCapability},
		"routes": map[string]any{
			"hub": map[string]any{"host": "hub." + InstallZonePreview, "exposure": AccessModeRemotePrivate},
		},
		"access": map[string]any{
			"home-private": map[string]any{
				"privilege":              "user",
				"exposure":               AccessModeRemotePrivate,
				"authentication":         "human+device",
				"enrolledDeviceRequired": true,
			},
		},
	}

	bound, err := BindPendingInstallZone(pending, "meadow-42.kombify.me")
	if err != nil {
		t.Fatalf("BindPendingInstallZone: %v", err)
	}
	if got := domainBaseOf(bound); got != "meadow-42.kombify.me" {
		t.Fatalf("bound domain = %q, want meadow-42.kombify.me", got)
	}
	if got := bound["routes"].(map[string]any)["hub"].(map[string]any)["host"]; got != "hub.meadow-42.kombify.me" {
		t.Fatalf("bound hub host = %v, want hub.meadow-42.kombify.me", got)
	}
	// Original spec must not be mutated.
	if got := domainBaseOf(pending); got != InstallZonePreview {
		t.Fatalf("pending mutated to %q", got)
	}
	for _, invalid := range []string{"", InstallZonePreview, "lab.home", "a.b.kombify.me", "example.com"} {
		if _, err := BindPendingInstallZone(pending, invalid); err == nil {
			t.Errorf("BindPendingInstallZone(%q) succeeded, want error", invalid)
		}
	}
	if _, err := BindPendingInstallZone(bound, "other-99.kombify.me"); err == nil {
		t.Errorf("BindPendingInstallZone on already-bound spec succeeded, want error")
	}

	homeOnly, err := SwitchPendingInstallZoneToHomeOnly(pending)
	if err != nil {
		t.Fatalf("SwitchPendingInstallZoneToHomeOnly: %v", err)
	}
	if got := domainBaseOf(homeOnly); got != "lab.home" {
		t.Fatalf("homeOnly domain = %q, want lab.home", got)
	}
	if got := homeOnly["placement"].(map[string]any)["mode"]; got != "local-only" {
		t.Fatalf("homeOnly placement = %v, want local-only", got)
	}
	if got := homeOnly["routes"].(map[string]any)["hub"].(map[string]any)["host"]; got != "hub.lab.home" {
		t.Fatalf("homeOnly hub host = %v, want hub.lab.home", got)
	}
	if got := homeOnly["routes"].(map[string]any)["hub"].(map[string]any)["exposure"]; got != "local" {
		t.Fatalf("homeOnly hub exposure = %v, want local", got)
	}
	if caps := homeOnly["capabilities"].([]any); len(caps) != 1 || caps[0] != "local-dns" {
		t.Fatalf("homeOnly capabilities = %v, want [local-dns]", caps)
	}
	policy := homeOnly["access"].(map[string]any)["home-private"].(map[string]any)
	if policy["exposure"] != "local-only" || policy["authentication"] != "human" || policy["enrolledDeviceRequired"] != false {
		t.Fatalf("homeOnly policy = %v, want local-only/human/false", policy)
	}
}

// Homelab replaces a setup on a server only when it is one it saved, at the
// home's address. What StackKits itself writes there does not count as a
// change; anything somebody else wrote does.
func TestSetupOnServerIsTheSavedOne(t *testing.T) {
	policy := func(exposure, privilege string, optIn bool) map[string]any {
		return map[string]any{
			"exposure": exposure, "privilege": privilege, "authentication": "human+device", "enrolledDeviceRequired": true,
			"ownerStepUpRequired": privilege == "vault", "ownerRemoteOptIn": optIn, "appAccessAway": false,
		}
	}
	// As StackKits v0.70.2 authored a home, and as v0.70.16 leaves it.
	home := func(served bool) map[string]any {
		route, vault, enabled := "local", policy("local-only", "vault", false), []any{"internal-pki"}
		if served {
			route, vault = AccessModeRemotePrivate, policy(AccessModeRemotePrivate, "vault", true)
			enabled = append(enabled, privateRemoteAccessCapability)
		}
		return map[string]any{
			"kit":          map[string]any{"slug": KitSlugBasement},
			"network":      map[string]any{"domain": map[string]any{"base": "abc.kombify.me"}},
			"capabilities": map[string]any{"enable": enabled, "disable": []any{}},
			"access":       map[string]any{"files": policy(AccessModeRemotePrivate, "user", false), "notes": policy("local-only", "user", false), "vault": vault},
			"routes": map[string]any{
				"files": map[string]any{"host": "files.abc.kombify.me", "exposure": route, "accessPolicyRef": "files"},
				"notes": map[string]any{"host": "notes.abc.kombify.me", "exposure": "local", "accessPolicyRef": "notes"},
				"vault": map[string]any{"host": "vault.abc.kombify.me", "exposure": route, "accessPolicyRef": "vault"},
			},
		}
	}
	cloud := func(zone string) map[string]any {
		return map[string]any{
			"kit":        map[string]any{"slug": KitSlugCloud},
			"generation": map[string]any{"target": "opentofu"},
			"network":    map[string]any{"domain": map[string]any{"base": zone}},
			"routes": map[string]any{"vault": map[string]any{
				"serviceRef": "vault", "host": "vault." + zone, "exposure": "public",
				"addresses": []any{map[string]any{"host": "vault." + zone, "primary": true}, map[string]any{"host": "vault.own.example", "primary": false}},
			}},
		}
	}
	at := func(spec map[string]any, keys ...string) map[string]any {
		for _, key := range keys {
			spec = spec[key].(map[string]any)
		}
		return spec
	}
	address := func(spec map[string]any) map[string]any {
		return at(spec, "routes", "vault")["addresses"].([]any)[1].(map[string]any)
	}
	for name, test := range map[string]struct {
		saved, server map[string]any
		edit          func(saved, server map[string]any)
		same          bool
	}{
		"saved at the shared address": {cloud("kombify.me"), cloud("abc.kombify.me"), func(_, server map[string]any) { at(server, "generation")["target"] = "terramate" }, true},
		"saved at its own address":    {home(false), home(false), nil, true},
		"another address":             {cloud("xyz.kombify.me"), cloud("abc.kombify.me"), nil, false},
		"a nested zone":               {cloud("kombify.me"), cloud("a.b.kombify.me"), nil, false},
		"opened by an update":         {home(false), home(true), nil, true},
		"one application kept home": {home(false), home(true), func(_, server map[string]any) {
			at(server, "routes", "files")["exposure"] = "local"
		}, true},
		"opened against its rule": {home(false), home(true), func(_, server map[string]any) {
			at(server, "routes", "notes")["exposure"] = AccessModeRemotePrivate
		}, false},
		"opened without the capability": {home(false), home(false), func(_, server map[string]any) {
			at(server, "routes", "files")["exposure"] = AccessModeRemotePrivate
		}, false},
		"another capability": {home(false), home(true), func(_, server map[string]any) {
			enabled := at(server, "capabilities")
			enabled["enable"] = append(enabled["enable"].([]any), publicPublishCapability)
		}, false},
		"a weaker vault rule": {home(false), home(true), func(_, server map[string]any) {
			at(server, "access", "vault")["ownerStepUpRequired"] = false
		}, false},
		"a user rule opened": {home(false), home(true), func(_, server map[string]any) {
			at(server, "access", "notes")["exposure"] = AccessModeRemotePrivate
		}, false},
		"a chosen vault rule replaced": {home(false), home(true), func(saved, _ map[string]any) {
			at(saved, "access", "vault")["audience"] = "family"
		}, false},
		"remote reach refused before": {home(false), home(true), func(saved, _ map[string]any) {
			at(saved, "capabilities")["disable"] = []any{privateRemoteAccessCapability}
		}, false},
		"a Cloud home never opens": {cloud("abc.kombify.me"), cloud("abc.kombify.me"), func(_, server map[string]any) {
			server["capabilities"] = map[string]any{"enable": []any{privateRemoteAccessCapability}}
		}, false},
		"the first sign-in key": {home(false), home(false), func(_, server map[string]any) { server["identity"] = map[string]any{"signInOwnerKey": "one"} }, true},
		"another sign-in key": {home(false), home(false), func(saved, server map[string]any) {
			saved["identity"], server["identity"] = map[string]any{"signInOwnerKey": "one"}, map[string]any{"signInOwnerKey": "two"}
		}, false},
		"a lost sign-in key":        {home(false), home(false), func(saved, _ map[string]any) { saved["identity"] = map[string]any{"signInOwnerKey": "one"} }, false},
		"another further address":   {cloud("kombify.me"), cloud("abc.kombify.me"), func(_, server map[string]any) { address(server)["host"] = "vault.foreign.example" }, false},
		"an address without a host": {cloud("kombify.me"), cloud("abc.kombify.me"), func(_, server map[string]any) { delete(address(server), "host") }, false},
		"an address with more":      {cloud("kombify.me"), cloud("abc.kombify.me"), func(_, server map[string]any) { address(server)["path"] = "/x" }, false},
		"a further address too many": {home(false), home(false), func(_, server map[string]any) {
			at(server, "routes", "files")["addresses"] = []any{map[string]any{"host": "files.foreign.example", "primary": false}}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if test.edit != nil {
				test.edit(test.saved, test.server)
			}
			if same := SameSetupOnServer(SavedSetupAt(test.saved, test.server), test.server); same != test.same {
				t.Fatalf("same = %v, want %v", same, test.same)
			}
		})
	}
}
