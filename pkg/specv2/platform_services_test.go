package specv2

import (
	"slices"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

func TestPlatformServiceSelection(t *testing.T) {
	catalog := stackkitrelease.UseCaseCatalog{
		PlatformCatalog: &stackkitrelease.PlatformCatalog{APIVersion: stackkitrelease.PlatformSchema, Entries: map[string]stackkitrelease.PlatformEntry{
			"dns-filter":    {Kits: []string{KitSlugBasement}, Default: stackkitrelease.PlatformOption{ID: "adguard-home", WorkloadRef: "network", Realization: "install"}},
			"reverse-proxy": {Kits: []string{KitSlugBasement}, Default: stackkitrelease.PlatformOption{ID: "traefik", Realization: "install"}, Alternatives: []stackkitrelease.PlatformOption{{ID: "caddy", Realization: "recorded"}}},
		}},
		UseCases: []stackkitrelease.UseCase{{ID: "network", Layer: "platform", DefaultAlternative: "adguard-home"}},
	}
	intent := foundIntent("platform")
	intent.PlatformServices = map[string]string{"dns-filter": "adguard-home", "reverse-proxy": "traefik"}
	if err := intent.BindPlatformWorkloads(catalog); err != nil {
		t.Fatal(err)
	}
	selection, err := GoalSelectionFromIntent(intent, catalog)
	if err != nil || !slices.Equal(selection.Goals, []string{"network"}) || selection.PlatformServices["reverse-proxy"] != "traefik" {
		t.Fatalf("platform binding: %+v, %v", selection, err)
	}
	intent.PlatformServices["reverse-proxy"] = "caddy"
	if _, err := GoalSelectionFromIntent(intent, catalog); err == nil {
		t.Fatal("accepted recorded proxy")
	}
	delete(intent.PlatformServices, "reverse-proxy")
	intent.KitAssignment.KitSlug = KitSlugCloud
	if _, err := GoalSelectionFromIntent(intent, catalog); err == nil {
		t.Fatal("accepted DNS outside kit policy")
	}
	intent.KitAssignment.KitSlug = KitSlugBasement
	catalog.UseCases = nil
	if _, err := GoalSelectionFromIntent(intent, catalog); err == nil {
		t.Fatal("accepted withheld platform workload")
	}
}

func TestPlatformReachDomain(t *testing.T) {
	catalog := stackkitrelease.UseCaseCatalog{PlatformCatalog: &stackkitrelease.PlatformCatalog{
		APIVersion: stackkitrelease.PlatformSchema,
		Entries: map[string]stackkitrelease.PlatformEntry{"remote-access": {
			Kits:             []string{KitSlugBasement, KitSlugCloud, KitSlugModern},
			EnabledByDefault: true,
			Default:          stackkitrelease.PlatformOption{ID: "kombify-me", Activation: "reach", Realization: "install"},
			Alternatives:     []stackkitrelease.PlatformOption{{ID: "cloudflare-tunnel", Activation: "reach", Realization: "install"}},
		}},
	}}
	for _, tc := range []struct {
		kit, domain, mode, option string
		allowed                   bool
	}{
		{KitSlugBasement, "", AccessModeRemotePrivate, "kombify-me", true},
		{KitSlugBasement, "", "", "kombify-me", true},
		{KitSlugBasement, "", AccessModeLocal, "kombify-me", false},
		{KitSlugModern, "", AccessModeRemotePrivate, "kombify-me", true},
		{KitSlugModern, "", AccessModeLocal, "kombify-me", false},
		{KitSlugCloud, "cloud.kombify.me", AccessModeRemotePrivate, "kombify-me", true},
		{KitSlugCloud, "cloud.example.org", AccessModeRemotePrivate, "cloudflare-tunnel", true},
		{KitSlugCloud, "cloud.example.org", AccessModeRemotePrivate, "kombify-me", false},
		{KitSlugBasement, "home.kombify.me", AccessModeRemotePrivate, "kombify-me", true},
		{KitSlugBasement, "sub.home.kombify.me", AccessModeRemotePrivate, "kombify-me", false},
		{KitSlugBasement, "kombify.me", AccessModeRemotePrivate, "cloudflare-tunnel", false},
		{KitSlugBasement, "home.local", AccessModeRemotePrivate, "cloudflare-tunnel", false},
		{KitSlugModern, "home.example.org", AccessModeRemotePrivate, "cloudflare-tunnel", true},
	} {
		intent := foundIntent("platform")
		intent.RunKind = RunKindExpansion
		intent.KitAssignment.KitSlug = tc.kit
		intent.DomainBase = tc.domain
		intent.Access.Mode = tc.mode
		intent.PlatformServices = map[string]string{"remote-access": tc.option}
		if err := intent.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := intent.BindPlatformWorkloads(catalog); (err == nil) != tc.allowed {
			t.Errorf("%s on %s/%s (mode=%q): %v", tc.option, tc.kit, tc.domain, tc.mode, err)
		}
	}
}
