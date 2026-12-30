package specv2

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

const examplesDir = "../../docs/examples"

var projectionExampleCases = []struct {
	name       string
	intentFile string
	seedKit    string
}{
	{
		name:       "first-run-basement",
		intentFile: "wizard-first-run.intent.json",
		seedKit:    "basement-kit",
	},
	{
		name:       "expansion-join-basement",
		intentFile: "wizard-expansion-join.intent.json",
		seedKit:    "basement-kit",
	},
}

func loadExampleIntent(t *testing.T, file string) WizardIntent {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(examplesDir, file))
	if err != nil {
		t.Fatalf("read intent %s: %v", file, err)
	}
	var intent WizardIntent
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil {
		t.Fatalf("decode intent %s: %v", file, err)
	}
	return intent
}

func projectExampleCase(t *testing.T, intentFile, seedKit string) (*Projection, WizardIntent) {
	return projectExampleCaseWith(t, NewReleaseProjector(releaseGoalAuthorFixture{}), intentFile, seedKit)
}

func projectExampleCaseWith(t *testing.T, projector Projector, intentFile, seedKit string) (*Projection, WizardIntent) {
	t.Helper()
	seeds := &TemplateSeedSource{Root: filepath.Join(examplesDir, "seeds")}
	seed, err := seeds.Seed(seedKit)
	if err != nil {
		t.Fatalf("load seed %s: %v", seedKit, err)
	}
	intent := loadExampleIntent(t, intentFile)
	projection, err := projector.Project(context.Background(), seed, intent, intent.HomelabID)
	if err != nil {
		t.Fatalf("project %s: %v", intentFile, err)
	}
	return projection, intent
}

func TestProjectionExamplesPreserveStackSpecContract(t *testing.T) {
	for _, tc := range projectionExampleCases {
		t.Run(tc.name, func(t *testing.T) {
			projection, intent := projectExampleCase(t, tc.intentFile, tc.seedKit)
			if err := RequireCanonicalV2(projection.Spec); err != nil {
				t.Fatalf("projection contract: %v", err)
			}
			kit, ok := projection.Spec["kit"].(map[string]any)
			if !ok || kit["slug"] != tc.seedKit {
				t.Fatalf("projection kit = %#v", projection.Spec["kit"])
			}
			metadata, ok := projection.Spec["metadata"].(map[string]any)
			if !ok || metadata["fleetRef"] != intent.HomelabID || metadata["stackId"] != "golden-homelab" {
				t.Fatalf("projection metadata = %#v", projection.Spec["metadata"])
			}
		})
	}
}

// TestProjectionExamplesValidateWithStackKitsCLI proves the examples against the
// real acceptance authority. It runs wherever a StackKits CLI is available
// (HOMELAB_STACKKIT_CLI) and skips otherwise, so plain unit runs stay
// hermetic.
func TestProjectionExamplesValidateWithStackKitsCLI(t *testing.T) {
	binary := strings.TrimSpace(os.Getenv(StackKitCLIEnv))
	if binary == "" {
		t.Skipf("set %s to validate examples against the real CLI", StackKitCLIEnv)
	}
	manifest := strings.TrimSpace(os.Getenv(CompatibilityManifestEnv))
	if manifest == "" {
		t.Skipf("set %s to project examples with the release manifest", CompatibilityManifestEnv)
	}
	goalWorkloads, goalBindings, err := loadGoalMetadata(manifest, "")
	if err != nil {
		t.Fatalf("load release compatibility: %v", err)
	}
	validator := &CLIValidator{Binary: binary, goalWorkloads: goalWorkloads, goalBindings: goalBindings}
	projector := NewReleaseProjector(validator)
	for _, tc := range projectionExampleCases {
		t.Run(tc.name, func(t *testing.T) {
			projection, _ := projectExampleCaseWith(t, projector, tc.intentFile, tc.seedKit)
			if err := validator.ValidateSpec(context.Background(), projection.Spec); err != nil {
				t.Fatalf("pinned CLI rejected the %s projection: %v", tc.name, err)
			}
		})
	}
	t.Run("published-goal-delivery", func(t *testing.T) {
		for _, kitSlug := range []string{KitSlugBasement, KitSlugCloud, KitSlugModern} {
			t.Run(kitSlug, func(t *testing.T) {
				seed, err := (&TemplateSeedSource{Root: filepath.Join(examplesDir, "seeds")}).Seed(kitSlug)
				if err != nil {
					t.Fatalf("load release-authored seed: %v", err)
				}
				intent := foundIntent("Release Goals", "files", "photos", "vault", "smart-home")
				intent.KitAssignment.KitSlug = kitSlug
				intent.UseCaseSettings = map[string]map[string]any{"smart-home": {"instance-origin": "new"}}
				// A remote Basement without a domain keeps the kombify.me install
				// zone of foundIntent; every other kit needs the owner's domain,
				// never the seed's template address, and a given domain excludes
				// an install zone.
				if kitSlug != KitSlugBasement {
					intent.DomainBase = "release-goals.smoke.stackkit.cc"
					intent.InstallZone = ""
				}
				projection, err := projector.Project(context.Background(), seed, intent, "hl-release-goals")
				if err != nil {
					t.Fatalf("project published goals: %v", err)
				}
				if err := validator.ValidateSpec(context.Background(), projection.Spec); err != nil {
					t.Fatalf("pinned CLI rejected its published goal projection: %v", err)
				}
				workloads := projection.Spec["workloads"].(map[string]any)
				if workloads["files"].(map[string]any)["alternative"] != "cloudreve" ||
					workloads["photos"].(map[string]any)["alternative"] != "immich" ||
					workloads["vault"].(map[string]any)["alternative"] != "vaultwarden" {
					t.Fatalf("published goal workloads = %#v", workloads)
				}
				// The release ships Smart Home through the wizard adapter too.
				if len(projection.UnmappedGoals) != 0 || workloads["smart-home"] == nil {
					t.Fatalf("unmapped goals = %#v, workloads = %#v", projection.UnmappedGoals, workloads)
				}
			})
		}
	})
}

