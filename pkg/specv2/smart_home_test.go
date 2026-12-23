package specv2

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

type smartHomeAuthor struct{}

func (smartHomeAuthor) AuthorGoals(context.Context, string, string, string, string, GoalSelection) (GoalAuthoring, error) {
	return GoalAuthoring{Workloads: map[string]any{"smart-home": map[string]any{"alternative": "home-assistant", "runtimeAdapterRef": "standalone-compose", "placement": map[string]any{"siteRefs": []any{"home"}}}}}, nil
}

// Core custody invariant: creation must never replace an installed workload.
func TestProjectSmartHomeSelectionPreservesOwnedInstallation(t *testing.T) {
	for _, origin := range []string{"new", "existing"} {
		seed := basementSeed()
		intent := foundIntent("smart-home-owner", "smart-home")
		intent.UseCaseSettings = map[string]map[string]any{"smart-home": {"operating-form": "haos", "instance-origin": origin}}
		projector := NewReleaseProjector(smartHomeAuthor{})
		result, err := projector.Project(context.Background(), seed, intent, "")
		if err != nil {
			t.Fatal(err)
		}
		want := "home-assistant-haos"
		if origin == "existing" {
			want = "home-assistant-existing"
		}
		if result.Spec["workloads"].(map[string]any)["smart-home"].(map[string]any)["alternative"] != want {
			t.Fatal("selection not applied")
		}
		seed["workloads"] = map[string]any{"smart-home": map[string]any{"alternative": want, "settings": map[string]any{"user": "retained"}}}
		result, err = projector.Project(context.Background(), seed, intent, "")
		if err != nil || !reflect.DeepEqual(result.Spec["workloads"], seed["workloads"]) {
			t.Fatalf("owned configuration changed: %v", err)
		}
		intent.UseCaseSettings["smart-home"]["instance-origin"] = "new"
		intent.UseCaseSettings["smart-home"]["operating-form"] = "container"
		if _, err = projector.Project(context.Background(), seed, intent, ""); err == nil {
			t.Fatal("creation replaced an owned instance")
		}
	}
	intent := foundIntent("unsupported", "smart-home")
	intent.UseCaseSettings = map[string]map[string]any{"smart-home": {"operating-form": "haos"}}
	if _, err := NewReleaseProjector(releaseGoalAuthorFixture{}).Project(context.Background(), basementSeed(), intent, ""); err == nil {
		t.Fatal("unsupported release silently accepted selection")
	}
}

func TestSmartHomeRecommendationPreservesChoiceAndExposesConstraints(t *testing.T) {
	context := SmartHomeContext{ProxmoxAvailable: true, LANReachable: true, CPU: 4, MemoryMiB: 8192, DiskGiB: 64, NeedsApps: true, NeedsRadio: true}
	if got := RecommendSmartHome(context, nil); got.OperatingForm != "haos" {
		t.Fatal("suitable appliance not recommended")
	}
	got := RecommendSmartHome(context, map[string]any{"operating-form": "container"})
	if got.OperatingForm != "container" || !slices.Contains(got.Requirements, "apps-require-haos") || !slices.Contains(got.Requirements, "identify-and-exclusively-authorize-radio") {
		t.Fatal("explicit choice or compatibility constraints lost")
	}
	context.Existing = true
	context.AutoDetected = true
	if got = RecommendSmartHome(context, nil); got.ManagementScope != "observed" || got.OperatingForm != "" || !got.AutoDetected || !slices.Contains(got.Reasons, "preserve-existing-installation") {
		t.Fatal("existing instance reinterpreted as a new installation")
	}
}

