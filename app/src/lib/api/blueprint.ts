import type {
  BlueprintBinding,
  BlueprintGalleryEntry,
  BlueprintGalleryTrust,
  BlueprintPublicationNotice,
  BlueprintReport,
} from "#lib/api/blueprintReport.js";
import type { BlueprintProfile } from "#lib/api/useCaseCatalog.js";
import type { WorkloadBootstrapLevel } from "#lib/wizard/types.js";
import { ApiRequestError, fetchApi } from "./client";

export type BlueprintTarget =
  | { stack_id: string; server_id?: never }
  | { server_id: string; stack_id?: never };

export type BlueprintSource =
  | { file: File; publicationDigest?: string }
  | {
      profile: {
        id: string;
        setupLevel: WorkloadBootstrapLevel;
        with: string[];
      };
      publicationDigest?: string;
    };

export interface BlueprintGalleryView {
  available: boolean;
  reason?: string;
  cli_version?: string;
  trust?: BlueprintGalleryTrust;
  entries: BlueprintGalleryEntry[];
  affected_home?: BlueprintPublicationNotice;
  warning?: string;
  profiles: BlueprintProfile[];
}

export interface BlueprintForkPayload {
  source: BlueprintSource;
  publisher: string;
  id: string;
  version: string;
  license: string;
  forkOf?: string;
}

export interface BlueprintForkResult {
  publication: Record<string, unknown>;
  blueprint: Record<string, unknown>;
}

export class InvalidBlueprintFile extends Error {}
export class BlueprintRefused extends Error {}

async function readBlueprint(file: File): Promise<string> {
  if (file.size === 0 || file.size > 256 * 1024)
    throw new InvalidBlueprintFile();
  try {
    const raw = new TextDecoder("utf-8", {
      fatal: true,
      ignoreBOM: false,
    }).decode(await file.arrayBuffer());
    const value: unknown = JSON.parse(raw);
    if (
      !value ||
      typeof value !== "object" ||
      Array.isArray(value) ||
      !("kind" in value) ||
      value.kind !== "StackBlueprint" ||
      !("apiVersion" in value) ||
      value.apiVersion !== "stackkit.blueprint/v1"
    )
      throw new InvalidBlueprintFile();
    // Send the original JSON value. Reserializing a parsed file would discard
    // duplicate keys before the pinned CLI can refuse an ambiguous document.
    return raw;
  } catch {
    throw new InvalidBlueprintFile();
  }
}

export async function fetchBlueprintGallery(
  signal?: AbortSignal,
): Promise<BlueprintGalleryView> {
  const response = await fetchApi<BlueprintGalleryView>(
    "/api/v1/unifier/layout/blueprints/gallery",
    { method: "GET", signal, timeoutMs: 30_000 },
  );
  const data = response.data;
  if (!data || typeof data.available !== "boolean") {
    return {
      available: false,
      reason: "gallery_unavailable",
      entries: [],
      profiles: [],
    };
  }
  return {
    ...data,
    entries: Array.isArray(data.entries) ? data.entries : [],
    profiles: Array.isArray(data.profiles) ? data.profiles : [],
  };
}

export async function previewBlueprint(
  target: BlueprintTarget,
  source: BlueprintSource,
  binding: BlueprintBinding | undefined,
  signal: AbortSignal,
): Promise<BlueprintReport> {
  const local = {
    ...target,
    ...(binding ? { binding } : {}),
    ...(source.publicationDigest
      ? { publication_digest: source.publicationDigest }
      : {}),
  };
  const body =
    "file" in source
      ? JSON.stringify(local).slice(0, -1) +
        ',"blueprint":' +
        (await readBlueprint(source.file)) +
        "}"
      : JSON.stringify({ ...local, profile: source.profile });
  signal.throwIfAborted();
  const response = await fetchApi<BlueprintReport>(
    "/api/v1/unifier/layout/blueprints/preview",
    { method: "POST", body, signal, timeoutMs: 125_000 },
  ).catch((error: unknown) => {
    const details =
      error instanceof ApiRequestError ? error.details : undefined;
    if (details && typeof details === "object" && "reason_code" in details) {
      if ("file" in source && details.reason_code === "blueprint_input_invalid")
        throw new InvalidBlueprintFile();
      if (details.reason_code === "blueprint_evaluation_failed")
        throw new BlueprintRefused();
    }
    throw error;
  });
  const report = response.data;
  if (
    !report ||
    report.apiVersion !== "stackkit.blueprint-preview/v1" ||
    !["ready", "decisions-needed", "cannot-deploy"].includes(report.status) ||
    !report.binding ||
    (report.choices !== null && !Array.isArray(report.choices)) ||
    (report.status === "ready" && !report.approval?.digest)
  )
    throw new Error("Invalid configuration preview");
  return report;
}

export async function forkBlueprint(
  payload: BlueprintForkPayload,
  signal?: AbortSignal,
): Promise<BlueprintForkResult> {
  const meta = {
    publisher: payload.publisher.trim(),
    id: payload.id.trim(),
    version: payload.version.trim(),
    license: payload.license.trim(),
    ...(payload.forkOf ? { fork_of: payload.forkOf.trim() } : {}),
  };
  const body =
    "file" in payload.source
      ? JSON.stringify(meta).slice(0, -1) +
        ',"blueprint":' +
        (await readBlueprint(payload.source.file)) +
        "}"
      : JSON.stringify({ ...meta, profile: payload.source.profile });
  signal?.throwIfAborted();
  const response = await fetchApi<BlueprintForkResult>(
    "/api/v1/unifier/layout/blueprints/fork",
    { method: "POST", body, signal, timeoutMs: 60_000 },
  ).catch((error: unknown) => {
    const details =
      error instanceof ApiRequestError ? error.details : undefined;
    if (details && typeof details === "object" && "reason_code" in details) {
      if (
        "file" in payload.source &&
        details.reason_code === "blueprint_input_invalid"
      )
        throw new InvalidBlueprintFile();
      if (details.reason_code === "blueprint_evaluation_failed")
        throw new BlueprintRefused();
    }
    throw error;
  });
  if (!response.data?.publication || !response.data?.blueprint) {
    throw new Error("Invalid fork preparation result");
  }
  return response.data;
}
