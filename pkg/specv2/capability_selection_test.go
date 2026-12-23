package specv2

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

func releaseTool(id string) stackkitrelease.UseCaseAlternative {
	return stackkitrelease.UseCaseAlternative{ID: id, Modules: []stackkitrelease.UseCaseModule{{ID: "stackkits-" + id + "-runtime"}}}
}

func releaseCapability(id, workload, alternative string) stackkitrelease.UseCaseCapability {
	return stackkitrelease.UseCaseCapability{ID: id, Default: stackkitrelease.UseCaseCapabilityOption{
		ID: alternative, Realization: "install", WorkloadRef: workload, AlternativeRef: alternative,
	}}
}

type capabilityDocumentAuthor struct {
	document map[string]any
}

func (a capabilityDocumentAuthor) AuthorGoals(_ context.Context, kit, _, _, version string, selection GoalSelection) (GoalAuthoring, error) {
	v := CLIValidator{goalWorkloads: map[string]string{"files": "files"}, goalBindings: map[string]workloadModuleBinding{
		"files": {AlternativeRef: "cloudreve", ModuleRef: "stackkits-cloudreve-runtime"},
	}}
	mapped, unmapped, ids := selectGoalWorkloads(selection.Goals, v.goalWorkloads)
	_, _, bindings, err := v.installChoices(version, mapped, ids, selection)
	if err != nil {
		return GoalAuthoring{}, err
	}
	raw, err := json.Marshal(a.document)
	if err != nil {
		return GoalAuthoring{}, err
	}
	return goalAuthoringFromDocument(raw, kit, mapped, unmapped, ids, bindings, selection.capabilityBindings)
}

func TestProjectDocumentsCapabilityBindings(t *testing.T) {
	storage := releaseCapability("storage", "files", "cloudreve")
	storage.Required = true
	storage.EnabledByDefault = true
	storage.Alternative = &stackkitrelease.UseCaseCapabilityOption{ID: "nextcloud", Realization: "install", WorkloadRef: "files", AlternativeRef: "nextcloud"}
	catalog := stackkitrelease.UseCaseCatalog{UseCases: []stackkitrelease.UseCase{
		{ID: "files", DefaultAlternative: "cloudreve", Alternatives: []stackkitrelease.UseCaseAlternative{releaseTool("cloudreve"), releaseTool("nextcloud")},
			Capabilities: []stackkitrelease.UseCaseCapability{storage, releaseCapability("office", "files-office", "euro-office"), releaseCapability("archive", "documents", "paperless-ngx")},
			AddOns: []stackkitrelease.UseCaseAddOn{
				{ID: "documents", DefaultAlternative: "paperless-ngx", Alternatives: []stackkitrelease.UseCaseAlternative{releaseTool("paperless-ngx")}},
				{ID: "files-office", DefaultAlternative: "euro-office", Alternatives: []stackkitrelease.UseCaseAlternative{releaseTool("euro-office")}},
			},
		},
	}}
	intent := foundIntent("files", "files")
	intent.UseCaseCapabilities = map[string]map[string]string{"files": {"storage": "nextcloud", "office": "euro-office", "archive": "paperless-ngx"}}
	seed := basementSeed()
	seed["apiVersion"] = NativeSpecAPIVersion
	workloads := map[string]any{}
	modules := map[string]any{}
	for id, tool := range map[string]string{"documents": "paperless-ngx", "files": "nextcloud", "files-office": "euro-office", "unrelated": "unselected"} {
		workloads[id] = map[string]any{"alternative": tool}
		modules["stackkits-"+tool+"-runtime"] = map[string]any{"computeProfile": "standard"}
	}
	author := capabilityDocumentAuthor{map[string]any{"apiVersion": NativeSpecAPIVersion, "kind": "StackSpec", "kit": seed["kit"],
		"workloads": workloads, "modules": modules,
		"routes": map[string]any{"office": map[string]any{"moduleRef": "stackkits-euro-office-runtime", "serviceRef": "files-office", "accessPolicyRef": "office-private"}},
		"access": map[string]any{"office-private": map[string]any{"authentication": "human+device"}},
	}}
	p := NewReleaseProjector(author)
	p.catalog = func() (stackkitrelease.UseCaseCatalog, error) { return catalog, nil }
	project := func() (*Projection, error) { return p.Project(context.Background(), seed, intent, "") }
	result, err := project()
	if err != nil {
		t.Fatal(err)
	}
	got := result.Spec["workloads"].(map[string]any)
	profiles := result.Spec["modules"].(map[string]any)
	if len(got) != 3 || got["files"] == nil || got["files-office"] == nil || got["documents"] == nil || len(profiles) != 3 ||
		profiles["stackkits-nextcloud-runtime"] == nil || profiles["stackkits-euro-office-runtime"] == nil ||
		result.Spec["routes"].(map[string]any)["office"] == nil || result.Spec["access"].(map[string]any)["office-private"] == nil {
		t.Fatal("document stack lost its release bindings or included an unrelated workload")
	}
	seed["workloads"] = map[string]any{"files": map[string]any{"alternative": "cloudreve"}}
	if _, err := project(); err == nil {
		t.Fatal("existing Cloudreve storage was silently superseded")
	}
	delete(seed, "workloads")
	workloads["files"] = map[string]any{"alternative": "cloudreve"}
	if _, err := project(); err == nil {
		t.Fatal("accepted a different storage provider")
	}
	workloads["files"] = map[string]any{"alternative": "nextcloud"}
	delete(workloads, "files-office")
	if _, err := project(); err == nil {
		t.Fatal("omitted office companion was accepted")
	}
	intent.UseCaseCapabilities["files"]["office"] = "off"
	if _, err := project(); err != nil {
		t.Fatalf("explicitly disabled office must not require a companion: %v", err)
	}
}

