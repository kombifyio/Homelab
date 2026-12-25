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
