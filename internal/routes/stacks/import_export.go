// Package stacks provides import/export handlers for kombifyHomelab configurations.
// This file handles exporting StackKits stack-spec.yaml payloads and importing
// StackKits stack-spec.yaml or legacy kombination.yaml configuration files.
package stacks

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kombifyio/homelab/internal/routes/auth"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/artifactdelivery"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const (
	importExportKitDeploymentIDKey  = "kit_deployment_id"
	importExportLegacyStackIDKey    = "stack_id"
	importValidationErrorCodeKey    = "code"
	importValidationErrorPathKey    = "path"
	importValidationErrorMessageKey = "message"
	maxImportBodyBytes              = specv2.MaxCandidateSpecBytes
)

func RegisterImportExportRuntimeRoutes(r *httpx.Router, runtime auth.RuntimeStore, orch *orchestrator.Orchestrator, mode config.DeploymentMode, featureChecker managedRuntimeFeatureChecker) {
	stores := currentControlPlaneStores()
	h := importExportRouteHandlers{
		create: crudRouteHandlers{
			authRuntime:     runtime,
			orch:            orch,
			deploymentMode:  mode,
			runtimeFeatures: featureChecker,
			stackStore:      stores.Stacks,
			homelabStore:    stores.Homelabs,
			jobStore:        stores.Jobs,
			walletStore:     stores.Wallet,
			activityStore:   stores.Activity,
			serverStore:     stores.Servers,
			kombifyWallet:   currentKombifyWallet(),
		},
	}

	// GET /api/v1/stacks/{id}/export - Export stack configuration as stack-spec.yaml.
	// Returns the user's configuration in YAML format for editing or version control.
	r.GET("/api/v1/stacks/{id}/export", h.exportStack)

	// POST /api/v1/stacks/import - Import stack-spec.yaml or legacy kombination.yaml and create a new stack.
	// This triggers the same flow as the config wizard (animated creating page).
	r.POST("/api/v1/stacks/import", h.importStack)

	// POST /api/v1/stacks/import/validate - Validate stack-spec.yaml or legacy kombination.yaml without importing.
	// Useful for previewing what would happen before committing.
	r.POST("/api/v1/stacks/import/validate", h.validateImport)
}

type importExportRouteHandlers struct {
	create             crudRouteHandlers
	candidateValidator specv2.CandidateValidator
}

type stackExport struct {
	ID        string
	UpdatedAt string
	Spec      map[string]interface{}
}

func (h importExportRouteHandlers) exportStack(e *httpx.Event) error {
	if err := artifactdelivery.RequireAllowed(e); err != nil {
		return err
	}
	if h.create.stackStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack export authority is temporarily unavailable", map[string]any{
				detailsKeyReasonCode: "stack_export_authority_unavailable",
				detailsKeyRetryable:  true,
			})
	}
	stack, err := h.create.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	stack, err = h.create.ensureStoredStackSpecBootstrapLevel(e.Request.Context(), stack)
	if err != nil {
		return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Stored StackSpec migration failed", map[string]any{"cause": err.Error()})
	}
	return h.writeStackExport(e, stackExport{
		ID: stack.ID, UpdatedAt: formatAPITime(stack.UpdatedAt),
		Spec: buildStoreStackSpecExport(stack),
	})
}

func (h importExportRouteHandlers) writeStackExport(e *httpx.Event, export stackExport) error {
	acceptHeader := e.Request.Header.Get("Accept")
	if acceptHeader == "application/yaml" || acceptHeader == "text/yaml" {
		return h.exportStackYAML(e, export)
	}

	return httpx.Success(e, http.StatusOK, map[string]any{
		"stack_spec":                   export.Spec,
		"kombination":                  export.Spec, // legacy response alias for older UI/API clients
		"format":                       "json",
		importExportKitDeploymentIDKey: export.ID,
		"exported_at":                  export.UpdatedAt,
	})
}

func (h importExportRouteHandlers) exportStackYAML(e *httpx.Event, export stackExport) error {
	if err := artifactdelivery.RequireAllowed(e); err != nil {
		return err
	}
	yamlBytes, err := marshalToYAML(export.Spec)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to generate YAML", nil)
	}
	e.Response.Header().Set("Content-Type", "application/yaml")
	e.Response.Header().Set("Content-Disposition", "attachment; filename=\"stack-spec.yaml\"")
	return e.Blob(http.StatusOK, "application/yaml", yamlBytes)
}