func TestProjectDocumentsExplicitSelections(t *testing.T) {
	storage := releaseCapability("storage", "files", "cloudreve")
	storage.Required, storage.EnabledByDefault = true, true
	storage.Alternative = &stackkitrelease.UseCaseCapabilityOption{ID: "nextcloud", Realization: "install", WorkloadRef: "files", AlternativeRef: "nextcloud"}
	archive := releaseCapability("archive", "documents", "paperless-ngx")
	archive.Alternative = &stackkitrelease.UseCaseCapabilityOption{ID: "papra", Realization: "install", WorkloadRef: "documents", AlternativeRef: "papra"}
	uc := stackkitrelease.UseCase{ID: "files", DefaultAlternative: "cloudreve", Capabilities: []stackkitrelease.UseCaseCapability{storage, archive, releaseCapability("office", "files-office", "euro-office")},
		Settings: []stackkitrelease.UseCaseSetting{
			{ID: "paperless", Kind: "toggle", Realization: "install", WorkloadRef: "documents", Default: false},
			{ID: "office-editing", Kind: "toggle", Realization: "install", WorkloadRef: "files-office", Default: false},
		},
		AddOns: []stackkitrelease.UseCaseAddOn{
			{ID: "documents", DefaultAlternative: "paperless-ngx", Alternatives: []stackkitrelease.UseCaseAlternative{releaseTool("paperless-ngx"), releaseTool("papra")}},
			{ID: "files-office", DefaultAlternative: "euro-office", Alternatives: []stackkitrelease.UseCaseAlternative{releaseTool("euro-office")}},
		},
	}
	for _, id := range []string{"cloudreve", "nextcloud", "opencloud"} {
		uc.Alternatives = append(uc.Alternatives, releaseTool(id))
		if id != uc.DefaultAlternative {
			uc.Components = append(uc.Components, stackkitrelease.UseCaseComponent{ID: id, Role: "alternative", Realization: "install"})
		}
	}
	catalog := stackkitrelease.UseCaseCatalog{UseCases: []stackkitrelease.UseCase{uc}}
	t.Run("deselected files", func(t *testing.T) {
		intent := foundIntent("photos", "photos")
		intent.UseCaseSettings = map[string]map[string]any{"files": {"backend": "nextcloud", "paperless": true}}
		intent.UseCaseCapabilities = map[string]map[string]string{"files": {"archive": "papra"}, "retired": {"unknown": "invalid"}}
		selected, err := goalSelectionFromIntent(intent, catalog)
		if err != nil || len(selected.capabilityBindings)+len(selected.Capabilities)+len(selected.AddOns)+len(selected.Alternatives) != 0 {
			t.Fatalf("deselected goal influenced installation: %+v, %v", selected, err)
		}
	})
	choose := func(settings map[string]any, caps map[string]string) (GoalSelection, error) {
		intent := foundIntent("files", "files")
		intent.UseCaseSettings = map[string]map[string]any{"files": settings}
		intent.UseCaseCapabilities = map[string]map[string]string{"files": caps}
		return goalSelectionFromIntent(intent, catalog)
	}
	if _, err := choose(nil, map[string]string{"z": "unknown", "a": "unknown"}); err == nil || !strings.Contains(err.Error(), "files.a") {
		t.Fatalf("expected the first invalid capability in sorted order, got %v", err)
	}
	for _, backend := range []string{"nextcloud", "opencloud"} {
		selected, err := choose(map[string]any{"backend": backend}, map[string]string{"archive": "papra"})
		if err != nil || len(selected.capabilityBindings) != 2 || selected.capabilityBindings[0].modules[backend] == "" || selected.capabilityBindings[1].modules["papra"] == "" || len(selected.AddOns) != 0 {
			t.Fatalf("lost explicit %s with Papra: %+v, %v", backend, selected, err)
		}
	}
	for _, tc := range []struct {
		setting            string
		value              any
		capability, choice string
	}{
		{"backend", "cloudreve", "storage", "nextcloud"},
		{"backend", "opencloud", "storage", "nextcloud"},
		{"paperless", true, "archive", "papra"},
		{"paperless", true, "archive", "off"},
		{"paperless", false, "archive", "paperless-ngx"},
		{"office-editing", true, "office", "off"},
		{"office-editing", false, "office", "euro-office"},
	} {
		if _, err := choose(map[string]any{tc.setting: tc.value}, map[string]string{tc.capability: tc.choice}); err == nil {
			t.Fatalf("accepted conflicting selections %+v", tc)
		}
	}
	selected, err := choose(map[string]any{"paperless": true}, map[string]string{"archive": "paperless-ngx"})
	if err != nil || len(selected.AddOns) != 0 || len(selected.capabilityBindings) != 2 {
		t.Fatalf("matching selections were not consolidated: %+v, %v", selected, err)
	}
}