func TestProjectHomeAssistantMatterOptIn(t *testing.T) {
	container := stackkitrelease.UseCaseAlternative{ID: "home-assistant", Configuration: &stackkitrelease.UseCaseConfigurationInputs{}}
	uc := stackkitrelease.UseCase{ID: "smart-home"}
	for _, id := range []string{"lan-discovery", "matter-server"} {
		uc.Settings = append(uc.Settings, stackkitrelease.UseCaseSetting{ID: id, Kind: "toggle", Realization: "install", Default: false})
		container.Configuration.Settings = append(container.Configuration.Settings, stackkitrelease.UseCaseConfigurationSetting{Key: id, Type: "boolean"})
	}
	uc.Alternatives = []stackkitrelease.UseCaseAlternative{container}
	catalog := stackkitrelease.UseCaseCatalog{UseCases: []stackkitrelease.UseCase{uc}}
	p := NewReleaseProjector(smartHomeAuthor{})
	p.catalog = func() (stackkitrelease.UseCaseCatalog, error) { return catalog, nil }
	seed := basementSeed()
	seed["apiVersion"] = NativeSpecAPIVersion
	intent := foundIntent("matter", "smart-home")
	values := map[string]any{"matter-server": true}
	intent.UseCaseSettings = map[string]map[string]any{"smart-home": values}
	project := func() (*Projection, error) { return p.Project(context.Background(), seed, intent, "") }
	if _, err := project(); err == nil {
		t.Fatal("implicit home discovery permission")
	}
	values["lan-discovery"] = true
	result, err := project()
	if err != nil {
		t.Fatal(err)
	}
	entry := result.Spec["workloads"].(map[string]any)["smart-home"].(map[string]any)
	settings := entry["settings"].(map[string]any)
	if settings["matter-server"] != true || settings["lan-discovery"] != true {
		t.Fatal("opt-in lost")
	}
	for key, choice := range map[string]string{"operating-form": "haos", "instance-origin": "existing"} {
		values[key] = choice
		if _, err := project(); err == nil {
			t.Fatalf("container options admitted on %s", choice)
		}
		delete(values, key)
	}
	seed["workloads"] = map[string]any{"smart-home": map[string]any{"alternative": "home-assistant"}}
	if _, err := project(); err == nil {
		t.Fatal("existing installation was reconfigured during creation")
	}
	delete(seed, "workloads")
	seed["kit"] = map[string]any{"slug": KitSlugCloud}
	if _, err := project(); err == nil {
		t.Fatal("cloud installation admitted")
	}
	seed["kit"] = map[string]any{"slug": KitSlugBasement}
	catalog.UseCases[0].Alternatives[0].Configuration.Settings = catalog.UseCases[0].Alternatives[0].Configuration.Settings[:1]
	if _, err := project(); err == nil {
		t.Fatal("release without Matter input admitted")
	}
	values["matter-server"] = false
	values["lan-discovery"] = false
	result, err = project()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.Spec["workloads"].(map[string]any)["smart-home"].(map[string]any)["settings"]; ok {
		t.Fatal("disabled flags changed default container")
	}
}

func TestProjectHomeAssistantHomeKitBridgeOptIn(t *testing.T) {
	container := stackkitrelease.UseCaseAlternative{
		ID: "home-assistant",
		Configuration: &stackkitrelease.UseCaseConfigurationInputs{
			Settings: []stackkitrelease.UseCaseConfigurationSetting{
				{Key: "lan-discovery", Type: "boolean"},
				{Key: "homekit-bridge-ip", Type: "string"},
			},
		},
	}
	uc := stackkitrelease.UseCase{
		ID: "smart-home",
		Settings: []stackkitrelease.UseCaseSetting{
			{ID: "lan-discovery", Kind: "toggle", Realization: "install", Default: false},
			{ID: "homekit-bridge-ip", Kind: "text", Realization: "install", Default: ""},
		},
		Alternatives: []stackkitrelease.UseCaseAlternative{container},
	}
	catalog := stackkitrelease.UseCaseCatalog{UseCases: []stackkitrelease.UseCase{uc}}
	p := NewReleaseProjector(smartHomeAuthor{})
	p.catalog = func() (stackkitrelease.UseCaseCatalog, error) { return catalog, nil }
	seed := basementSeed()
	seed["apiVersion"] = NativeSpecAPIVersion
	intent := foundIntent("homekit", "smart-home")
	values := map[string]any{"homekit-bridge-ip": "192.168.1.20"}
	intent.UseCaseSettings = map[string]map[string]any{"smart-home": values}
	project := func() (*Projection, error) { return p.Project(context.Background(), seed, intent, "") }

	if _, err := project(); err == nil {
		t.Fatal("homekit-bridge-ip admitted without lan-discovery")
	}
	values["lan-discovery"] = true
	result, err := project()
	if err != nil {
		t.Fatal(err)
	}
	settings := result.Spec["workloads"].(map[string]any)["smart-home"].(map[string]any)["settings"].(map[string]any)
	if settings["lan-discovery"] != true || settings["homekit-bridge-ip"] != "192.168.1.20" {
		t.Fatalf("homekit-bridge-ip opt-in lost: %+v", settings)
	}

	// Non-RFC1918, public exposure, Cloud Kit, and existing installation must fail closed.
	for _, bad := range []any{"8.8.8.8", "127.0.0.1", "::ffff:192.168.1.20", " 192.168.1.20", true} {
		values["homekit-bridge-ip"] = bad
		if _, err := project(); err == nil {
			t.Fatalf("invalid homekit-bridge-ip %v admitted", bad)
		}
	}
	values["homekit-bridge-ip"] = "192.168.1.20"
	intent.Access.Publications = []ServicePublicationIntent{{ServiceID: "smart-home", Exposure: "public"}}
	if _, err := project(); err == nil {
		t.Fatal("public smart-home publication admitted homekit-bridge-ip")
	}
	intent.Access.Publications = nil
	seed["kit"] = map[string]any{"slug": KitSlugCloud}
	if _, err := project(); err == nil {
		t.Fatal("cloud kit admitted homekit-bridge-ip")
	}
	seed["kit"] = map[string]any{"slug": KitSlugBasement}

	// Blank homekit-bridge-ip + lan-discovery=false leaves default container unchanged.
	values["homekit-bridge-ip"] = ""
	values["lan-discovery"] = false
	result, err = project()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.Spec["workloads"].(map[string]any)["smart-home"].(map[string]any)["settings"]; ok {
		t.Fatal("blank homekit-bridge-ip changed default container")
	}
}
