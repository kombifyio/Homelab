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