// TestWizardInstallChoicesValidateWithStackKitsCLI proves that an installing
// alternative and an installing add-on setting reach the StackSpec the pinned
// release accepts. It needs the release CLI, compatibility manifest and
// use-case catalog, and skips otherwise.
func TestWizardInstallChoicesValidateWithStackKitsCLI(t *testing.T) {
	binary := strings.TrimSpace(os.Getenv(StackKitCLIEnv))
	manifest := strings.TrimSpace(os.Getenv(CompatibilityManifestEnv))
	if binary == "" || manifest == "" || strings.TrimSpace(os.Getenv(stackkitrelease.UseCaseCatalogEnv)) == "" {
		t.Skipf("set %s, %s and %s to validate install choices", StackKitCLIEnv, CompatibilityManifestEnv, stackkitrelease.UseCaseCatalogEnv)
	}
	goalWorkloads, goalBindings, err := loadGoalMetadata(manifest, "")
	if err != nil {
		t.Fatalf("load release compatibility: %v", err)
	}
	validator := &CLIValidator{Binary: binary, goalWorkloads: goalWorkloads, goalBindings: goalBindings}

	// The native seed the image authors at build time.
	seedRoot := t.TempDir()
	seedDir := filepath.Join(seedRoot, KitSlugBasement)
	if err := os.Mkdir(seedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// As in the image: remote access is the default, so author the local
	// template with --local-only, and keep a template's placement admission
	// off this host's public address.
	author := exec.Command(binary, "--no-log", "--chdir", seedDir, "init", KitSlugBasement, "--non-interactive", "--local-only",
		"--name", "homelab-spec-template", "--owner-source=local", "--owner-email", "owner@smoke.stackkit.cc",
		"--owner-username", "owner", "--api-version", NativeSpecAPIVersion, "--catalog-defaults")
	author.Env = append(os.Environ(), "STACKKIT_NETWORK_ENV=home")
	output, err := author.CombinedOutput()
	if err != nil {
		t.Fatalf("author native seed: %v: %s", err, output)
	}
	seed, err := (&TemplateSeedSource{Root: seedRoot}).Seed(KitSlugBasement)
	if err != nil {
		t.Fatalf("read native seed: %v", err)
	}

	intent := foundIntent("Install Choices", "files")
	intent.UseCaseSettings = map[string]map[string]any{"files": {"backend": "nextcloud", "office-editing": true}}
	projection, err := NewReleaseProjector(validator).Project(context.Background(), seed, intent, "hl-install-choices")
	if err != nil {
		t.Fatalf("project install choices: %v", err)
	}
	if err := validator.ValidateSpec(context.Background(), projection.Spec); err != nil {
		t.Fatalf("pinned CLI rejected the install choices: %v", err)
	}
	workloads, _ := projection.Spec["workloads"].(map[string]any)
	modules, _ := projection.Spec["modules"].(map[string]any)
	files, _ := workloads["files"].(map[string]any)
	office, _ := workloads["files-office"].(map[string]any)
	if files["alternative"] != "nextcloud" || office["alternative"] != "euro-office" ||
		modules["stackkits-nextcloud-runtime"] == nil || modules["stackkits-euro-office-runtime"] == nil {
		t.Fatal("install choices missing from the StackSpec")
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		t.Fatal(err)
	}
	// A repin can add these capabilities independently. Exercise them as
	// soon as the released catalog declares them, with that exact CLI.
	filesCase, _ := catalog.FindUseCase("files")
	if _, ok := filesCase.FindCapability("office"); ok {
		archives := []string{"paperless-ngx"}
		if capability, found := filesCase.FindCapability("archive"); found && capability.Alternative != nil && capability.Alternative.ID == "papra" {
			archives = append(archives, "papra")
		}
		if len(archives) > 1 {
			t.Run("opencloud-papra", func(t *testing.T) {
				intent := foundIntent("Private Archive", "files")
				intent.UseCaseSettings = map[string]map[string]any{"files": {"backend": "opencloud"}}
				intent.UseCaseCapabilities = map[string]map[string]string{"files": {"archive": "papra"}}
				projection, err := NewReleaseProjector(validator).Project(context.Background(), seed, intent, "hl-opencloud-papra")
				if err != nil {
					t.Fatal(err)
				}
				workloads, _ := projection.Spec["workloads"].(map[string]any)
				for id, tool := range map[string]string{"documents": "papra", "files": "opencloud"} {
					entry, _ := workloads[id].(map[string]any)
					if entry["alternative"] != tool {
						t.Fatalf("missing release binding for %s", id)
					}
				}
				if err := validator.ValidateSpec(context.Background(), projection.Spec); err != nil {
					t.Fatal(err)
				}
			})
		}
		for _, archive := range archives {
			t.Run("files-office-"+archive, func(t *testing.T) {
				intent := foundIntent("Document Collaboration", "files")
				intent.UseCaseCapabilities = map[string]map[string]string{
					"files": {"archive": archive, "storage": "nextcloud", "office": "euro-office"},
				}
				projection, err := NewReleaseProjector(validator).Project(context.Background(), seed, intent, "hl-office-"+archive)
				if err != nil {
					t.Fatal(err)
				}
				workloads, _ := projection.Spec["workloads"].(map[string]any)
				for id, tool := range map[string]string{"documents": archive, "files": "nextcloud", "files-office": "euro-office"} {
					entry, _ := workloads[id].(map[string]any)
					if entry["alternative"] != tool {
						t.Fatalf("missing release binding for %s", id)
					}
				}
				if err := validator.ValidateSpec(context.Background(), projection.Spec); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	home, _ := catalog.FindUseCase("smart-home")
	if setting, ok := home.FindSetting("matter-server"); ok && setting.Realization == "install" {
		t.Run("home-matter", func(t *testing.T) {
			intent := foundIntent("Local Matter", "smart-home")
			intent.UseCaseSettings = map[string]map[string]any{
				"smart-home": {"instance-origin": "new", "lan-discovery": true, "matter-server": true},
			}
			projection, err := NewReleaseProjector(validator).Project(context.Background(), seed, intent, "hl-matter")
			if err != nil {
				t.Fatal(err)
			}
			workloads, _ := projection.Spec["workloads"].(map[string]any)
			entry, _ := workloads["smart-home"].(map[string]any)
			flags, _ := entry["settings"].(map[string]any)
			if flags["lan-discovery"] != true || flags["matter-server"] != true {
				t.Fatal("missing explicit local Matter selection")
			}
			if err := validator.ValidateSpec(context.Background(), projection.Spec); err != nil {
				t.Fatal(err)
			}
		})
	}
	if setting, ok := home.FindSetting("homekit-bridge-ip"); ok && setting.Realization == "install" {
		t.Run("home-homekit-bridge", func(t *testing.T) {
			intent := foundIntent("Apple Home Bridge", "smart-home")
			intent.UseCaseSettings = map[string]map[string]any{
				"smart-home": {"instance-origin": "new", "lan-discovery": true, "homekit-bridge-ip": "192.168.1.20"},
			}
			projection, err := NewReleaseProjector(validator).Project(context.Background(), seed, intent, "hl-homekit")
			if err != nil {
				t.Fatal(err)
			}
			workloads, _ := projection.Spec["workloads"].(map[string]any)
			entry, _ := workloads["smart-home"].(map[string]any)
			flags, _ := entry["settings"].(map[string]any)
			if flags["lan-discovery"] != true || flags["homekit-bridge-ip"] != "192.168.1.20" {
				t.Fatal("missing explicit Apple Home bridge selection")
			}
			if err := validator.ValidateSpec(context.Background(), projection.Spec); err != nil {
				t.Fatal(err)
			}
		})
	}
}