func (h importExportRouteHandlers) importStack(e *httpx.Event) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.stacks.import")
	if tenantErr != nil {
		return tenantErr
	}

	body, bodyErr := readNonEmptyImportBody(e)
	if bodyErr != nil {
		return bodyErr
	}

	document, inventory, bound := importCandidateDocuments(body)
	req, msg := importCreateStackRequestFromBody(document, e.Request.Header.Get("Content-Type"))
	if msg != "" {
		if bound || claimsNativeImportDocument(document) {
			result, err := h.validateNativeImport(e, document, inventory)
			if err != nil {
				return err
			}
			if !result.Valid {
				return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "StackKits rejected the import candidate", result)
			}
		}
		return httpx.BadRequest(e, msg)
	}
	if rejected, entitlementErr := h.create.rejectUnauthorizedManagedRuntimePreValidate(e, ownerID, req); rejected || entitlementErr != nil {
		return entitlementErr
	}
	var nativeSpec map[string]any
	var validation *specv2.CandidateValidation
	var importInventorySHA256 string
	if bound || isNativeImport(req.StackSpec) {
		result, err := h.validateNativeImport(e, document, inventory)
		if err != nil {
			return err
		}
		if !result.Valid {
			return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "StackKits rejected the import candidate", result)
		}
		nativeSpec = req.StackSpec
		// Keep integer precision when copying the accepted JSON into the handoff.
		decoder := json.NewDecoder(bytes.NewReader(document))
		decoder.UseNumber()
		var exactJSON map[string]any
		if err := decoder.Decode(&exactJSON); err == nil {
			nativeSpec = exactJSON
		}
		validation = &result
		if len(bytes.TrimSpace(inventory)) != 0 {
			importInventorySHA256 = specv2.ImportInventoryDigest(inventory)
		}
		metadata, _ := mapFromAny(nativeSpec["metadata"])
		req.Name = fieldString(metadata, "name")
		// Homelab's own policy checks still see the full input. Keep the
		// validated candidate separate from the mutable create request.
		req.StackSpec = cloneMapForMutation(nativeSpec)
	}
	normalized, msg := normalizeCreateStackRequest(req)
	if msg != "" {
		return httpx.BadRequest(e, msg)
	}
	normalized.StackSpecV2 = nativeSpec
	normalized.importValidation = validation
	normalized.importInventorySHA256 = importInventorySHA256
	if importInventorySHA256 != "" {
		normalized.importInventory = string(inventory)
	}
	if requestsModernHomelab(normalized) {
		return refuseModernOutsideWizard(e)
	}
	if laneMsg := validateDeploymentLane(normalized, h.create.deploymentMode); laneMsg != "" {
		return httpx.BadRequest(e, laneMsg)
	}
	if rejected, entitlementErr := h.create.rejectUnauthorizedManagedRuntime(e, ownerID, normalized); rejected || entitlementErr != nil {
		return entitlementErr
	}
	normalized, denial := resolveCreateOwnerBootstrap(normalized, h.create.ownerBootstrapContextForCreate(e, ownerID, normalized))
	if denial != nil {
		return denial.write(e)
	}
	if nativeSpec != nil {
		kit, _ := mapFromAny(nativeSpec["kit"])
		// The job receives the exact native projection through stack_spec_v2.
		// Its legacy transport fields stay outside the CUE-owned document.
		normalized.UserConfig = map[string]any{"stackkit": fieldString(kit, "slug")}
		normalized.UserConfigRaw = ""
		normalized.UserConfigFormat = ""
	}
	return h.create.createNormalizedStack(e, ownerID, tenantID, normalized)
}

func (h importExportRouteHandlers) validateImport(e *httpx.Event) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}

	body, bodyErr := readNonEmptyImportBody(e)
	if bodyErr != nil {
		return bodyErr
	}

	document, inventory, bound := importCandidateDocuments(body)
	spec, validationErr := parseImportValidationSpec(document, e.Request.Header.Get("Content-Type"))
	if validationErr != nil {
		if bound || claimsNativeImportDocument(document) {
			validation, err := h.validateNativeImport(e, document, inventory)
			if err != nil {
				return err
			}
			return httpx.Success(e, http.StatusOK, validation)
		}
		return httpx.Success(e, http.StatusOK, validationErr)
	}

	if bound || isNativeImport(spec) {
		validation, err := h.validateNativeImport(e, document, inventory)
		if err != nil {
			return err
		}
		if validation.Valid {
			validation.Warnings = h.previewHomelabImportWarnings(e, ownerID, spec)
		}
		return httpx.Success(e, http.StatusOK, validation)
	}
	return httpx.Success(e, http.StatusOK, ValidateKombinationSpec(spec))
}

