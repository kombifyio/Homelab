package specv2

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackidentity"
)

// cloudV2JSON is a stack_identity.v2 record exactly as kombify Cloud returns
// it (@kombiverselabs/design 0.13.4 normalizeStackIdentityV2 output).
const cloudV2JSON = `{
	"version": "stack_identity.v2",
	"name": "Fox Den",
	"color": "teal",
	"mark": {"kind": "generated", "seed": null, "family": "orbit", "density": 3, "air": 40, "round": 20, "harmony": "duo"},
	"wordmark": {"face": "nunito", "weight": 700, "width": 100, "tracking": 10, "case": "as_typed", "accent": "dot", "effect": "none"},
	"intro": {"enabled": true, "mark": "morph", "wordmark": "slide", "order": "mark_first", "duration_ms": 1400, "when": ["hover", "open", "open"]}
}`

func mustV2(t *testing.T, raw string) *controlplane.StackIdentityV2 {
	t.Helper()
	identity, err := controlplane.ParseStackIdentityV2([]byte(raw))
	if err != nil {
		t.Fatalf("parse v2: %v", err)
	}
	return identity
}

func TestStackIdentityV2IngestMatchesDesignContract(t *testing.T) {
	t.Parallel()
	identity := mustV2(t, cloudV2JSON)
	if identity.Mark.Seed != nil || identity.Mark.Family != "orbit" || identity.Wordmark.Weight != 700 {
		t.Fatalf("decoded = %+v", identity)
	}
	if got := strings.Join(identity.Intro.When, ","); got != "open,hover" {
		t.Fatalf("intro triggers must follow INTRO_TRIGGERS order without repeats, got %s", got)
	}
	// The wire form round-trips: generated seed null stays null, only the
	// mark kind's own keys are emitted.
	encoded, err := json.Marshal(identity)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"seed":null`) || strings.Contains(string(encoded), `"letters"`) {
		t.Fatalf("wire form = %s", encoded)
	}
	if again := mustV2(t, string(encoded)); !again.EqualIgnoringName(identity) {
		t.Fatal("re-decoded record differs")
	}
	if name, _ := controlplane.NormalizeStackIdentityV2Name("  \t  "); name != controlplane.DefaultStackIdentityName {
		t.Fatalf("an empty name is the design default, got %q", name)
	}
	if name, _ := controlplane.NormalizeStackIdentityV2Name("  Fox \n  Den  "); name != "Fox Den" {
		t.Fatalf("whitespace must collapse like displayStackName, got %q", name)
	}

	projected := controlplane.ProjectStackIdentityV1(identity)
	if projected.CharacterID != "home" || projected.AnimationStyle != "identity-home" || *projected.AnimationEnabled ||
		projected.IconStyle != "filled" || *projected.GlowColorOverride != "#00a7c4" || projected.V2 == nil {
		t.Fatalf("v1 projection = %+v", projected)
	}
}

func TestStackIdentityV2IngestFailsClosed(t *testing.T) {
	t.Parallel()
	base := map[string]any{}
	if err := json.Unmarshal([]byte(cloudV2JSON), &base); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(map[string]any){
		"unknown version":   func(v map[string]any) { v["version"] = "stack_identity.v3" },
		"unknown hue":       func(v map[string]any) { v["color"] = "magenta" },
		"hex instead of id": func(v map[string]any) { v["color"] = "#ff00ff" },
		"logo URL":          func(v map[string]any) { v["logo_url"] = "https://evil.example/x.png" },
		"raw SVG mark": func(v map[string]any) {
			v["mark"] = map[string]any{"kind": "svg", "svg": "<svg onload=alert(1)>"}
		},
		"extra mark key": func(v map[string]any) { v["mark"].(map[string]any)["path"] = "M0 0" },
		"custom CSS":     func(v map[string]any) { v["wordmark"].(map[string]any)["css"] = "x{}" },
		"unknown symbol": func(v map[string]any) {
			v["mark"] = map[string]any{"kind": "symbol", "symbol": "skull", "form": "tile", "material": "matte", "harmony": "tonal"}
		},
		"density range":    func(v map[string]any) { v["mark"].(map[string]any)["density"] = 6 },
		"fractional air":   func(v map[string]any) { v["mark"].(map[string]any)["air"] = 4.5 },
		"seed overflow":    func(v map[string]any) { v["mark"].(map[string]any)["seed"] = 4294967296 },
		"missing tracking": func(v map[string]any) { delete(v["wordmark"].(map[string]any), "tracking") },
		"weight range":     func(v map[string]any) { v["wordmark"].(map[string]any)["weight"] = 950 },
		"intro duration":   func(v map[string]any) { v["intro"].(map[string]any)["duration_ms"] = 3000 },
		"intro trigger":    func(v map[string]any) { v["intro"].(map[string]any)["when"] = []any{"always"} },
		"intro enabled":    func(v map[string]any) { delete(v["intro"].(map[string]any), "enabled") },
		"control in name":  func(v map[string]any) { v["name"] = "Fox\x00Den" },
		"bidi in name":     func(v map[string]any) { v["name"] = "Fox\u202eDen" },
		"markup letters": func(v map[string]any) {
			v["mark"] = map[string]any{"kind": "monogram", "letters": "<b", "shape": "circle", "fill": "solid"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, _ := json.Marshal(base)
			record := map[string]any{}
			_ = json.Unmarshal(raw, &record)
			mutate(record)
			encoded, _ := json.Marshal(record)
			_, err := controlplane.ParseStackIdentityV2(encoded)
			var invalid *controlplane.InvalidStackIdentityV2Error
			if !errors.As(err, &invalid) {
				t.Fatalf("%s must be refused as an invalid v2 record, got %v", name, err)
			}
		})
	}
}

func TestCompileBrandProjection(t *testing.T) {
	t.Parallel()
	identity := mustV2(t, cloudV2JSON)
	presentation := controlplane.ProjectStackIdentityV1(identity)

	v2, err := CompileBrandProjection("  Fox   Den ", &presentation)
	if err != nil {
		t.Fatalf("compile v2: %v", err)
	}
	mark := v2["mark"].(map[string]any)
	wordmark := v2["wordmark"].(map[string]any)
	if v2["source"] != "stack_identity.v2" || v2["displayName"] != "Fox Den" || v2["color"] != "teal" ||
		v2["accentHex"] != "#00a7c4" || mark["kind"] != "generated" || mark["seed"] != nil ||
		len(wordmark) != 2 || wordmark["face"] != "nunito" || wordmark["case"] != "as_typed" {
		t.Fatalf("v2 projection = %#v", v2)
	}
	for key := range v2 {
		if !strings.Contains("source displayName accentHex color mark wordmark", key) {
			t.Fatalf("projection must carry only closed fields, found %q", key)
		}
	}

	glow := "#AABBCCDD"
	fallback, err := CompileBrandProjection("Basement", &controlplane.StackIdentityPresentation{CharacterID: "rocket", GlowColorOverride: &glow})
	if err != nil || fallback["source"] != "stack_identity.v1" || fallback["accentHex"] != "#aabbcc" {
		t.Fatalf("v1 fallback = %#v %v", fallback, err)
	}
	if _, hasMark := fallback["mark"]; hasMark {
		t.Fatal("the v1 fallback carries no mark")
	}
	nameOnly, err := CompileBrandProjection("Basement", nil)
	if err != nil || nameOnly["accentHex"] != DefaultBrandAccentHex {
		t.Fatalf("name-only identity = %#v %v", nameOnly, err)
	}
	if none, err := CompileBrandProjection("", &presentation); none != nil || err != nil {
		t.Fatalf("no name must yield no projection, got %#v %v", none, err)
	}
	if _, err := CompileBrandProjection("Lab\nname: x", nil); err == nil {
		t.Fatal("a multi-line name must not become a display name")
	}
	if _, err := CompileBrandProjection(strings.Repeat("x", 31), nil); err == nil {
		t.Fatal("an overlong name must not become a display name")
	}

	generated := &controlplane.Homelab{Name: "homelab"}
	if projection, err := CompileHomelabBrandProjection(generated); projection != nil || err != nil {
		t.Fatalf("a generated homelab name is not an identity, got %#v %v", projection, err)
	}
	named := time.Now()
	chosen := &controlplane.Homelab{Name: "Fox Den", NamedAt: &named, Identity: controlplane.HomelabStackIdentity{Presentation: &presentation}}
	if projection, err := CompileHomelabBrandProjection(chosen); err != nil || projection["color"] != "teal" {
		t.Fatalf("homelab projection = %#v %v", projection, err)
	}
}

func TestApplyBrandProjectionFollowsAuthorityAndPinnedRelease(t *testing.T) {
	t.Parallel()
	projection, err := CompileBrandProjection("Basement", nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := map[string]any{"apiVersion": "stackkit/v2alpha2"}
	ApplyBrandProjection(spec, projection, "v0.62.10")
	if _, exists := spec[BrandProjectionKey]; exists {
		t.Fatal("a pinned release that predates the field must not receive it")
	}
	ApplyBrandProjection(spec, projection, "0.62.11")
	if spec[BrandProjectionKey].(map[string]any)["displayName"] != "Basement" {
		t.Fatalf("spec = %#v", spec)
	}
	projection["displayName"] = "mutated"
	if spec[BrandProjectionKey].(map[string]any)["displayName"] != "Basement" {
		t.Fatal("the applied projection must not alias the compiled one")
	}
	ApplyBrandProjection(spec, nil, "v0.62.11")
	if _, exists := spec[BrandProjectionKey]; exists {
		t.Fatal("an identity that disappeared must remove the stale derived field")
	}
	for release, want := range map[string]bool{"": false, "dev": false, "v0.62.10": false, "v0.62.11": true, "v1.2.3": true} {
		if got := BrandProjectionSupported(release); got != want {
			t.Fatalf("BrandProjectionSupported(%q) = %v", release, got)
		}
	}

	// The wordmark follows its own floor: stripped below it, kept from it on.
	presentation := controlplane.ProjectStackIdentityV1(mustV2(t, cloudV2JSON))
	v2, err := CompileBrandProjection("Fox Den", &presentation)
	if err != nil {
		t.Fatal(err)
	}
	ApplyBrandProjection(spec, v2, "v0.63.9")
	if applied := spec[BrandProjectionKey].(map[string]any); applied["wordmark"] != nil || applied["mark"] == nil {
		t.Fatalf("a release below the wordmark floor must get the projection without it: %#v", applied)
	}
	if v2["wordmark"] == nil {
		t.Fatal("stripping the applied wordmark must not touch the compiled projection")
	}
	ApplyBrandProjection(spec, v2, strings.TrimPrefix(BrandProjectionWordmarkStackKitsRelease, "v"))
	if wordmark, _ := spec[BrandProjectionKey].(map[string]any)["wordmark"].(map[string]any); wordmark["face"] != "nunito" {
		t.Fatalf("the wordmark floor release must get the wordmark: %#v", spec[BrandProjectionKey])
	}
	for release, want := range map[string]bool{"": false, "v0.62.11": false, "v0.63.9": false, "v0.64.0": true, "0.64.1": true} {
		if got := BrandProjectionWordmarkSupported(release); got != want {
			t.Fatalf("BrandProjectionWordmarkSupported(%q) = %v", release, got)
		}
	}
}

// A candidate addressed to a node's older installed CLI is fitted to that
// release; a supported release and a candidate without the field keep their
// exact bytes.
func TestFitBrandProjectionToRelease(t *testing.T) {
	t.Parallel()
	candidate := []byte(`{"stackName":"den","brandProjection":{"source":"stack_identity.v2","displayName":"Fox Den","mark":{"kind":"monogram","letters":"FD"},"wordmark":{"face":"inter","case":"upper"}},"services":{"a":{"port":8080}}}`)
	decode := func(raw []byte) map[string]any {
		t.Helper()
		var document map[string]any
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		return document
	}

	for _, release := range []string{BrandProjectionWordmarkStackKitsRelease, "v0.64.3"} {
		if fitted, err := FitBrandProjectionToRelease(candidate, release); err != nil || string(fitted) != string(candidate) {
			t.Fatalf("%s: a release that admits the wordmark must keep the candidate: %s %v", release, fitted, err)
		}
	}

	fitted, err := FitBrandProjectionToRelease(candidate, "v0.63.9")
	if err != nil {
		t.Fatal(err)
	}
	document, original := decode(fitted), decode(candidate)
	projection := document[BrandProjectionKey].(map[string]any)
	if _, exists := projection["wordmark"]; exists || projection["displayName"] != "Fox Den" || projection["mark"] == nil {
		t.Fatalf("below the wordmark floor the projection must lose only the wordmark: %#v", projection)
	}
	delete(original[BrandProjectionKey].(map[string]any), "wordmark")
	if encodedFitted, encodedOriginal := mustJSON(t, document), mustJSON(t, original); encodedFitted != encodedOriginal {
		t.Fatalf("fitting changed more than the wordmark:\n%s\n%s", encodedFitted, encodedOriginal)
	}

	fitted, err = FitBrandProjectionToRelease(candidate, "v0.62.10")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := decode(fitted)[BrandProjectionKey]; exists {
		t.Fatal("a release that predates brandProjection must get none")
	}

	without := []byte(`{"stackName":"den","brandProjection":{"source":"stack_identity.v1","displayName":"Den","accentHex":"#43a84c"}}`)
	if fitted, err := FitBrandProjectionToRelease(without, "v0.63.9"); err != nil || string(fitted) != string(without) {
		t.Fatalf("a candidate without a wordmark must keep its bytes: %s %v", fitted, err)
	}
	if _, err := FitBrandProjectionToRelease([]byte(`{"brandProjection":[]}`), "v0.63.9"); err == nil {
		t.Fatal("a malformed brandProjection must be refused")
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// The projection is compiled from the synced identity: the v2 record must
// converge between Homelab and Cloud, with the v1 fallback when either side
// has none.
func TestStackIdentityV2SyncFeedsBrandProjection(t *testing.T) {
	t.Parallel()
	identity := mustV2(t, cloudV2JSON)
	cloudPresentation := controlplane.ProjectStackIdentityV1(identity)
	edited := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cloud := &stackidentity.Cloud{Revision: 4, Name: "Fox Den", Presentation: cloudPresentation, UpdatedAt: edited}

	// A local v1-only copy is in sync on the name; the in-sync write then
	// stores Cloud's v2 record locally.
	v1Local := stackidentity.Local{Name: "Fox Den", Named: true, Presentation: &controlplane.StackIdentityPresentation{CharacterID: "home"}, CloudRevision: 4}
	if decision := stackidentity.Reconcile(v1Local, cloud); decision.Action != stackidentity.ActionInSync {
		t.Fatalf("v1 fallback copy = %+v", decision)
	}

	// Identical v2 records are in sync (the name is compared once).
	local := stackidentity.Local{Name: "Fox Den", Named: true, Presentation: &cloudPresentation, CloudRevision: 4}
	if decision := stackidentity.Reconcile(local, cloud); decision.Action != stackidentity.ActionInSync {
		t.Fatalf("identical v2 = %+v", decision)
	}

	// A different local v2 record pending since the last match is pushed.
	changed := identity.Clone()
	changed.Color = "rose"
	changedPresentation := controlplane.ProjectStackIdentityV1(changed)
	pending := stackidentity.Local{Name: "Fox Den", Named: true, Presentation: &changedPresentation, CloudRevision: 4, Pending: true, EditedAt: edited.Add(time.Hour)}
	if decision := stackidentity.Reconcile(pending, cloud); decision.Action != stackidentity.ActionPushLocal || decision.IfMatch != 4 {
		t.Fatalf("pending v2 edit = %+v", decision)
	}

	// Cloud without v2 (v1 fallback) against a linked local v2 copy: Cloud
	// is newer, so it is adopted and the projection falls back to v1.
	v1Cloud := &stackidentity.Cloud{Revision: 5, Name: "Fox Den", Presentation: controlplane.StackIdentityPresentation{CharacterID: "rocket"}, UpdatedAt: edited}
	if decision := stackidentity.Reconcile(local, v1Cloud); decision.Action != stackidentity.ActionAdoptCloud {
		t.Fatalf("cloud v1 fallback = %+v", decision)
	}
	projection, err := CompileBrandProjection(v1Cloud.Name, &v1Cloud.Presentation)
	if err != nil || projection["source"] != "stack_identity.v1" {
		t.Fatalf("adopted v1 fallback projection = %#v %v", projection, err)
	}

	// A v1-only local edit keeps the stored v2 record, as Cloud keeps it on a
	// v1 patch, and Reconcile must push that pending v1 edit instead of treating
	// it as in-sync and overwriting it.
	merged := controlplane.MergeStackIdentityPresentation(&cloudPresentation, &controlplane.StackIdentityPresentation{CharacterID: "rocket"})
	if merged.V2 == nil || merged.V2.Color != "teal" || merged.CharacterID != "rocket" {
		t.Fatalf("merged presentation = %+v", merged)
	}
	v1EditedLocal := stackidentity.Local{Name: "Fox Den", Named: true, Presentation: merged, CloudRevision: 4, Pending: true, EditedAt: edited.Add(time.Hour)}
	if decision := stackidentity.Reconcile(v1EditedLocal, cloud); decision.Action != stackidentity.ActionPushLocal || decision.IfMatch != 4 {
		t.Fatalf("pending v1 presentation edit with v2 = %+v, want push_local", decision)
	}
}
