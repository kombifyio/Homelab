package specv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	adminConsolePolicyMigrationAPIVersion     = "stackkit.admin-console-policy-migration/v1"
	adminConsolePolicyMigrationKind           = "StackSpecAdminConsolePolicyMigration"
	adminConsolePolicyMigrationMigrated       = "migrated"
	adminConsolePolicyMigrationAlreadyCurrent = "already-current"
)

// NeedsAdminConsolePoliciesMigration reports whether a stored StackSpec v2
// contains a pre-cutover Marketplace (Coolify/Runtipi) or Dokploy route whose
// access policy still carries privilege "user".
func NeedsAdminConsolePoliciesMigration(stored map[string]any) bool {
	if len(stored) == 0 {
		return false
	}
	apiVersion, _ := stored["apiVersion"].(string)
	if !isAdmittedV2SpecAPIVersion(apiVersion) {
		return false
	}
	routes, _ := stored["routes"].(map[string]any)
	access, _ := stored["access"].(map[string]any)
	if len(routes) == 0 || len(access) == 0 {
		return false
	}
	for _, rawRoute := range routes {
		route, _ := rawRoute.(map[string]any)
		if route == nil {
			continue
		}
		moduleRef, _ := route["moduleRef"].(string)
		serviceRef, _ := route["serviceRef"].(string)
		isAdminConsole := false
		switch strings.TrimSpace(moduleRef) {
		case "stackkits-marketplace-coolify-runtime", "stackkits-marketplace-runtipi-runtime", "stackkits-dokploy-bootstrap-runtime":
			isAdminConsole = true
		}
		switch strings.TrimSpace(serviceRef) {
		case "marketplace", "dokploy":
			isAdminConsole = true
		}
		if !isAdminConsole {
			continue
		}
		policyRef, _ := route["accessPolicyRef"].(string)
		policy, _ := access[strings.TrimSpace(policyRef)].(map[string]any)
		if policy == nil {
			continue
		}
		if priv, _ := policy["privilege"].(string); strings.EqualFold(strings.TrimSpace(priv), "user") {
			return true
		}
	}
	return false
}

// AdminConsolePolicyChange mirrors one migrated Marketplace/Runtipi/Dokploy
// route access policy returned by `stackkit migrate --admin-console-policies`.
type AdminConsolePolicyChange struct {
	RouteRef          string `json:"routeRef"`
	ModuleRef         string `json:"moduleRef"`
	ServiceRef        string `json:"serviceRef"`
	PolicyRef         string `json:"policyRef"`
	PreviousPrivilege string `json:"previousPrivilege"`
	NewPrivilege      string `json:"newPrivilege"`
	ClonedPolicy      bool   `json:"clonedPolicy,omitempty"`
}

// AdminConsolePolicyMigrationResult is the validated outcome for one stored spec.
type AdminConsolePolicyMigrationResult struct {
	// Status is "migrated" or "already-current".
	Status           string
	MigratedPolicies []AdminConsolePolicyChange
	CanonicalSpec    map[string]any
}

// Migrated reports whether the stored spec changed and must be persisted.
func (r *AdminConsolePolicyMigrationResult) Migrated() bool {
	return r != nil && r.Status == adminConsolePolicyMigrationMigrated
}

type adminConsolePolicyMigrationEnvelope struct {
	APIVersion               string                     `json:"apiVersion"`
	Kind                     string                     `json:"kind"`
	Status                   string                     `json:"status"`
	Source                   json.RawMessage            `json:"source"`
	MigratedPolicies         []AdminConsolePolicyChange `json:"migratedPolicies"`
	CanonicalStackSpec       map[string]any             `json:"canonicalStackSpec"`
	CanonicalStackSpecSHA256 string                     `json:"canonicalStackSpecSHA256"`
	InPlace                  bool                       `json:"inPlace"`
	Backup                   string                     `json:"backup,omitempty"`
	NextSteps                []string                   `json:"nextSteps"`
}