func claimsNativeImportDocument(document []byte) bool {
	return bytes.Contains(document, []byte("stackkit/v2")) ||
		bytes.Contains(document, []byte("kind: StackSpec")) ||
		bytes.Contains(document, []byte(`"kind":"StackSpec"`))
}

// previewHomelabImportWarnings surfaces Homelab-specific creation policies
// (reserved platform names, wizard-only Modern Homelab founding, and duplicate
// StackKit instance IDs) read-only during preview without mutating StackKits
// candidate validity or creating any records.
func (h importExportRouteHandlers) previewHomelabImportWarnings(e *httpx.Event, ownerID string, spec map[string]any) []specv2.CandidateIssue {
	var warnings []specv2.CandidateIssue
	metadata, _ := mapFromAny(spec["metadata"])
	if name := fieldString(metadata, "name"); name != "" && isReservedCreateStackName(name) {
		warnings = append(warnings, specv2.CandidateIssue{
			Code:    "reserved_stack_name",
			Path:    "metadata.name",
			Message: "Homelab Runtime is the platform name. Choose a Homelab name that is not homelab, homelab-*, kombify-homelab, or kombifyhomelab.",
		})
	}
	if requestsModernHomelab(normalizedCreateStackRequest{UserConfig: spec}) {
		warnings = append(warnings, specv2.CandidateIssue{
			Code:    "modern_homelab_wizard_run_required",
			Path:    "kit.slug",
			Message: "Modern Homelab is founded through the creation wizard run, which binds a home server and a cloud server.",
		})
	}
	if instanceID := specv2.StackKitInstanceID(spec); instanceID != "" && h.create.stackStore != nil {
		if tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.stacks.import"); tenantErr == nil {
			if existing, err := h.create.stackStore.ListStacksByTenant(e.Request.Context(), tenantID); err == nil {
				for _, stack := range existing {
					if stack.StackKitInstanceID == instanceID && stack.Status != "deleted" {
						warnings = append(warnings, specv2.CandidateIssue{
							Code:    "stackkit_instance_conflict",
							Path:    "metadata.stackId",
							Message: "StackKit instance identity already exists in this homelab.",
						})
						break
					}
				}
			}
		}
	}
	return warnings
}

// The standalone YAML/JSON import still carries just StackSpec. A bound
// import can also supply the exact observed Inventory as a JSON sibling.
func importCandidateDocuments(body []byte) (spec, inventory []byte, bound bool) {
	var request struct {
		StackSpec json.RawMessage `json:"stack_spec"`
		Inventory json.RawMessage `json:"inventory"`
	}
	if json.Unmarshal(body, &request) == nil && len(request.StackSpec) > 0 {
		return request.StackSpec, request.Inventory, true
	}
	return body, nil, false
}

func readNonEmptyImportBody(e *httpx.Event) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(e.Request.Body, maxImportBodyBytes+1))
	if err != nil {
		return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Failed to read request body", nil)
	}
	if len(body) > maxImportBodyBytes {
		return nil, httpx.Reject(e, http.StatusRequestEntityTooLarge, ksapi.ErrCodeBadRequest,
			"Import request body exceeds size limit", map[string]any{
				detailsKeyReasonCode: "import_body_too_large", detailsKeyRetryable: false, "max_bytes": maxImportBodyBytes,
			})
	}
	if len(body) == 0 {
		return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Empty request body", nil)
	}
	return body, nil
}

func parseImportValidationSpec(body []byte, contentType string) (map[string]interface{}, map[string]any) {
	if strings.Contains(contentType, "yaml") || strings.Contains(contentType, "text/plain") {
		parsed, err := ParseYAMLOrJSON(body)
		if err != nil {
			return nil, map[string]any{
				"valid":  false,
				"errors": []map[string]string{{importValidationErrorPathKey: "", importValidationErrorCodeKey: "YAML_PARSE_ERROR", importValidationErrorMessageKey: err.Error()}},
			}
		}
		return parsed, nil
	}

	var spec map[string]interface{}
	if err := json.Unmarshal(body, &spec); err != nil {
		parsed, yamlErr := ParseYAMLOrJSON(body)
		if yamlErr != nil {
			return nil, map[string]any{
				"valid":  false,
				"errors": []map[string]string{{importValidationErrorPathKey: "", importValidationErrorCodeKey: "PARSE_ERROR", importValidationErrorMessageKey: err.Error()}},
			}
		}
		return parsed, nil
	}
	return spec, nil
}

