package specv2

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCLIValidatorMigratesAdminConsolePoliciesThroughPinnedAuthority(t *testing.T) {
	stored := map[string]any{
		"apiVersion": NativeSpecAPIVersion,
		"kind":       "StackSpec",
		"metadata":   map[string]any{"name": "homelab"},
		"kit":        map[string]any{"slug": KitSlugBasement},
		"access": map[string]any{
			"marketplace-initial-access": map[string]any{
				"exposure": "local-only", "privilege": "user", "authentication": "human+device",
				"enrolledDeviceRequired": true,
			},
		},
	}
	migrated := map[string]any{
		"apiVersion": NativeSpecAPIVersion,
		"kind":       "StackSpec",
		"metadata":   map[string]any{"name": "homelab"},
		"kit":        map[string]any{"slug": KitSlugBasement},
		"access": map[string]any{
			"marketplace-initial-access": map[string]any{
				"exposure": "local-only", "privilege": "admin", "authentication": "human+device",
				"enrolledDeviceRequired": true, "ownerStepUpRequired": true, "ownerRemoteOptIn": false,
			},
		},
	}
	var migrationCalls, validationCalls int
	validator := &CLIValidator{
		Binary: "pinned-stackkit", Timeout: time.Second,
		commandRunner: func(_ context.Context, binary string, args []string, workDir string) ([]byte, error) {
			if binary != "pinned-stackkit" {
				t.Fatalf("migration escaped pinned binary: %q", binary)
			}
			if migrationCommand(args) {
				migrationCalls++
				hasFlag := false
				for _, arg := range args {
					if arg == "--admin-console-policies" {
						hasFlag = true
					}
				}
				if !hasFlag {
					t.Fatalf("expected --admin-console-policies in args: %v", args)
				}
				envelope := map[string]any{
					"apiVersion": adminConsolePolicyMigrationAPIVersion,
					"kind":       adminConsolePolicyMigrationKind,
					"status":     adminConsolePolicyMigrationMigrated,
					"source":     map[string]any{"ref": "stored-stack-spec.json", "sha256": "sha256:fixture", "unknownV1Fields": []any{}},
					"migratedPolicies": []any{map[string]any{
						"routeRef": "marketplace-initial-https", "moduleRef": "stackkits-marketplace-coolify-runtime",
						"serviceRef": "marketplace", "policyRef": "marketplace-initial-access",
						"previousPrivilege": "user", "newPrivilege": "admin",
					}},
					"canonicalStackSpec":       migrated,
					"canonicalStackSpecSHA256": "sha256:migrated",
					"inPlace":                  false,
					"nextSteps":                []any{"stackkit generate", "stackkit plan", "stackkit apply"},
				}
				writeJSONFixture(t, filepath.Join(workDir, "admin-console-policy-result.json"), envelope)
				writeJSONFixture(t, filepath.Join(workDir, "migrated-stack-spec-v2.json"), migrated)
				return nil, nil
			}
			validationCalls++
			return nil, nil
		},
	}
	var migrator SpecMigrator = validator
	result, err := migrator.MigrateAdminConsolePolicies(t.Context(), stored)
	if err != nil {
		t.Fatalf("MigrateAdminConsolePolicies: %v", err)
	}
	if !result.Migrated() || len(result.MigratedPolicies) != 1 || result.MigratedPolicies[0].NewPrivilege != "admin" || migrationCalls != 1 || validationCalls != 1 {
		t.Fatalf("unexpected admin-console migration result: result=%#v migration=%d validation=%d", result, migrationCalls, validationCalls)
	}
}

func migrationCommand(args []string) bool {
	for _, arg := range args {
		if arg == "migrate" {
			return true
		}
	}
	return false
}

func writeJSONFixture(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal migration fixture: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write migration fixture: %v", err)
	}
}

