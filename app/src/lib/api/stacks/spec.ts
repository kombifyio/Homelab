import { parseApiErrorResponse } from "../client";
import { fetchWithSessionRenewal } from "#lib/auth/session-renewal.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  assertNotHtmlResponse,
  postYamlSpec,
  unwrapApiEnvelope,
} from "./helpers";

// ============================================================================
// Import/Export Types
// ============================================================================

/**
 * Validation error from import validation
 */
export interface ImportValidationError {
  path: string;
  code: string;
  message: string;
}

/**
 * Result of import validation
 * NOTE: StackKit detection happens AFTER import in the Unifier process,
 * not during validation preview.
 */
export interface ImportValidationResult {
  valid: boolean;
  errors?: ImportValidationError[];
  warnings?: ImportValidationError[];
}

/**
 * Result of a successful import
 */
export interface ImportResult {
  kit_deployment_id: string;
  job_id: string;
  name: string;
  state: string;
  message: string;
  source: string;
  redirect?: string;
}

/**
 * Result of export
 */
export interface ExportResult {
  content: string;
  format: "yaml" | "json";
  kit_deployment_id: string;
  exported_at: string;
}

// ============================================================================
// Stack Spec Import/Export API
// ============================================================================

/**
 * Validate a stack-spec.yaml or legacy kombination.yaml before importing.
 * @param content - The YAML or JSON content to validate
 */
export async function validateKombinationImport(
  content: string,
): Promise<ImportValidationResult> {
  return postYamlSpec<ImportValidationResult>(
    "Validate import",
    "/api/v1/stacks/import/validate",
    content,
  );
}

/**
 * Import a stack-spec.yaml or legacy kombination.yaml and create a new stack.
 * Triggers the same flow as the config wizard (animated creating page)
 * @param content - The YAML or JSON content to import
 */
export async function importKombinationSpec(
  content: string,
): Promise<ImportResult> {
  return postYamlSpec<ImportResult>("Import", "/api/v1/stacks/import", content);
}

/**
 * Export a stack configuration as stack-spec.yaml.
 * @param kitDeploymentId - The kit deployment ID to export
 * @param format - The desired format (yaml or json)
 */
export async function exportKombinationSpec(
  kitDeploymentId: string,
  format: "yaml" | "json" = "yaml",
): Promise<ExportResult> {
  const acceptHeader =
    format === "yaml" ? "application/yaml" : "application/json";

  const exportPath = `/api/v1/stacks/${encodeURIComponent(kitDeploymentId)}/export`;
  const response = await fetchWithSessionRenewal(
    () =>
      fetch(exportPath, {
        method: "GET",
        credentials: "include",
        headers: {
          Accept: acceptHeader,
        },
      }),
    {
      viaGateway: false,
      url: exportPath,
      method: "GET",
      pendingMessage: tr("sessionRenewal.pending"),
    },
  );

  if (!response.ok) {
    throw await parseApiErrorResponse(response, {
      action: "Export",
      method: "GET",
    });
  }

  // For YAML format, we get the raw content
  if (format === "yaml") {
    const content = await response.text();
    assertNotHtmlResponse(response, content, "GET");
    return {
      content,
      format: "yaml",
      kit_deployment_id: kitDeploymentId,
      exported_at: new Date().toISOString(),
    };
  }

  // For JSON, we get a structured response
  const text = await response.text();
  assertNotHtmlResponse(response, text, "GET");

  const data = unwrapApiEnvelope<{
    stack_spec?: Record<string, unknown>;
    kombination?: Record<string, unknown>;
    kit_deployment_id: string;
    exported_at?: string;
  }>(JSON.parse(text));
  const exportedSpec = data.stack_spec ?? data.kombination;
  return {
    content: JSON.stringify(exportedSpec, null, 2),
    format: "json",
    kit_deployment_id: data.kit_deployment_id,
    exported_at: data.exported_at || new Date().toISOString(),
  };
}
