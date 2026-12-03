package specv2

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func storedPreCutoverSpec() map[string]any {
	return map[string]any{
		"apiVersion": SpecAPIVersion, "kind": "StackSpec",
		"kit": map[string]any{"slug": KitSlugBasement},
		"install": map[string]any{
			"mode":     "bootstrapped",
			"platform": map[string]any{"setupPolicy": map[string]any{"platform": "automatic", "applicationDefault": "on-demand"}},
		},
	}
}

func bootstrapLevelCLI(t *testing.T, decide func(stored map[string]any) (map[string]any, map[string]any)) (*CLIValidator, *int) {
	t.Helper()
	validations := 0
	return &CLIValidator{
		Binary: "pinned-stackkit", Timeout: time.Second,
		commandRunner: func(_ context.Context, binary string, args []string, workDir string) ([]byte, error) {
			if binary != "pinned-stackkit" {
				t.Fatalf("migration escaped the pinned binary: %q", binary)
			}
			if !migrationCommand(args) {
				validations++
				return nil, nil
			}
			if !strings.Contains(strings.Join(args, " "), "--bootstrap-level") || strings.Contains(strings.Join(args, " "), "--in-place") {
				t.Fatalf("bootstrap-level migration arguments = %v", args)
			}
			raw, err := os.ReadFile(filepath.Join(workDir, "stored-stack-spec.json"))
			if err != nil {
				t.Fatal(err)
			}
			var stored map[string]any
			if err := json.Unmarshal(raw, &stored); err != nil {
				t.Fatal(err)
			}
			envelope, spec := decide(stored)
			envelope["canonicalStackSpec"] = spec
			for name, value := range map[string]any{"bootstrap-level-result.json": envelope, "migrated-stack-spec-v2.json": spec} {
				encoded, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(workDir, name), encoded, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return nil, nil
		},
	}, &validations
}

func cutoverDecision(stored map[string]any, level, source string, keepRetired bool) (map[string]any, map[string]any) {
	spec := deepCopyValue(stored).(map[string]any)
	install := spec["install"].(map[string]any)
	if !keepRetired {
		delete(install["platform"].(map[string]any)["setupPolicy"].(map[string]any), "applicationDefault")
	}
	install["bootstrapLevel"], install["bootstrapLevelSource"] = level, source
	return map[string]any{
		"apiVersion": bootstrapLevelMigrationAPIVersion, "kind": bootstrapLevelMigrationKind, "status": bootstrapLevelMigrationMigrated,
		"source": map[string]any{"ref": "stored-stack-spec.json"}, "installMode": "bootstrapped", "previousApplicationDefault": "on-demand",
		"bootstrapLevel": level, "bootstrapLevelSource": source, "canonicalStackSpecSHA256": "sha256:x", "inPlace": false, "nextSteps": []string{"stackkit generate"},
	}, spec
}

func TestBootstrapLevelMigratorReadsBackAndRevalidatesThePinnedCLIResult(t *testing.T) {
	for _, apiVersion := range []string{SpecAPIVersion, NativeSpecAPIVersion} {
		t.Run(apiVersion, func(t *testing.T) {
			stored := storedPreCutoverSpec()
			stored["apiVersion"] = apiVersion
			validator, validations := bootstrapLevelCLI(t, func(input map[string]any) (map[string]any, map[string]any) {
				return cutoverDecision(input, "identity", "upgrade_migrated", false)
			})
			var migrator SpecMigrator = validator
			result, err := migrator.MigrateBootstrapLevel(t.Context(), stored)
			if err != nil {
				t.Fatalf("MigrateBootstrapLevel(%s): %v", apiVersion, err)
			}
			install := result.CanonicalSpec["install"].(map[string]any)
			if result.CanonicalSpec["apiVersion"] != apiVersion || !result.Migrated() || result.BootstrapLevel != "identity" || install["bootstrapLevelSource"] != "upgrade_migrated" || *validations != 1 {
				t.Fatalf("result = %+v validations=%d", result, *validations)
			}
		})
	}
}

func TestBootstrapLevelMigratorRefusesUnmigratedPromotedOrLegacyResults(t *testing.T) {
	for name, decide := range map[string]func(map[string]any) (map[string]any, map[string]any){
		"retired field kept": func(stored map[string]any) (map[string]any, map[string]any) {
			return cutoverDecision(stored, "identity", "upgrade_migrated", true)
		},
		"decision disagrees": func(stored map[string]any) (map[string]any, map[string]any) {
			envelope, spec := cutoverDecision(stored, "identity", "upgrade_migrated", false)
			envelope["bootstrapLevel"] = "tailored"
			return envelope, spec
		},
		"not tagged upgrade_migrated": func(stored map[string]any) (map[string]any, map[string]any) {
			return cutoverDecision(stored, "tailored", "system_default", false)
		},
		"in-place rewrite": func(stored map[string]any) (map[string]any, map[string]any) {
			envelope, spec := cutoverDecision(stored, "identity", "upgrade_migrated", false)
			envelope["inPlace"] = true
			return envelope, spec
		},
	} {
		validator, validations := bootstrapLevelCLI(t, decide)
		if _, err := validator.MigrateBootstrapLevel(t.Context(), storedPreCutoverSpec()); err == nil || *validations != 0 {
			t.Fatalf("%s: err=%v validations=%d; want refusal before validation", name, err, *validations)
		}
	}
	bare := storedPreCutoverSpec()
	bare["install"].(map[string]any)["mode"] = "bare"
	validator, _ := bootstrapLevelCLI(t, func(stored map[string]any) (map[string]any, map[string]any) {
		return cutoverDecision(stored, "identity", "upgrade_migrated", false)
	})
	if _, err := validator.MigrateBootstrapLevel(t.Context(), bare); err == nil {
		t.Fatal("a bare spec migrated above clean must be refused")
	}
	if _, err := (&CLIValidator{}).MigrateBootstrapLevel(t.Context(), storedPreCutoverSpec()); err == nil {
		t.Fatal("an unconfigured migration authority must fail closed")
	}
}