func legacyBasementV2Alpha1Spec() map[string]any {
	return map[string]any{
		"apiVersion": SpecAPIVersion,
		"kind":       "StackSpec",
		"metadata":   map[string]any{"name": "family-home"},
		"source":     map[string]any{"kind": "native-v2"},
		"kit":        map[string]any{"slug": KitSlugBasement},
		"install": map[string]any{
			"mode":           "bootstrapped",
			"runtime":        "docker",
			"computeTier":    "standard",
			"bootstrapLevel": "tailored",
			"platform": map[string]any{
				"management":      "selected-provider",
				"providerRef":     sharedWorkloadRuntimeContractProvider,
				"fallbackAllowed": false,
				"setupPolicy":     map[string]any{"platform": "automatic"},
			},
		},
		"sites": []any{
			map[string]any{"id": "home", "kind": "home", "failureDomain": "house-a"},
		},
		"nodes": []any{
			map[string]any{
				"id": "main", "siteRef": "home", "roles": []any{"controller", "worker"},
				"hardware": map[string]any{"arch": "amd64", "profile": "standard"},
				"enabled":  true,
			},
		},
		"controlPlane": map[string]any{"mode": "single", "authoritySiteRef": "home", "members": []any{"main"}},
		"capabilities": map[string]any{"enable": []any{}, "disable": []any{}},
		"network":      map[string]any{"mode": "private", "domain": map[string]any{"base": "lab.home"}},
		"data":         map[string]any{"defaultAuthority": "home"},
	}
}

