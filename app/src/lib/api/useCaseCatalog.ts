/**
 * StackKits use-case catalog client.
 *
 * The authority is StackKits (foundation/use_case_catalog.cue), projected onto
 * a release asset that the image pins and verifies. Homelab reads it and
 * never authors a second answer to "what is this use case built from".
 */
import {
  catalogViewsFromResponse,
  type UseCaseCatalogResponse,
  type UseCaseCatalogView,
} from "@kombiverselabs/ui/usecase";
import { fetchApi } from "./client";
import { attachOnboarding } from "#lib/wizard/useCaseOnboarding.js";

// The catalog vocabulary lives in the shared UI package, so Cloud and
// Homelab read the same release catalog the same way.
export {
  catalogViewsFromResponse,
  installsService,
  maturityLabelled,
} from "@kombiverselabs/ui/usecase";
export type {
  UseCaseComponentRole,
  UseCaseCatalogComponent,
  UseCaseMaturity,
  UseCaseComputeTierId,
  UseCaseComputeTier,
  UseCaseResources,
  UseCaseHostFloor,
  UseCaseProfileFacts,
  UseCaseModule,
  UseCaseAlternative,
  UseCaseAddOn,
  UseCaseSettingOption,
  UseCaseSettingKind,
  UseCaseSettingGroup,
  UseCaseSetting,
  UseCaseCapabilityOption,
  UseCaseCapability,
  UseCaseBundle,
  UseCaseCatalogEntry,
  UseCaseCatalogResponse,
  UseCaseCatalogView,
} from "@kombiverselabs/ui/usecase";

export interface PlatformOption {
  id: string;
  name: string;
  note?: string;
  realization: "install" | "recorded";
  pending?: string;
  activation?: "reach" | "vpn";
  workloadRef?: string;
}
export interface PlatformService {
  id: string;
  displayName: string;
  description: string;
  kits: string[];
  required: boolean;
  enabledByDefault: boolean;
  default: PlatformOption;
  alternatives: PlatformOption[];
}
/**
 * A set of use cases one person starts together. The StackKits release owns
 * every list and its order; Homelab adds only presentation and hardware advice.
 */
export interface BlueprintProfile {
  id: string;
  /** Empty exactly when `allGoals` selects every use case the release offers. */
  goals: string[];
  allGoals?: boolean;
  /** The small start, and what it leaves for later. */
  standardGoals: string[];
  expansion: string[];
  /** Every goal a person may leave for later in this profile. */
  allowedExpansion: string[];
  /** What a blueprint of this profile installs, and its optional add-ons. */
  blueprintGoals: string[];
  optionalWorkloads?: string[];
}
type CreationCatalogResponse = UseCaseCatalogResponse & {
  catalog_sha256?: string;
  /** Absent when the release declares no profiles: then none is offered. */
  blueprint_profiles?: BlueprintProfile[];
  platform_catalog?: {
    apiVersion: string;
    entries: Record<string, PlatformService>;
  } | null;
  platform_workloads?: { id: string; deliverable?: boolean }[];
};

function platformServices(data: CreationCatalogResponse): PlatformService[] {
  const catalog = data.platform_catalog;
  if (!catalog) return [];
  if (catalog.apiVersion !== "stackkits-platform-catalog/v1")
    throw new Error("Unsupported platform catalog");
  return Object.values(catalog.entries).filter((entry) => {
    const ref = entry.default.workloadRef;
    return (
      !ref ||
      data.platform_workloads?.some(
        (w) => w.id === ref && w.deliverable === true,
      )
    );
  });
}

/** The release tag a preview may name: a StackKits release tag or "latest". */
const PREVIEW_CATALOG_TAG = /^(latest|v\d+\.\d+\.\d+)$/;

/**
 * Read a release's catalog as the public preview shows it. The StackKits
 * repin renders the same response the runtime API serves into
 * static/preview-catalogs/<tag>.json, so the preview shows exactly what a
 * Wizard on that release offers.
 */
export async function loadPreviewUseCaseCatalog(tag = "latest"): Promise<{
  views: Map<string, UseCaseCatalogView>;
  platform?: PlatformService[];
  profiles?: BlueprintProfile[];
  release?: { tag: string; version: string };
}> {
  if (!PREVIEW_CATALOG_TAG.test(tag)) return { views: new Map() };
  try {
    const response = await fetch(`/preview-catalogs/${tag}.json`);
    if (!response.ok) return { views: new Map() };
    const data = (await response.json()) as CreationCatalogResponse;
    return {
      views: attachOnboarding(catalogViewsFromResponse(data), data),
      platform: platformServices(data),
      profiles: data.blueprint_profiles ?? [],
      release: data.release,
    };
  } catch {
    return { views: new Map() };
  }
}

/**
 * The pinned release's catalog as the runtime serves it.
 *
 * A catalog that could not be read, or that lists no use case at all, is a
 * failure and rejects. It must never come back as an empty Map: every use case
 * card would then read "Coming soon" because of an outage, and a homelab
 * without services could be created silently. Callers model the loading,
 * error and ready states and offer a reload. The one empty answer that is
 * not a failure is a deployment that says it ships no catalog
 * (`configured: false`).
 */
export async function loadUseCaseCatalog(): Promise<
  Map<string, UseCaseCatalogView>
> {
  return (await loadCreationCatalog()).views;
}

export async function loadCreationCatalog() {
  const res = await fetchApi<CreationCatalogResponse>(
    "/api/v1/stackkits/use-cases",
  );
  if (res.data?.configured === false)
    return {
      views: new Map<string, UseCaseCatalogView>(),
      identity: undefined,
      platform: [],
      profiles: [],
    };
  const views = attachOnboarding(catalogViewsFromResponse(res.data), res.data);
  if (views.size === 0) {
    throw new Error("The StackKits release catalog lists no use cases.");
  }
  return {
    views,
    identity: res.data?.release?.tag && res.data.catalog_sha256
      ? { release: res.data.release.tag, digest: res.data.catalog_sha256 }
      : undefined,
    platform: platformServices(res.data),
    profiles: res.data?.blueprint_profiles ?? [],
  };
}
