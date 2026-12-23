package specv2

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// S11 (platform-zfxjx0.7): Cloud placement and data consent into authoring.
// Case IDs refer to /tmp/zfxjx0/s11-cases.md and the brief's C1-C15.

func extendLayoutIntent(goals ...string) WizardIntent {
	return WizardIntent{
		Schema: WizardIntentSchema, RunKind: RunKindExpansion, Name: "my-homelab", Goals: goals,
		KitAssignment:        KitAssignment{Mode: KitAssignmentExtend, KitDeploymentID: "stack-1"},
		LayoutRecommendation: &LayoutRecommendationAcceptance{ID: "rec-1", ProposalDigest: "sha256:abc"},
	}
}

func TestCloudDataConsentValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*WizardIntent)
		ok     bool
	}{
		{"V1 without layout_recommendation", func(i *WizardIntent) { i.LayoutRecommendation = nil; i.CloudDataConsent = []string{"dev"} }, false},
		{"V2 duplicate", func(i *WizardIntent) { i.CloudDataConsent = []string{"dev", "dev"} }, false},
		{"V3 empty", func(i *WizardIntent) { i.CloudDataConsent = []string{""} }, false},
		{"V3 upper case", func(i *WizardIntent) { i.CloudDataConsent = []string{"Dev"} }, false},
		{"V3 leading dash", func(i *WizardIntent) { i.CloudDataConsent = []string{"-dev"} }, false},
		{"V3 space", func(i *WizardIntent) { i.CloudDataConsent = []string{"dev wiki"} }, false},
		{"V3 assignment shape", func(i *WizardIntent) { i.CloudDataConsent = []string{"dev=cloud"} }, false},
		{"V4 found run", func(i *WizardIntent) {
			i.RunKind, i.KitAssignment = RunKindFirstRun, KitAssignment{Mode: KitAssignmentFound, KitSlug: KitSlugModern}
			i.CloudDataConsent = []string{"dev"}
		}, false},
		{"V5 sites without layout (the preview's re-projection)", func(i *WizardIntent) {
			i.LayoutRecommendation = nil
			i.WorkloadSites, i.CloudDataConsent = map[string]string{"dev": "cloud"}, []string{"dev"}
		}, true},
		{"V6 found run with sites and consent", func(i *WizardIntent) {
			i.RunKind, i.KitAssignment = RunKindFirstRun, KitAssignment{Mode: KitAssignmentFound, KitSlug: KitSlugModern}
			i.LayoutRecommendation = nil
			i.WorkloadSites, i.CloudDataConsent = map[string]string{"dev": "cloud"}, []string{"dev"}
		}, false},
		{"V6 found run with sites only", func(i *WizardIntent) {
			i.RunKind, i.KitAssignment = RunKindFirstRun, KitAssignment{Mode: KitAssignmentFound, KitSlug: KitSlugModern}
			i.LayoutRecommendation = nil
			i.WorkloadSites = map[string]string{"dev": "cloud"}
		}, false},
		{"accepted layout with two workloads", func(i *WizardIntent) { i.CloudDataConsent = []string{"wiki", "dev"} }, true},
		{"no consent", func(*WizardIntent) {}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			intent := extendLayoutIntent("dev", "wiki")
			tc.mutate(&intent)
			if err := intent.Validate(); (err == nil) != tc.ok {
				t.Fatalf("Validate() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestWorkloadSitesNeverOnTheWire(t *testing.T) {
	intent := extendLayoutIntent("dev")
	intent.WorkloadSites = map[string]string{"dev": "cloud"}
	intent.CloudDataConsent = []string{"dev"}
	raw, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"cloud"`) || strings.Contains(strings.ToLower(string(raw)), "site") {
		t.Fatalf("V6: internal sites serialized: %s", raw)
	}
	if !strings.Contains(string(raw), `"cloud_data_consent":["dev"]`) {
		t.Fatalf("consent missing from the wire: %s", raw)
	}
	var decoded WizardIntent
	if err := json.Unmarshal([]byte(`{"workload_sites":{"dev":"cloud"},"WorkloadSites":{"dev":"cloud"}}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.WorkloadSites != nil {
		t.Fatalf("V5: client set a site: %v", decoded.WorkloadSites)
	}
}

// authoringRunner is the fake pinned CLI: it records the argv and writes the
// authored document, or fails with output.
type authoringRunner struct {
	args     []string
	calls    int
	document map[string]any
	output   string
}

func (r *authoringRunner) run(_ context.Context, _ string, args []string, workDir string) ([]byte, error) {
	r.calls++
	r.args = args
	if r.output != "" {
		return []byte(r.output), errors.New("exit status 1")
	}
	raw, err := yaml.Marshal(r.document)
	if err != nil {
		return nil, err
	}
	return nil, os.WriteFile(filepath.Join(workDir, "stack-spec.yaml"), raw, 0o600)
}

func devAuthoredDocument(site string) map[string]any {
	return map[string]any{
		"apiVersion": NativeSpecAPIVersion, "kind": "StackSpec", "kit": map[string]any{"slug": KitSlugModern},
		"workloads": map[string]any{"dev": map[string]any{"alternative": "forgejo",
			"placement": map[string]any{"siteRefs": []any{site}, "nodeRefs": []any{}, "requiresRoles": []any{}}}},
		"modules": map[string]any{"stackkits-forgejo-runtime": map[string]any{"computeProfile": "standard"}},
		"routes": map[string]any{"dev-initial-https": map[string]any{
			"moduleRef": "stackkits-forgejo-runtime", "serviceRef": "dev", "accessPolicyRef": "dev-private"}},
		"access": map[string]any{"dev-private": map[string]any{"authentication": "human+device"}},
		"data": map[string]any{"bindings": map[string]any{"dev": map[string]any{
			"classes": []any{"personal"}, "primarySiteRef": site}}},
	}
}

// devWikiAuthoredDocument authors Forgejo and DokuWiki on one site.
func devWikiAuthoredDocument(site string) map[string]any {
	document := devAuthoredDocument(site)
	document["workloads"].(map[string]any)["wiki"] = map[string]any{"alternative": "dokuwiki",
		"placement": map[string]any{"siteRefs": []any{site}, "nodeRefs": []any{}, "requiresRoles": []any{}}}
	document["modules"].(map[string]any)["stackkits-dokuwiki-runtime"] = map[string]any{"computeProfile": "standard"}
	document["routes"].(map[string]any)["wiki-initial-https"] = map[string]any{
		"moduleRef": "stackkits-dokuwiki-runtime", "serviceRef": "wiki", "accessPolicyRef": "wiki-private"}
	document["access"].(map[string]any)["wiki-private"] = map[string]any{"authentication": "human+device"}
	document["data"].(map[string]any)["bindings"].(map[string]any)["wiki"] = map[string]any{
		"classes": []any{"personal"}, "primarySiteRef": site}
	return document
}

func cloudAuthoringValidator(release string, runner *authoringRunner) *CLIValidator {
	return &CLIValidator{
		Binary: "pinned-stackkit", Timeout: time.Second, ReleaseVersion: release,
		goalWorkloads: map[string]string{"dev": "dev", "wiki": "wiki"},
		goalBindings: map[string]workloadModuleBinding{
			"dev":  {AlternativeRef: "forgejo", ModuleRef: "stackkits-forgejo-runtime"},
			"wiki": {AlternativeRef: "dokuwiki", ModuleRef: "stackkits-dokuwiki-runtime"},
		},
		commandRunner: runner.run,
	}
}

// cloudFlags returns the Cloud placement flags of an argv, in order.
func cloudFlags(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--workload-site" || args[i] == "--cloud-data" {
			out = append(out, args[i], args[i+1])
			i++
		}
	}
	return out
}

func TestAuthorGoalsCloudPlacementArgv(t *testing.T) {
	ctx := context.Background()
	t.Run("A1 C1 site and consent", func(t *testing.T) {
		runner := &authoringRunner{document: devAuthoredDocument("cloud")}
		v := cloudAuthoringValidator("v0.66.17", runner)
		_, err := v.AuthorGoals(ctx, KitSlugModern, "lab", "example.com", NativeSpecAPIVersion,
			GoalSelection{Goals: []string{"dev"}, WorkloadSites: map[string]string{"dev": "cloud"}, CloudDataConsent: []string{"dev"}})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"--workload-site", "dev=cloud", "--cloud-data", "dev"}
		if got := cloudFlags(runner.args); !slices.Equal(got, want) {
			t.Fatalf("flags = %v, want %v", got, want)
		}
		// After the install choices and before the authoring mode.
		site, defaults := slices.Index(runner.args, "--workload-site"), slices.Index(runner.args, "--catalog-defaults")
		if site < slices.Index(runner.args, "--use-case") || defaults != site+4 {
			t.Fatalf("flags out of place: %v", runner.args)
		}
	})
	t.Run("A2 sorted", func(t *testing.T) {
		runner := &authoringRunner{document: devWikiAuthoredDocument("cloud")}
		v := cloudAuthoringValidator("v0.67.1", runner)
		if _, err := v.AuthorGoals(ctx, KitSlugModern, "lab", "example.com", NativeSpecAPIVersion,
			GoalSelection{Goals: []string{"dev", "wiki"}, WorkloadSites: map[string]string{"wiki": "cloud", "dev": "cloud"}, CloudDataConsent: []string{"wiki", "dev"}}); err != nil {
			t.Fatal(err)
		}
		want := []string{"--workload-site", "dev=cloud", "--workload-site", "wiki=cloud", "--cloud-data", "dev", "--cloud-data", "wiki"}
		if got := cloudFlags(runner.args); !slices.Equal(got, want) {
			t.Fatalf("flags = %v, want %v", got, want)
		}
	})
	t.Run("A3 C5 site only", func(t *testing.T) {
		runner := &authoringRunner{document: devAuthoredDocument("cloud")}
		v := cloudAuthoringValidator("v0.66.17", runner)
		if _, err := v.AuthorGoals(ctx, KitSlugModern, "lab", "example.com", NativeSpecAPIVersion,
			GoalSelection{Goals: []string{"dev"}, WorkloadSites: map[string]string{"dev": "cloud"}}); err != nil {
			t.Fatal(err)
		}
		if got := cloudFlags(runner.args); !slices.Equal(got, []string{"--workload-site", "dev=cloud"}) {
			t.Fatalf("flags = %v", got)
		}
	})
	t.Run("A4 C13 C14 byte-identical", func(t *testing.T) {
		for _, release := range []string{"v0.65.4", "v0.67.1", ""} {
			runner := &authoringRunner{document: devAuthoredDocument("home")}
			v := cloudAuthoringValidator(release, runner)
			if _, err := v.AuthorGoals(ctx, KitSlugModern, "lab", "example.com", NativeSpecAPIVersion, GoalSelection{Goals: []string{"dev"}}); err != nil {
				t.Fatal(err)
			}
			want := []string{"--no-log", "--chdir", runner.args[2], "init", KitSlugModern, "--non-interactive", "--name", "lab",
				"--owner-source", "local", "--owner-email", authoringOwnerEmail, "--owner-username", "owner",
				"--api-version", NativeSpecAPIVersion, "--use-case", "dev", "--catalog-defaults", "--domain", "example.com"}
			if !slices.Equal(runner.args, want) {
				t.Fatalf("release %q argv changed:\n got %v\nwant %v", release, runner.args, want)
			}
		}
	})
	for _, release := range []string{"v0.65.4", "v0.66.16", "v0.66.17-beta.1", ""} {
		t.Run("A5 A6 C8 floor "+release, func(t *testing.T) {
			for _, selection := range []GoalSelection{
				{Goals: []string{"dev"}, WorkloadSites: map[string]string{"dev": "cloud"}},
				{Goals: []string{"dev"}, CloudDataConsent: []string{"dev"}},
			} {
				runner := &authoringRunner{document: devAuthoredDocument("cloud")}
				_, err := cloudAuthoringValidator(release, runner).AuthorGoals(ctx, KitSlugModern, "lab", "example.com", NativeSpecAPIVersion, selection)
				if !errors.Is(err, ErrCloudPlacementReleaseRequired) || err.Error() != "modern_cloud_placement_release_required" || runner.calls != 0 {
					t.Fatalf("err = %v, calls = %d", err, runner.calls)
				}
			}
		})
	}
	t.Run("A7 closed IDs", func(t *testing.T) {
		for _, selection := range []GoalSelection{
			{Goals: []string{"dev"}, WorkloadSites: map[string]string{"dev": "--cloud"}},
			{Goals: []string{"dev"}, WorkloadSites: map[string]string{"Dev": "cloud"}},
			{Goals: []string{"dev"}, CloudDataConsent: []string{"dev x"}},
			// A10: consent is never passed without the site it is for.
			{Goals: []string{"dev"}, CloudDataConsent: []string{"dev"}},
			{Goals: []string{"dev", "wiki"}, WorkloadSites: map[string]string{"wiki": "cloud"}, CloudDataConsent: []string{"dev"}},
		} {
			runner := &authoringRunner{document: devAuthoredDocument("cloud")}
			if _, err := cloudAuthoringValidator("v0.67.1", runner).AuthorGoals(ctx, KitSlugModern, "lab", "example.com", NativeSpecAPIVersion, selection); err == nil || runner.calls != 0 {
				t.Fatalf("accepted %+v", selection)
			}
		}
	})
	t.Run("A8 C3 consent refusal is typed", func(t *testing.T) {
		runner := &authoringRunner{output: "Error: invalid StackSpec: cloud_data_consent_required: dev\n"}
		p := NewReleaseProjector(cloudAuthoringValidator("v0.67.1", runner))
		p.catalog = nil
		intent := extendLayoutIntent("dev")
		intent.WorkloadSites = map[string]string{"dev": "cloud"}
		_, err := p.Project(ctx, nativeModernSeed(), intent, "")
		var refusal *CloudDataConsentRequiredError
		if !errors.As(err, &refusal) || refusal.Workload != "dev" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("A9 C15 other refusal stays untyped", func(t *testing.T) {
		runner := &authoringRunner{output: `workload "dev" cannot be placed on cloud site "cloud": module "x" is not eligible`}
		_, err := cloudAuthoringValidator("v0.67.1", runner).AuthorGoals(ctx, KitSlugModern, "lab", "example.com", NativeSpecAPIVersion,
			GoalSelection{Goals: []string{"dev"}, WorkloadSites: map[string]string{"dev": "cloud"}})
		var refusal *CloudDataConsentRequiredError
		if err == nil || errors.As(err, &refusal) || errors.Is(err, ErrCloudPlacementReleaseRequired) {
			t.Fatalf("err = %v", err)
		}
	})
}

func nativeModernSeed() map[string]any {
	seed := modernSeed()
	seed["apiVersion"] = NativeSpecAPIVersion
	return seed
}

func cloudKitSeed() map[string]any {
	seed := basementSeed()
	seed["kit"] = map[string]any{"slug": KitSlugCloud}
	seed["sites"] = []any{map[string]any{"id": "cloud", "kind": "cloud"}}
	seed["nodes"] = []any{map[string]any{"id": "vps", "siteRef": "cloud", "roles": []any{"controller", "worker"}}}
	return seed
}

func TestLayoutWorkloadSites(t *testing.T) {
	cases := []struct {
		name        string
		spec        map[string]any
		assignments map[string]string
		want        map[string]string
		err         error
	}{
		{"S1 C1 Modern cloud and home", modernSeed(), map[string]string{"dev": "cloud-edge", "wiki": "home-main"}, map[string]string{"dev": "cloud"}, nil},
		{"S2 C14 Modern all home", modernSeed(), map[string]string{"dev": "home-main", "wiki": "home-main"}, map[string]string{}, nil},
		{"S3 C13 Basement", basementSeed(), map[string]string{"dev": "main"}, map[string]string{}, nil},
		{"S4 C13 Cloud Kit", cloudKitSeed(), map[string]string{"dev": "vps"}, map[string]string{}, nil},
		{"S5 unknown node", modernSeed(), map[string]string{"dev": "gone"}, nil, ErrLayoutInapplicable},
	}
	unknownSite := modernSeed()
	unknownSite["nodes"] = []any{map[string]any{"id": "cloud-edge", "siteRef": "elsewhere"}}
	cases = append(cases, struct {
		name        string
		spec        map[string]any
		assignments map[string]string
		want        map[string]string
		err         error
	}{"S6 unknown site", unknownSite, map[string]string{"dev": "cloud-edge"}, nil, ErrLayoutInapplicable})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LayoutWorkloadSites(tc.spec, tc.assignments)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil || len(got) != len(tc.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
			for workload, site := range tc.want {
				if got[workload] != site {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
	t.Run("S7 Basement with a cloud node", func(t *testing.T) {
		spec := basementSeed()
		spec["sites"] = []any{map[string]any{"id": "home", "kind": "home"}, map[string]any{"id": "cloud", "kind": "cloud"}}
		spec["nodes"] = []any{map[string]any{"id": "main", "siteRef": "cloud"}}
		if _, err := LayoutWorkloadSites(spec, map[string]string{"dev": "main"}); err == nil {
			t.Fatal("a Basement Kit placed a workload on a Cloud site")
		}
	})
}

func TestRequireLayoutSites(t *testing.T) {
	withWorkload := func(spec map[string]any, sites ...any) map[string]any {
		placement := map[string]any{"nodeRefs": []any{}}
		if sites != nil {
			placement["siteRefs"] = sites
		}
		spec["workloads"] = map[string]any{"dev": map[string]any{"alternative": "forgejo", "placement": placement}}
		return spec
	}
	cases := []struct {
		name string
		spec map[string]any
		node string
		err  error
	}{
		{"S8 cloud on cloud", withWorkload(modernSeed(), "cloud"), "cloud-edge", nil},
		{"home on home", withWorkload(modernSeed(), "home"), "home-main", nil},
		{"S9 C9 home authored on cloud node", withWorkload(modernSeed(), "home"), "cloud-edge", ErrLayoutSitesChanged},
		{"S10 C9 cloud authored on home node", withWorkload(modernSeed(), "cloud"), "home-main", ErrLayoutSitesChanged},
		{"two sites authored", withWorkload(modernSeed(), "cloud", "home"), "cloud-edge", ErrLayoutSitesChanged},
		{"S11 workload absent", modernSeed(), "cloud-edge", ErrLayoutInapplicable},
		{"S12 legacy Basement without siteRefs", withWorkload(basementSeed()), "main", nil},
		{"S12 Cloud Kit without siteRefs", withWorkload(cloudKitSeed()), "vps", nil},
		{"S13 Modern cloud without siteRefs", withWorkload(modernSeed()), "cloud-edge", ErrLayoutSitesChanged},
		{"unknown node", withWorkload(modernSeed(), "cloud"), "gone", ErrLayoutInapplicable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := RequireLayoutSites(tc.spec, map[string]string{"dev": tc.node})
			if (tc.err == nil && err != nil) || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
		})
	}
}

// recordingCloudAuthor returns a fixed authoring and records the selection.
type recordingCloudAuthor struct {
	authoring GoalAuthoring
	selection GoalSelection
}

func (a *recordingCloudAuthor) AuthorGoals(_ context.Context, _, _, _, _ string, selection GoalSelection) (GoalAuthoring, error) {
	a.selection = selection
	return a.authoring, nil
}

func cloudDevAuthoring(site string, withData bool) GoalAuthoring {
	authoring := GoalAuthoring{
		Workloads: map[string]any{"dev": map[string]any{"alternative": "forgejo",
			"placement": map[string]any{"siteRefs": []any{site}, "nodeRefs": []any{}, "requiresRoles": []any{}}}},
		GoalWorkloads: map[string]string{"dev": "dev"},
	}
	if withData {
		authoring.DataBindings = map[string]map[string]any{"dev": {"dev": map[string]any{
			"classes": []any{"personal"}, "primarySiteRef": site, "cloudCopyAllowed": site == "cloud"}}}
	}
	return authoring
}

func TestProjectionCloudDataBindings(t *testing.T) {
	ctx := context.Background()
	project := func(t *testing.T, seed map[string]any, author *recordingCloudAuthor, intent WizardIntent) (*Projection, error) {
		t.Helper()
		p := NewReleaseProjector(author)
		p.catalog = nil
		return p.Project(ctx, seed, intent, "")
	}
	t.Run("P1 P4 refs and selection", func(t *testing.T) {
		author := &recordingCloudAuthor{authoring: cloudDevAuthoring("cloud", true)}
		intent := extendLayoutIntent("dev")
		intent.WorkloadSites, intent.CloudDataConsent = map[string]string{"dev": "cloud"}, []string{"dev"}
		projection, err := project(t, modernSeed(), author, intent)
		if err != nil {
			t.Fatal(err)
		}
		if refs := projection.DataBindingRefs["dev"]; !slices.Equal(refs, []string{"dev"}) {
			t.Fatalf("DataBindingRefs = %v", projection.DataBindingRefs)
		}
		if author.selection.WorkloadSites["dev"] != "cloud" || !slices.Equal(author.selection.CloudDataConsent, []string{"dev"}) {
			t.Fatalf("selection = %+v", author.selection)
		}
		binding := projection.Spec["data"].(map[string]any)["bindings"].(map[string]any)["dev"].(map[string]any)
		if binding["primarySiteRef"] != "cloud" {
			t.Fatalf("authored Cloud binding not projected: %v", binding)
		}
	})
	t.Run("P8 the catalog path carries sites and consent", func(t *testing.T) {
		author := &recordingCloudAuthor{authoring: cloudDevAuthoring("cloud", true)}
		p := NewReleaseProjector(author)
		p.catalog = func() (stackkitrelease.UseCaseCatalog, error) { return stackkitrelease.UseCaseCatalog{}, nil }
		intent := extendLayoutIntent("dev")
		intent.WorkloadSites, intent.CloudDataConsent = map[string]string{"dev": "cloud"}, []string{"dev"}
		if _, err := p.Project(ctx, modernSeed(), intent, ""); err != nil {
			t.Fatal(err)
		}
		if author.selection.WorkloadSites["dev"] != "cloud" || !slices.Equal(author.selection.CloudDataConsent, []string{"dev"}) {
			t.Fatalf("selection = %+v", author.selection)
		}
	})
	t.Run("P2 data-free", func(t *testing.T) {
		author := &recordingCloudAuthor{authoring: cloudDevAuthoring("home", false)}
		projection, err := project(t, modernSeed(), author, extendLayoutIntent("dev"))
		if err != nil || projection.DataBindingRefs != nil {
			t.Fatalf("refs = %v, err = %v", projection.DataBindingRefs, err)
		}
	})
	t.Run("P3 seed-owned workload", func(t *testing.T) {
		author := &recordingCloudAuthor{authoring: cloudDevAuthoring("home", true)}
		seed := modernSeed()
		seed["workloads"].(map[string]any)["dev"] = map[string]any{"alternative": "forgejo"}
		projection, err := project(t, seed, author, extendLayoutIntent("dev"))
		if err != nil || projection.DataBindingRefs != nil {
			t.Fatalf("refs = %v, err = %v", projection.DataBindingRefs, err)
		}
	})
	seedWithDevBinding := func(site string) map[string]any {
		seed := modernSeed()
		seed["data"].(map[string]any)["bindings"].(map[string]any)["dev"] = map[string]any{"classes": []any{"personal"}, "primarySiteRef": site}
		return seed
	}
	t.Run("P5 C12 consented binding on another site", func(t *testing.T) {
		author := &recordingCloudAuthor{authoring: cloudDevAuthoring("cloud", true)}
		intent := extendLayoutIntent("dev")
		intent.WorkloadSites, intent.CloudDataConsent = map[string]string{"dev": "cloud"}, []string{"dev"}
		_, err := project(t, seedWithDevBinding("home"), author, intent)
		var conflict *CloudDataBindingConflictError
		if !errors.As(err, &conflict) || conflict.Binding != "dev" || err.Error() != "cloud_data_binding_conflict: dev" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("P6 same site kept", func(t *testing.T) {
		author := &recordingCloudAuthor{authoring: cloudDevAuthoring("cloud", true)}
		intent := extendLayoutIntent("dev")
		intent.WorkloadSites, intent.CloudDataConsent = map[string]string{"dev": "cloud"}, []string{"dev"}
		if _, err := project(t, seedWithDevBinding("cloud"), author, intent); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("P7 no consent: existing binding wins as today", func(t *testing.T) {
		author := &recordingCloudAuthor{authoring: cloudDevAuthoring("cloud", true)}
		projection, err := project(t, seedWithDevBinding("home"), author, extendLayoutIntent("dev"))
		if err != nil {
			t.Fatal(err)
		}
		binding := projection.Spec["data"].(map[string]any)["bindings"].(map[string]any)["dev"].(map[string]any)
		if binding["primarySiteRef"] != "home" {
			t.Fatalf("existing binding replaced: %v", binding)
		}
	})
}

func TestLayoutSpec(t *testing.T) {
	join := func(site string) WizardIntent {
		return WizardIntent{KitAssignment: KitAssignment{Mode: KitAssignmentJoin, KitDeploymentID: "stack-1"},
			Server: ServerIntent{Roles: []string{RoleWorker}, SiteRef: site}}
	}
	t.Run("J1 extend checks against the seed itself", func(t *testing.T) {
		seed := modernSeed()
		spec, err := LayoutSpec(seed, extendLayoutIntent("dev"))
		if err != nil || len(spec["nodes"].([]any)) != 2 {
			t.Fatalf("spec nodes = %v, err = %v", spec["nodes"], err)
		}
	})
	t.Run("J2 I1 a join onto the Cloud site places its workload there", func(t *testing.T) {
		seed := modernSeed()
		spec, err := LayoutSpec(seed, join("cloud"))
		if err != nil {
			t.Fatal(err)
		}
		if len(seed["nodes"].([]any)) != 2 {
			t.Fatal("the seed was changed")
		}
		joined := NodeSiteKinds(spec)
		var added string
		for node, kind := range joined {
			if node != "cloud-edge" && node != "home-main" && kind == "cloud" {
				added = node
			}
		}
		if added == "" {
			t.Fatalf("no joined Cloud node in %v", joined)
		}
		sites, err := LayoutWorkloadSites(spec, map[string]string{"dev": added})
		if err != nil || sites["dev"] != "cloud" {
			t.Fatalf("sites = %v, err = %v", sites, err)
		}
		// The same node the projection adds.
		projected := deepCopyValue(seed).(map[string]any)
		id, err := appendJoinNode(projected, join("cloud").Server)
		if err != nil || id != added {
			t.Fatalf("projection adds %q, layout spec %q (%v)", id, added, err)
		}
	})
	t.Run("J3 a join onto Home places nothing on the Cloud", func(t *testing.T) {
		spec, err := LayoutSpec(modernSeed(), join(""))
		if err != nil {
			t.Fatal(err)
		}
		nodes := spec["nodes"].([]any)
		added := nodes[len(nodes)-1].(map[string]any)["id"].(string)
		sites, err := LayoutWorkloadSites(spec, map[string]string{"dev": added})
		if err != nil || len(sites) != 0 {
			t.Fatalf("sites = %v, err = %v", sites, err)
		}
	})
	t.Run("J4 a join onto an undeclared site is inapplicable", func(t *testing.T) {
		if _, err := LayoutSpec(modernSeed(), join("elsewhere")); !errors.Is(err, ErrLayoutInapplicable) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("J5 R14 an extend naming an undeclared node stays inapplicable", func(t *testing.T) {
		spec, _ := LayoutSpec(modernSeed(), extendLayoutIntent("dev"))
		if _, err := LayoutWorkloadSites(spec, map[string]string{"dev": "worker-2"}); !errors.Is(err, ErrLayoutInapplicable) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestModernCloudNode(t *testing.T) {
	homeOnly := modernSeed()
	homeOnly["nodes"] = []any{map[string]any{"id": "home-main", "siteRef": "home", "roles": []any{"controller"}}}
	cases := []struct {
		name string
		spec map[string]any
		want bool
	}{
		{"M1 Modern with a Cloud node", modernSeed(), true},
		{"M2 Modern with Home only", homeOnly, false},
		{"M3 Basement", basementSeed(), false},
		{"M4 Cloud Kit", cloudKitSeed(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ModernCloudNode(tc.spec); got != tc.want {
				t.Fatalf("ModernCloudNode = %v, want %v", got, tc.want)
			}
		})
	}
}