func TestMigrateV2Alpha1ToV2Alpha2CoversAllFourLegacyCases(t *testing.T) {
	t.Run("standalone basement without optional apps (no-add-app home)", func(t *testing.T) {
		input := legacyBasementV2Alpha1Spec()
		snapshot, _ := json.Marshal(input)

		got, err := MigrateV2Alpha1ToV2Alpha2(input)
		if err != nil {
			t.Fatalf("MigrateV2Alpha1ToV2Alpha2: %v", err)
		}
		afterInput, _ := json.Marshal(input)
		if string(snapshot) != string(afterInput) {
			t.Fatal("MigrateV2Alpha1ToV2Alpha2 mutated caller input map")
		}
		// Existing v2alpha1 reading must stay intact.
		if err := RequireCanonicalV2(input); err != nil {
			t.Fatalf("v2alpha1 RequireCanonicalV2 regressed: %v", err)
		}
		if err := RequireCanonicalV2(got); err != nil {
			t.Fatalf("migrated v2alpha2 failed RequireCanonicalV2: %v", err)
		}
		if got["apiVersion"] != NativeSpecAPIVersion || !NeedsV2Alpha2Migration(input) || NeedsV2Alpha2Migration(got) {
			t.Fatalf("unexpected apiVersion or NeedsV2Alpha2Migration state: %v", got["apiVersion"])
		}
		install := got["install"].(map[string]any)
		if _, hasTier := install["computeTier"]; hasTier {
			t.Fatalf("computeTier not removed: %#v", install)
		}
		platform := install["platform"].(map[string]any)
		if platform["management"] != "standalone" || platform["providerRef"] != nil {
			t.Fatalf("expected standalone platform without shared runtime placeholder, got %#v", platform)
		}
		workloads := got["workloads"].(map[string]any)
		if workloads["basement-core"].(map[string]any)["alternative"] != "standalone-compose" {
			t.Fatalf("basement-core not materialized: %#v", workloads)
		}
		modules := got["modules"].(map[string]any)
		if modules["stackkits-basement-core-lite-runtime"].(map[string]any)["computeProfile"] != "standard" {
			t.Fatalf("basement-core module profile missing: %#v", modules)
		}
		// Idempotent round-trip on already-migrated v2alpha2 spec.
		again, err := MigrateV2Alpha1ToV2Alpha2(got)
		if err != nil {
			t.Fatalf("idempotent re-migration failed: %v", err)
		}
		firstJSON, _ := json.Marshal(got)
		secondJSON, _ := json.Marshal(again)
		if string(firstJSON) != string(secondJSON) {
			t.Fatalf("idempotent re-migration changed output:\nfirst=%s\nsecond=%s", firstJSON, secondJSON)
		}
	})

	t.Run("basement low computeTier substitutes immich to immich-lite", func(t *testing.T) {
		input := legacyBasementV2Alpha1Spec()
		input["install"].(map[string]any)["computeTier"] = "low"
		input["workloads"] = map[string]any{
			"photos": map[string]any{
				"alternative": "immich",
				"placement":   map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{"main"}},
				"secretRefs":  map[string]any{"database-password": "secret://workloads/photos/database-password"},
			},
		}
		got, err := MigrateV2Alpha1ToV2Alpha2(input)
		if err != nil {
			t.Fatalf("MigrateV2Alpha1ToV2Alpha2 low tier: %v", err)
		}
		photos := got["workloads"].(map[string]any)["photos"].(map[string]any)
		if photos["alternative"] != "immich-lite" {
			t.Fatalf("expected immich-lite substitution, got %#v", photos)
		}
		modules := got["modules"].(map[string]any)
		if modules["stackkits-immich-lite-runtime"].(map[string]any)["computeProfile"] != "low" ||
			modules["stackkits-basement-core-lite-runtime"].(map[string]any)["computeProfile"] != "low" {
			t.Fatalf("expected low computeProfiles, got %#v", modules)
		}
	})

	t.Run("cloud-kit standalone without optional apps", func(t *testing.T) {
		input := map[string]any{
			"apiVersion": SpecAPIVersion,
			"kind":       "StackSpec",
			"metadata":   map[string]any{"name": "public-edge"},
			"kit":        map[string]any{"slug": KitSlugCloud},
			"install": map[string]any{
				"mode": "bootstrapped", "runtime": "docker", "bootstrapLevel": "tailored",
				"platform": map[string]any{"management": "standalone", "fallbackAllowed": false},
			},
			"sites": []any{map[string]any{"id": "cloud-eu", "kind": "cloud"}},
			"nodes": []any{map[string]any{"id": "cloud-main", "siteRef": "cloud-eu", "roles": []any{"controller", "worker", "edge"}}},
		}
		got, err := MigrateV2Alpha1ToV2Alpha2(input)
		if err != nil {
			t.Fatalf("cloud-kit migration: %v", err)
		}
		workloads := got["workloads"].(map[string]any)
		core := workloads["cloud-core"].(map[string]any)
		if core["alternative"] != "standalone-compose" {
			t.Fatalf("unexpected cloud-core: %#v", core)
		}
		modules := got["modules"].(map[string]any)
		if modules["stackkits-cloud-core-standalone-runtime"].(map[string]any)["computeProfile"] != "standard" {
			t.Fatalf("missing cloud-core computeProfile: %#v", modules)
		}
	})

	t.Run("multi-server Modern Homelab preserves sites, nodes, placements, and platform modules", func(t *testing.T) {
		input := map[string]any{
			"apiVersion": SpecAPIVersion,
			"kind":       "StackSpec",
			"metadata":   map[string]any{"name": "family-hybrid"},
			"kit":        map[string]any{"slug": KitSlugModern},
			"install": map[string]any{
				"mode": "advanced", "runtime": "docker", "bootstrapLevel": "tailored",
				"platform": map[string]any{"management": "selected-provider", "fallbackAllowed": false},
			},
			"sites": []any{
				map[string]any{"id": "home", "kind": "home", "failureDomain": "house-a"},
				map[string]any{"id": "edge", "kind": "cloud", "failureDomain": "eu-central-1a"},
			},
			"nodes": []any{
				map[string]any{"id": "home-main", "siteRef": "home", "roles": []any{"controller", "worker", "storage"}},
				map[string]any{"id": "home-standby", "siteRef": "home", "roles": []any{"controller", "worker", "storage"}},
				map[string]any{"id": "cloud-edge", "siteRef": "edge", "roles": []any{"edge", "worker"}},
			},
			"controlPlane": map[string]any{"mode": "warm-standby", "authoritySiteRef": "home", "members": []any{"home-main", "home-standby"}},
			"workloads": map[string]any{
				"cloud-core": map[string]any{
					"alternative": "joined",
					"placement":   map[string]any{"siteRefs": []any{"edge"}, "nodeRefs": []any{"cloud-edge"}},
				},
				"photos": map[string]any{
					"alternative": "immich",
					"placement":   map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{"home-main"}},
					"secretRefs":  map[string]any{"database-password": "secret://workloads/photos/database-password"},
				},
			},
			"bridge": map[string]any{
				"publications": []any{map[string]any{"serviceRef": "photos", "host": "photos.example.net"}},
			},
		}
		got, err := MigrateV2Alpha1ToV2Alpha2(input)
		if err != nil {
			t.Fatalf("modern-homelab migration: %v", err)
		}
		if len(got["sites"].([]any)) != 2 || len(got["nodes"].([]any)) != 3 {
			t.Fatalf("lost multi-server sites/nodes: %#v", got)
		}
		workloads := got["workloads"].(map[string]any)
		if workloads["basement-core"].(map[string]any)["alternative"] != "standalone-compose" {
			t.Fatalf("missing basement-core: %#v", workloads)
		}
		if workloads["cloud-core"].(map[string]any)["alternative"] != "joined" {
			t.Fatalf("overwrote cloud-core joined alternative: %#v", workloads["cloud-core"])
		}
		photosPlacement := workloads["photos"].(map[string]any)["placement"].(map[string]any)
		if photosPlacement["nodeRefs"].([]any)[0] != "home-main" {
			t.Fatalf("lost photos nodeRefs placement: %#v", photosPlacement)
		}
		modules := got["modules"].(map[string]any)
		for _, mod := range []string{
			"stackkits-basement-core-lite-runtime",
			"stackkits-cloud-core-joined-runtime",
			"stackkits-immich-runtime",
			federationControlAgentModule,
			bridgePublicationModule,
		} {
			if modules[mod].(map[string]any)["computeProfile"] != "standard" {
				t.Fatalf("missing modern module profile for %s: %#v", mod, modules)
			}
		}
	})

	t.Run("managed Wiki (wiki and dokuwiki alternatives)", func(t *testing.T) {
		for alt, mod := range map[string]string{"wiki": "stackkits-wiki-runtime", "dokuwiki": "stackkits-dokuwiki-runtime"} {
			input := legacyBasementV2Alpha1Spec()
			input["workloads"] = map[string]any{
				"wiki": map[string]any{
					"alternative":       alt,
					"runtimeAdapterRef": "standalone-compose",
					"placement":         map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{"main"}},
					"secretRefs":        map[string]any{"read-bearer": "secret://stackkits/wiki/read-bearer"},
				},
			}
			input["access"] = map[string]any{"wiki-owner": map[string]any{"exposure": "local-only", "privilege": "user"}}
			input["routes"] = map[string]any{"wiki-local": map[string]any{"serviceRef": "wiki", "moduleRef": mod, "accessPolicyRef": "wiki-owner"}}
			input["data"] = map[string]any{"defaultAuthority": "home", "bindings": map[string]any{"wiki": map[string]any{"primarySiteRef": "home"}}}

			got, err := MigrateV2Alpha1ToV2Alpha2(input)
			if err != nil {
				t.Fatalf("wiki (%s) migration: %v", alt, err)
			}
			if got["workloads"].(map[string]any)["wiki"].(map[string]any)["alternative"] != alt {
				t.Fatalf("wiki (%s) alternative changed", alt)
			}
			if got["modules"].(map[string]any)[mod].(map[string]any)["computeProfile"] != "standard" {
				t.Fatalf("wiki (%s) module %s computeProfile missing: %#v", alt, mod, got["modules"])
			}
			if got["routes"].(map[string]any)["wiki-local"].(map[string]any)["moduleRef"] != mod {
				t.Fatalf("wiki (%s) route lost", alt)
			}
		}
	})

	t.Run("own provider, custom domains, and BYO server preserved verbatim", func(t *testing.T) {
		input := legacyBasementV2Alpha1Spec()
		input["install"].(map[string]any)["platform"].(map[string]any)["management"] = "standalone"
		input["install"].(map[string]any)["platform"].(map[string]any)["providerRef"] = "stackkits-marketplace"
		input["capabilities"] = map[string]any{
			"enable":  []any{"internal-pki"},
			"disable": []any{},
			"config": map[string]any{
				"public-tls": map[string]any{"providerRef": "custom-tls-provider"},
			},
		}
		input["network"] = map[string]any{
			"mode": "private",
			"domain": map[string]any{
				"base":            "myhouse.example",
				"subdomainPrefix": "lab",
				"ownedZones":      []any{"alt.example"},
			},
		}
		input["identity"] = map[string]any{"signInOrigin": "lab-id.myhouse.example"}
		input["nodes"] = []any{
			map[string]any{"id": "byo-nuc", "siteRef": "home", "roles": []any{"controller", "worker"}, "hardware": map[string]any{"arch": "arm64", "profile": "pi"}},
		}
		input["workloads"] = map[string]any{
			"marketplace": map[string]any{"alternative": "coolify", "placement": map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{"byo-nuc"}}},
			"files":       map[string]any{"alternative": "cloudreve", "placement": map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{"byo-nuc"}}},
		}
		input["access"] = map[string]any{"files-owner": map[string]any{"exposure": "local-only", "privilege": "user"}}
		input["routes"] = map[string]any{
			"files-https": map[string]any{
				"serviceRef": "files",
				"moduleRef":  "stackkits-cloudreve-runtime",
				"host":       "files.myhouse.example",
				"addresses": []any{
					map[string]any{"host": "files.myhouse.example", "primary": true},
					map[string]any{"host": "drive.alt.example", "primary": false},
				},
				"accessPolicyRef": "files-owner",
			},
		}
		input["dataProfile"] = "full-local"

		got, err := MigrateV2Alpha1ToV2Alpha2(input)
		if err != nil {
			t.Fatalf("own-provider / custom-domain migration: %v", err)
		}
		platform := got["install"].(map[string]any)["platform"].(map[string]any)
		if platform["management"] != "standalone" || platform["providerRef"] != "stackkits-marketplace" {
			t.Fatalf("own providerRef was dropped or altered: %#v", platform)
		}
		capCfg := got["capabilities"].(map[string]any)["config"].(map[string]any)["public-tls"].(map[string]any)
		if capCfg["providerRef"] != "custom-tls-provider" {
			t.Fatalf("own capability providerRef lost: %#v", capCfg)
		}
		domain := got["network"].(map[string]any)["domain"].(map[string]any)
		if domain["base"] != "myhouse.example" || domain["subdomainPrefix"] != "lab" {
			t.Fatalf("custom domain settings lost: %#v", domain)
		}
		routeAddrs := got["routes"].(map[string]any)["files-https"].(map[string]any)["addresses"].([]any)
		if len(routeAddrs) != 2 || routeAddrs[1].(map[string]any)["host"] != "drive.alt.example" {
			t.Fatalf("custom route addresses lost: %#v", routeAddrs)
		}
		if got["identity"].(map[string]any)["signInOrigin"] != "lab-id.myhouse.example" || got["dataProfile"] != "full-local" {
			t.Fatalf("identity or dataProfile lost: %#v", got)
		}
		if got["nodes"].([]any)[0].(map[string]any)["id"] != "byo-nuc" {
			t.Fatalf("BYO node lost: %#v", got["nodes"])
		}
		modules := got["modules"].(map[string]any)
		if modules["stackkits-marketplace-coolify-runtime"].(map[string]any)["computeProfile"] != "standard" ||
			modules["stackkits-cloudreve-runtime"].(map[string]any)["computeProfile"] != "standard" {
			t.Fatalf("missing module profiles: %#v", modules)
		}
	})

	t.Run("admits governed public secret reference schemes (secret, vault, homelab)", func(t *testing.T) {
		input := legacyBasementV2Alpha1Spec()
		input["workloads"] = map[string]any{
			"wiki": map[string]any{
				"alternative": "wiki",
				"placement":   map[string]any{"siteRefs": []any{"home"}, "nodeRefs": []any{"main"}},
				"secretRefs": map[string]any{
					"read-bearer":   "homelab://stackkits/wiki/read-bearer",
					"write-bearer":  "vault://stackkits/wiki/write-bearer",
					"registry-auth": "secret://stackkits/wiki/registry-auth",
				},
			},
		}
		got, err := MigrateV2Alpha1ToV2Alpha2(input)
		if err != nil {
			t.Fatalf("expected all three public secret schemes to be admitted: %v", err)
		}
		refs := got["workloads"].(map[string]any)["wiki"].(map[string]any)["secretRefs"].(map[string]any)
		if refs["read-bearer"] != "homelab://stackkits/wiki/read-bearer" ||
			refs["write-bearer"] != "vault://stackkits/wiki/write-bearer" ||
			refs["registry-auth"] != "secret://stackkits/wiki/registry-auth" {
			t.Fatalf("secretRefs were altered: %#v", refs)
		}
	})
}