func importCreateStackRequestFromBody(body []byte, contentType string) (createStackRequest, string) {
	var spec map[string]interface{}
	var rawYAML string

	if strings.Contains(contentType, "yaml") || strings.Contains(contentType, "text/plain") {
		rawYAML = string(body)
		parsed, err := ParseYAMLOrJSON(body)
		if err != nil {
			return createStackRequest{}, "Invalid YAML: " + err.Error()
		}
		spec = parsed
	} else if err := json.Unmarshal(body, &spec); err != nil {
		parsed, yamlErr := ParseYAMLOrJSON(body)
		if yamlErr != nil {
			return createStackRequest{}, "Invalid JSON or YAML: " + err.Error()
		}
		spec = parsed
		rawYAML = string(body)
	}

	name := "homelab"
	if n, ok := spec["name"].(string); ok && strings.TrimSpace(n) != "" {
		name = n
	}
	req := createStackRequest{
		Name:      name,
		Mode:      stackModeTechie,
		StackSpec: spec,
	}
	if rawYAML != "" {
		req.UserConfigRaw = rawYAML
		req.UserConfigFormat = "yaml"
	}
	return req, ""
}

// buildStoreStackSpecExport exports the durable control-plane authority. A
// native-v2 wizard run owns an already CLI-validated StackSpec under
// config_json.stack_spec_v2, so exporting the legacy user_config sibling would
// silently discard its nodes, workloads, placement, and StackKits identity.
func buildStoreStackSpecExport(stack *controlplane.Stack) map[string]interface{} {
	if stack == nil {
		return map[string]interface{}{}
	}
	if spec, ok := stackSpecMapFromValue(stack.Config[stackConfigKeySpecV2]); ok {
		return cloneMapForMutation(spec)
	}

	export := map[string]interface{}{}
	if userConfig, ok := stackSpecMapFromValue(stack.Config["user_config"]); ok {
		export = cloneMapForMutation(userConfig)
	}
	return finalizeStackSpecExport(export, stack.Name, stack.ID)
}

func finalizeStackSpecExport(export map[string]interface{}, name, kitDeploymentID string) map[string]interface{} {
	if _, hasName := export["name"]; !hasName {
		export["name"] = name
	}
	// Legacy Homelab KombinationSpec exports still carry version. StackKits
	// StackSpec does not, so preserve that canonical document byte-shape.
	if _, hasVersion := export["version"]; !hasVersion && !isStackKitsStackSpec(export) {
		export["version"] = "1.0"
	}
	if isStackKitsStackSpec(export) {
		return export
	}
	if _, hasMeta := export["metadata"]; !hasMeta {
		export["metadata"] = make(map[string]interface{})
	}
	if meta, ok := export["metadata"].(map[string]interface{}); ok {
		meta["exported_from"] = "homelab"
		meta[importExportLegacyStackIDKey] = kitDeploymentID
	}
	return export
}

func isStackKitsStackSpec(spec map[string]interface{}) bool {
	if apiVersion, _ := spec["apiVersion"].(string); strings.HasPrefix(strings.TrimSpace(apiVersion), "stackkit/") {
		return true
	}
	if stackkit, ok := spec["stackkit"].(string); ok && strings.TrimSpace(stackkit) != "" {
		return true
	}
	if metadata, ok := mapFromAny(spec["metadata"]); ok {
		if format, ok := metadata["spec_format"].(string); ok && strings.TrimSpace(format) == "stack-spec" {
			return true
		}
	}
	return false
}

// marshalToYAML converts a map to YAML format.
func marshalToYAML(data map[string]interface{}) ([]byte, error) {
	yamlBytes, err := yaml.Marshal(data)
	if err != nil {
		return nil, err
	}

	header := []byte("# kombify-Homelab Stack Spec Export\n# Exported from kombify-Homelab UI\n# Edit this file and re-import to update your configuration\n---\n")
	return append(header, yamlBytes...), nil
}