// MigrateAdminConsolePolicies invokes the pinned StackKits CLI
// (`stackkit migrate --admin-console-policies`) to move pre-change Marketplace,
// Runtipi and Dokploy initial access policies from privilege "user" to "admin",
// verifies both governed outputs agree, and validates the canonical result once
// more through the same CLI.
func (v *CLIValidator) MigrateAdminConsolePolicies(ctx context.Context, stored map[string]any) (*AdminConsolePolicyMigrationResult, error) {
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return nil, fmt.Errorf("specv2: StackKits admin-console policy migration authority is not configured")
	}
	apiVersion, _ := stored["apiVersion"].(string)
	if !isAdmittedV2SpecAPIVersion(apiVersion) {
		return nil, fmt.Errorf("specv2: admin-console policy migration accepts a stored %s or %s spec only", NativeSpecAPIVersion, SpecAPIVersion)
	}
	workDir, err := os.MkdirTemp("", "specv2-admin-console-policies-")
	if err != nil {
		return nil, fmt.Errorf("specv2: create admin-console policy migration workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	const sourceName, resultName, specName = "stored-stack-spec.json", "admin-console-policy-result.json", "migrated-stack-spec-v2.json"
	if err := writeMigrationDocument(filepath.Join(workDir, sourceName), stored); err != nil {
		return nil, fmt.Errorf("specv2: write stored spec for admin-console policy migration: %w", err)
	}
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, commandErr := v.runCLI(runCtx, []string{
		"--no-log", "--chdir", workDir,
		"migrate", sourceName,
		"--admin-console-policies",
		"--format", "json",
		"--output", resultName,
		"--spec-output", specName,
	}, workDir)
	if runCtx.Err() != nil {
		return nil, fmt.Errorf("specv2: StackKits admin-console policy migration timed out after %s: %w", timeout, runCtx.Err())
	}
	if commandErr != nil {
		return nil, fmt.Errorf("specv2: StackKits admin-console policy migration failed: %w: %s", commandErr, tailText(output, validateOutputTail))
	}
	resultData, err := readBoundedMigrationFile(filepath.Join(workDir, resultName))
	if err != nil {
		return nil, fmt.Errorf("specv2: read StackKits admin-console policy migration decision: %w", err)
	}
	var envelope adminConsolePolicyMigrationEnvelope
	decoder := json.NewDecoder(bytes.NewReader(resultData))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("specv2: decode StackKits admin-console policy migration decision: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return nil, fmt.Errorf("specv2: decode StackKits admin-console policy migration decision: %w", err)
	}
	if envelope.APIVersion != adminConsolePolicyMigrationAPIVersion || envelope.Kind != adminConsolePolicyMigrationKind {
		return nil, fmt.Errorf("specv2: unsupported StackKits admin-console policy migration contract")
	}
	if envelope.Status != adminConsolePolicyMigrationMigrated && envelope.Status != adminConsolePolicyMigrationAlreadyCurrent {
		return nil, fmt.Errorf("specv2: unsupported StackKits admin-console policy migration status %q", envelope.Status)
	}
	if envelope.InPlace || envelope.Backup != "" {
		return nil, fmt.Errorf("specv2: StackKits admin-console policy migration must not rewrite its input in place")
	}
	specData, err := readBoundedMigrationFile(filepath.Join(workDir, specName))
	if err != nil {
		return nil, fmt.Errorf("specv2: read migrated StackSpec v2: %w", err)
	}
	canonical, err := decodeMigrationSpec(specData)
	if err != nil {
		return nil, fmt.Errorf("specv2: decode migrated StackSpec v2: %w", err)
	}
	envelopeJSON, _ := json.Marshal(envelope.CanonicalStackSpec)
	canonicalJSON, _ := json.Marshal(canonical)
	if !bytes.Equal(envelopeJSON, canonicalJSON) {
		return nil, fmt.Errorf("specv2: StackKits admin-console policy migration outputs disagree on the canonical spec")
	}
	if gotAPIVersion, _ := canonical["apiVersion"].(string); gotAPIVersion != apiVersion || !isAdmittedV2SpecAPIVersion(gotAPIVersion) {
		return nil, fmt.Errorf("specv2: StackKits admin-console policy migration escaped the %s contract", apiVersion)
	}
	if err := v.ValidateSpec(runCtx, canonical); err != nil {
		return nil, fmt.Errorf("specv2: validate migrated StackSpec v2: %w", err)
	}
	return &AdminConsolePolicyMigrationResult{
		Status:           envelope.Status,
		MigratedPolicies: append([]AdminConsolePolicyChange(nil), envelope.MigratedPolicies...),
		CanonicalSpec:    canonical,
	}, nil
}