func TestMigrateV2Alpha1ToV2Alpha2FailsClosed(t *testing.T) {
	mutate := func(fn func(map[string]any)) map[string]any {
		spec := legacyBasementV2Alpha1Spec()
		fn(spec)
		return spec
	}
	cases := []struct {
		name string
		spec map[string]any
	}{
		{name: "nil spec", spec: nil},
		{name: "v1 spec", spec: map[string]any{"name": "home", "stackkit": KitSlugBasement}},
		{name: "unknown apiVersion", spec: mutate(func(s map[string]any) { s["apiVersion"] = "stackkit/v2alpha9" })},
		{name: "unknown top-level field", spec: mutate(func(s map[string]any) { s["corruptUnknownField"] = true })},
		{name: "v2alpha2 carrying legacy computeTier", spec: mutate(func(s map[string]any) { s["apiVersion"] = NativeSpecAPIVersion })},
		{name: "plaintext secretRef", spec: mutate(func(s map[string]any) {
			s["workloads"] = map[string]any{"photos": map[string]any{"alternative": "immich", "secretRefs": map[string]any{"db": "plaintext"}}}
		})},
		{name: "secretRef with whitespace", spec: mutate(func(s map[string]any) {
			s["workloads"] = map[string]any{"photos": map[string]any{"alternative": "immich", "secretRefs": map[string]any{"db": "homelab://has space"}}}
		})},
		{name: "empty computeTier", spec: mutate(func(s map[string]any) { s["install"].(map[string]any)["computeTier"] = "" })},
		{name: "unknown computeTier", spec: mutate(func(s map[string]any) { s["install"].(map[string]any)["computeTier"] = "ultra" })},
		{name: "management native conflicts with standalone core", spec: mutate(func(s map[string]any) {
			s["install"].(map[string]any)["platform"].(map[string]any)["management"] = "native"
		})},
		{name: "selected-provider with explicit own providerRef conflicts with standalone core", spec: mutate(func(s map[string]any) {
			s["install"].(map[string]any)["platform"].(map[string]any)["providerRef"] = "stackkits-marketplace"
		})},
		{name: "low computeTier on cloud-kit", spec: mutate(func(s map[string]any) {
			s["kit"] = map[string]any{"slug": KitSlugCloud}
			s["sites"] = []any{map[string]any{"id": "c", "kind": "cloud"}}
			s["nodes"] = []any{map[string]any{"id": "n", "siteRef": "c"}}
			s["install"].(map[string]any)["computeTier"] = "low"
		})},
		{name: "wiki on unsupported low computeTier", spec: mutate(func(s map[string]any) {
			s["install"].(map[string]any)["computeTier"] = "low"
			s["workloads"] = map[string]any{"wiki": map[string]any{"alternative": "wiki"}}
		})},
		{name: "unknown workload", spec: mutate(func(s map[string]any) {
			s["workloads"] = map[string]any{"not-a-real-workload": map[string]any{"alternative": "foo"}}
		})},
		{name: "unknown alternative", spec: mutate(func(s map[string]any) {
			s["workloads"] = map[string]any{"files": map[string]any{"alternative": "not-a-real-app"}}
		})},
		{name: "node references missing site", spec: mutate(func(s map[string]any) {
			s["nodes"] = []any{map[string]any{"id": "main", "siteRef": "missing-site"}}
		})},
		{name: "duplicate node id", spec: mutate(func(s map[string]any) {
			s["nodes"] = []any{
				map[string]any{"id": "main", "siteRef": "home"},
				map[string]any{"id": "main", "siteRef": "home"},
			}
		})},
		{name: "conflicting explicit module profile", spec: mutate(func(s map[string]any) {
			s["modules"] = map[string]any{"stackkits-basement-core-lite-runtime": map[string]any{"computeProfile": "low"}}
		})},
		{name: "route references missing access policy", spec: mutate(func(s map[string]any) {
			s["access"] = map[string]any{}
			s["routes"] = map[string]any{"r": map[string]any{"accessPolicyRef": "missing-policy"}}
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := MigrateV2Alpha1ToV2Alpha2(tc.spec); err == nil {
				t.Fatalf("expected MigrateV2Alpha1ToV2Alpha2 to fail closed for %s", tc.name)
			}
		})
	}
}

func TestCLIValidatorMigratesToV2Alpha2ThroughPinnedAuthority(t *testing.T) {
	stored := legacyBasementV2Alpha1Spec()
	migrated, err := MigrateV2Alpha1ToV2Alpha2(stored)
	if err != nil {
		t.Fatalf("prepare migrated fixture: %v", err)
	}
	var migrationCalls, validationCalls int
	validator := &CLIValidator{
		Binary: "pinned-stackkit", Timeout: time.Second,
		commandRunner: func(_ context.Context, binary string, args []string, workDir string) ([]byte, error) {
			if binary != "pinned-stackkit" {
				t.Fatalf("migration escaped pinned binary: %q", binary)
			}
			if migrationCommand(args) {
				migrationCalls++
				hasFlag := false
				for _, arg := range args {
					if arg == "--to-v2alpha2" {
						hasFlag = true
					}
				}
				if !hasFlag {
					t.Fatalf("expected --to-v2alpha2 in args: %v", args)
				}
				envelope := map[string]any{
					"apiVersion":                 v2Alpha2MigrationAPIVersion,
					"kind":                       v2Alpha2MigrationKind,
					"status":                     v2Alpha2MigrationMigrated,
					"source":                     map[string]any{"ref": "stored-stack-spec.json", "sha256": "sha256:fixture", "unknownV1Fields": []any{}},
					"kitProfile":                 KitSlugBasement,
					"sourceAPIVersion":           SpecAPIVersion,
					"targetAPIVersion":           NativeSpecAPIVersion,
					"previousComputeTier":        "standard",
					"platformManagementChanged":  true,
					"previousPlatformManagement": "selected-provider",
					"platformManagement":         "standalone",
					"materializedWorkloads":      []any{"basement-core"},
					"substitutedWorkloads":       map[string]any{"photos": "immich-lite"},
					"materializedModuleProfiles": map[string]any{"stackkits-basement-core-lite-runtime": "standard"},
					"sourcePlanHash":             "sha256:before",
					"migratedPlanHash":           "sha256:after",
					"canonicalStackSpec":         migrated,
					"canonicalStackSpecSHA256":   "sha256:migrated",
					"dryRun":                     false,
					"inPlace":                    false,
					"nextSteps":                  []any{"stackkit validate", "stackkit generate", "stackkit plan", "stackkit apply"},
				}
				writeJSONFixture(t, filepath.Join(workDir, "v2alpha2-migration-result.json"), envelope)
				writeJSONFixture(t, filepath.Join(workDir, "migrated-stack-spec-v2alpha2.json"), migrated)
				return nil, nil
			}
			validationCalls++
			return nil, nil
		},
	}
	var migrator V2Alpha2Migrator = validator
	res, err := migrator.MigrateToV2Alpha2(t.Context(), stored)
	if err != nil {
		t.Fatalf("MigrateToV2Alpha2: %v", err)
	}
	if !res.Migrated() || res.CanonicalSpec["apiVersion"] != NativeSpecAPIVersion || res.SubstitutedWorkloads["photos"] != "immich-lite" || migrationCalls != 1 || validationCalls != 1 {
		t.Fatalf("unexpected v2alpha2 CLI migration result: res=%#v migration=%d validation=%d", res, migrationCalls, validationCalls)
	}
}
