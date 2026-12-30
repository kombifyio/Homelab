import { untrack } from "svelte";
import type {
  DetectedExistingApp,
  WizardRecommendationRequest,
} from "#lib/api/unifier.js";
import type { Worker } from "#lib/api/workers.js";
import {
  loadCreationCatalog,
  type BlueprintProfile,
  type PlatformService,
  type UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import { prunePlatformServices } from "#lib/wizard/platformServices.js";
import type { SavedSetup } from "#lib/wizard/stored-decisions.js";
import { reconcileSetupDecisions, savedSetupDisagrees } from "#lib/wizard/setup-decisions.js";
import { reconcileCreationProfiles } from "#lib/wizard/creationTemplates.js";
import { capacityRequestHost } from "#lib/wizard/capacity-view.js";
import { runUseCaseCapabilities, runUseCaseSettings } from "#lib/wizard/wizardRunRequest.js";
import type { SetupCatalogIdentity } from "#lib/wizard/setup-result.js";
import type { WizardPreviewController } from "#lib/wizard/WizardPreviewController.js";
import type { CreationContext } from "../context";
import {
  managedCreationPauses,
  type ManagedCreationScope,
} from "../creation-pause.svelte";
import {
  selectedCanonicalUseCasesFromGoals,
  type StackConfig,
  type WizardPreviewState,
} from "#lib/wizard/index.js";
import type { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
import type {
  CreationFacts,
  CreationProcess,
  CreationStepKey,
} from "../core/index";
import { availableGoalsValue, placeScopesValue } from "./steps";

// -- worker LAN reachability (used by the recommendation request) ------------

function isPrivateLanIp(raw?: string): boolean {
  let ip = (raw ?? "").trim();
  if (!ip) return false;
  if (ip.startsWith("[") && ip.endsWith("]")) ip = ip.slice(1, -1);
  const zoneIdx = ip.indexOf("%");
  if (zoneIdx !== -1) ip = ip.slice(0, zoneIdx);
  if (ip.toLowerCase().startsWith("::ffff:")) ip = ip.slice(7);
  const ipv4Parts = ip.split(".");
  if (ipv4Parts.length === 4) {
    const octets = ipv4Parts.map((part) =>
      /^\d{1,3}$/.test(part) ? Number(part) : -1,
    );
    if (octets.some((n) => n < 0 || n > 255)) return false;
    const a = octets[0] ?? -1;
    const b = octets[1] ?? -1;
    return (
      a === 10 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168)
    );
  }
  if (!ip.includes(":")) return false;
  // IPv6 ULA fc00::/7 (first hextet 0xfc00..0xfdff)
  const firstHextet = ip.split(":")[0] ?? "";
  if (!/^[0-9a-fA-F]{1,4}$/.test(firstHextet)) return false;
  const value = Number.parseInt(firstHextet, 16);
  return (value & 0xfe00) === 0xfc00;
}

function isWorkerLanReachable(worker: Worker): boolean {
  if (
    worker.source === "managed-runtime" ||
    Boolean(worker.lease_id) ||
    Boolean(worker.kit_deployment_id)
  ) {
    return false;
  }
  const rawTags = (worker.tags ?? "").trim();
  if (rawTags) {
    if (rawTags.startsWith("{")) {
      try {
        const parsed = JSON.parse(rawTags) as Record<string, unknown>;
        const explicit = parsed?.lan_reachable;
        if (explicit === false || explicit === "false") return false;
        if (explicit === true || explicit === "true") return true;
      } catch {
        // ignore non-JSON tags
      }
    } else {
      for (const token of rawTags.split(/[\s,;]+/)) {
        const normalized = token.trim().toLowerCase();
        if (normalized === "lan_reachable=false") return false;
        if (normalized === "lan_reachable=true") return true;
      }
    }
  }
  return isPrivateLanIp(worker.ip);
}

// -- the recommendation request ----------------------------------------------

export interface RecommendationRequestHost {
  readonly setupServerId: string | undefined;
  readonly process: CreationProcess;
  readonly config: StackConfig;
  readonly facts: Pick<CreationFacts, "setupConflicts" | "pendingSavedSetups">;
  readonly context: CreationContext;
  readonly workers: readonly Worker[];
  readonly catalogState: "loading" | "ready" | "error";
  readonly current: CreationStepKey;
  readonly primaryGoalQuestions: Parameters<
    typeof availableGoalsValue
  >[0]["primaryGoalQuestions"];
  readonly advancedGoalQuestions: Parameters<
    typeof availableGoalsValue
  >[0]["advancedGoalQuestions"];
  readonly useCaseCatalog: Map<
    string,
    import("#lib/api/useCaseCatalog.js").UseCaseCatalogView
  >;
}

/** The question the recommendations are asked now; null where none is asked. */
export function buildRecommendationRequest(
  params: RecommendationRequestHost,
): WizardRecommendationRequest | null {
  // An existing owner can found a new home on an enrolled server. Join
  // and extend need the real stack, which this request does not contain.
  if (params.process.run !== "found") return null;
  if (params.process.key === "place-on-server" && !params.setupServerId) return null;
  const config = params.config;
  // Only ask for capacity when the same decisions can leave the cards.
  // An old shorthand can still mean a different saved app.
  if (params.facts.pendingSavedSetups?.length || params.facts.setupConflicts?.length ||
      (params.catalogState === "loading" &&
        (config.useCaseCapabilities || config.useCaseSettings))) return null;
  const server = config.serverProvisioning;
  const goals = selectedCanonicalUseCasesFromGoals(config.goals);
  const settings = runUseCaseSettings(config, goals);
  const smartHome = settings?.["smart-home"];
  const selectedServer = params.setupServerId;
  const selectedWorker = selectedServer
    ? params.workers.find(
        (worker) =>
          worker.id === selectedServer || worker.server_id === selectedServer,
      )
    : undefined;
  const selectedServerRamMb = selectedWorker?.ram_mb;
  const ownedLanReachable = Boolean(
    selectedWorker
      ? isWorkerLanReachable(selectedWorker)
      : server.mode === "install-command" &&
          params.context.auth.lane !== "saas",
  );
  // An enrolled server may still be loading its inventory. A default
  // cloud package is never a capacity measurement for that server.
  const allowManagedOffering = params.current === "server" && !selectedServer;
  const fitEnabled = params.context.features.isEnabled("server_hardware_fit");
  return {
    smart_home_settings: smartHome,
    smart_home_context: {
      existing: smartHome?.["instance-origin"] === "existing",
      needs_radio: smartHome?.["device-passthrough"] === true,
      lan_reachable: ownedLanReachable,
      ...(server.mode === "hypervisor" && server.substrate?.advisoryInventory
        ? {
            proxmox_available: true,
            lan_reachable: false,
            cpu: server.substrate.advisoryInventory.cpu,
            memory_mib: server.substrate.advisoryInventory.memoryMiB,
            disk_gib: server.substrate.advisoryInventory.diskGiB,
          }
        : {}),
    },
    ...(selectedServer ? { existing_server_id: selectedServer } : {}),
    goals,
    ...(params.catalogState === "ready"
      ? { available_goals: availableGoalsValue(params) }
      : {}),
    use_case_settings: settings,
    use_case_capabilities: runUseCaseCapabilities(config, goals),
    services: [],
    deployment_lane:
      params.context.auth.lane === "saas" ? "saas" : "self-hosted",
    ...(server.mode === "kombify-cloud" && !selectedServer
      ? { provider_id: config.providerId }
      : {}),
    ...capacityRequestHost(config, {
      allowManagedOffering,
      selectedServerRamMb,
    }),
    ...(fitEnabled ||
    (server.mode === "kombify-cloud" &&
      params.context.auth.lane === "saas" &&
      !selectedServer)
      ? selectedServer
        ? {
            server_fit: {
              server_id: selectedServer,
              source: "guard" as const,
            },
          }
        : server.mode === "kombify-cloud" && config.runtimeOfferingId
          ? {
              server_fit: {
                provider_id: config.providerId,
                offering_id: config.runtimeOfferingId,
                source: "managed",
              },
            }
          : server.mode === "hypervisor"
            ? {
                server_fit: {
                  source: "substrate" as const,
                  ...(server.substrate?.serverId
                    ? { host: server.substrate.serverId }
                    : {}),
                  ...(server.substrate &&
                  (server.substrate.memoryMiB > 0 ||
                    server.substrate.advisoryInventory)
                    ? {
                        observed_capacity: {
                          cpu_cores:
                            server.substrate.cpu ||
                            server.substrate.advisoryInventory?.cpu ||
                            0,
                          memory_mb:
                            server.substrate.memoryMiB ||
                            server.substrate.advisoryInventory?.memoryMiB ||
                            0,
                          disk_gb:
                            server.substrate.diskGiB ||
                            server.substrate.advisoryInventory?.diskGiB ||
                            0,
                          source: "substrate",
                          usage_observed: true,
                        },
                      }
                    : {}),
                },
              }
            : server.mode === "connect-remote"
              ? {
                  server_fit: {
                    source: "ssh" as const,
                    ...(server.remote.host.trim()
                      ? { host: server.remote.host.trim() }
                      : {}),
                  },
                }
              : {
                  server_fit: {
                    source: "install-command" as const,
                  },
                }
      : {}),
    surface: "easy",
  };
}

export function followRecommendations(
  controller: WizardPreviewController,
  getRequest: () => WizardRecommendationRequest | null,
  getCatalog: () => Map<string, UseCaseCatalogView>,
): void {
  let catalog = untrack(getCatalog);
  $effect(() => {
    // A reloaded catalog can change availability even within a release.
    // Never serve a warm answer scoped to an earlier set of choices.
    const current = getCatalog();
    if (catalog !== current) {
      catalog = current;
      controller.clear();
    }
    const request = getRequest();
    if (request) controller.update(request);
    else controller.clear();
  });
}

/**
 * Observed applications discovered on the selected existing server. An
 * answer (or the one shown while a changed question loads) counts only for
 * the server it was asked about, never for the one selected now.
 */
export interface DetectedAppsValueHost {
  readonly setupServerId: string | undefined;
  readonly recommendationState: WizardPreviewState;
}

export function detectedExistingAppsValue(
  host: DetectedAppsValueHost,
  resolvedForServer: string | undefined,
): DetectedExistingApp[] {
  const selected = host.setupServerId;
  const state = host.recommendationState;
  if (!selected || resolvedForServer !== selected) return [];
  if (state.phase === "resolved") {
    return state.result.detected_existing_apps ?? [];
  }
  if (state.phase === "loading" || state.phase === "degraded") {
    return state.previous?.detected_existing_apps ?? [];
  }
  return [];
}

export interface CreationPauseHost {
  readonly creationScope: ManagedCreationScope | null;
  readonly context: CreationContext;
  readonly config: StackConfig;
  readonly nav: { readonly current: CreationStepKey };
  readonly lastStep: CreationStepKey;
  readonly facts: CreationFacts;
  readonly process: CreationProcess;
  readonly recommendationState: WizardPreviewState;
}

export function followCreationPause(host: CreationPauseHost): void {
  $effect(() => {
    const scope = host.creationScope;
    if (!scope || !host.context.auth.isAuthenticated) return;
    return untrack(() => managedCreationPauses.watch(scope));
  });
  // The chosen place stays open only while enough of its providers are ready.
  $effect(() => {
    const scopes = placeScopesValue(host);
    void JSON.stringify(scopes);
    if (!host.context.auth.isAuthenticated) return;
    return untrack(() => {
      const stop = scopes.map((scope) => managedCreationPauses.watch(scope));
      return () => stop.forEach((end) => end());
    });
  });
  $effect(() => {
    const scope = host.creationScope;
    const onLast = host.nav.current === host.lastStep;
    if (onLast && scope && host.context.auth.isAuthenticated) {
      untrack(() => void managedCreationPauses.refresh(scope));
    }
  });
}

export interface OwnerHost {
  readonly process: CreationProcess;
  readonly owner: OwnerStepState;
  readonly context: CreationContext;
  readonly config: StackConfig;
  enforceExistingOwnerReuse(): void;
}

export function followOwner(host: OwnerHost): void {
  $effect(() => {
    if (host.process.reusesOwner) return;
    host.owner.setSignedInAccount(host.context.auth.signedInAccount);
  });
  $effect(() => {
    if (!host.process.reusesOwner) return;
    const { owner, auth } = host.config;
    if (
      owner.bootstrapMode === "none" &&
      owner.source === "local" &&
      owner.username === "" &&
      owner.email === "" &&
      owner.displayName === "" &&
      owner.recoveryPassphraseHash === "" &&
      owner.recoveryMaterialRef === "" &&
      !auth.requirePassword &&
      !auth.requireMfa &&
      !auth.allowPasswordless
    )
      return;
    host.enforceExistingOwnerReuse();
  });
}

export interface CatalogHost {
  readonly context: CreationContext;
  readonly process: CreationProcess;
  catalogState: "loading" | "ready" | "error";
  reviewProfileChanges(): void;
  keepSubmittedWishes(): boolean;
  pendingSavedSetups?: CreationFacts["pendingSavedSetups"];
  readonly config: StackConfig;
  platformCatalog: PlatformService[];
  blueprintProfiles: BlueprintProfile[];
  useCaseCatalog: Map<string, UseCaseCatalogView>;
  setupCatalog?: SetupCatalogIdentity;
  readonly managedAddressAvailable: boolean;
}

export function loadCatalog(
  host: CatalogHost,
  getCatalogAttempt: () => number,
): void {
  let saved: SavedSetup | null | undefined;
  let previousConfig: StackConfig | undefined;
  let previousCatalog: Map<string, UseCaseCatalogView> | undefined;
  $effect(() => {
    if (host.catalogState === "ready" && host.config.platformServices) {
      prunePlatformServices(
        host.config,
        host.platformCatalog,
        host.managedAddressAvailable,
      );
    }
  });
  // Only a catalog that was read says which profiles exist: a draft keeps its
  // choices while the catalog loads or fails.
  $effect(() => {
    if (host.catalogState !== "ready") return;
    const pending = untrack(() => host.pendingSavedSetups?.find((item) => !item.fromDraft));
    // Do not consume a refusal until we actually read the saved choices.
    if (pending && !saved) return;
    const keep = pending?.reserved || untrack(() => host.keepSubmittedWishes());
    const config = host.config;
    const catalog = host.useCaseCatalog;
    // A previously deselected goal may become active again after restore.
    void selectedCanonicalUseCasesFromGoals(config.goals);
    untrack(() => {
      if (!keep) {
        const restoring = config !== previousConfig || catalog !== previousCatalog;
        const held = reconcileSetupDecisions(config, catalog, saved, restoring);
        host.pendingSavedSetups = held.map((goal) => ({ goal, reserved: false, fromDraft: true }));
        previousConfig = config;
        previousCatalog = catalog;
      } else if (pending && saved && !savedSetupDisagrees(config, catalog, saved, pending.goal)) {
        host.pendingSavedSetups = undefined;
      }
    });
    if (reconcileCreationProfiles(config, host.blueprintProfiles, keep))
      untrack(() => host.reviewProfileChanges());
  });
  $effect(() => {
    void getCatalogAttempt();
    let cancelled = false;
    host.catalogState = "loading";
    // A missing optional read only blocks a concrete server conflict or a
    // draft shorthand that could otherwise overwrite a saved application.
    const previous = (host.context.auth.isAuthenticated || untrack(() => host.pendingSavedSetups?.length)) &&
        !host.process.inactive.goals
      ? host.context.homelabAccess().then((facts) => facts.setup).catch(() => null)
      : undefined;
    Promise.all([loadCreationCatalog(), previous]).then(
      ([catalog, setup]) => {
        if (cancelled) return;
        saved = setup;
        host.useCaseCatalog = catalog.views;
        host.setupCatalog = catalog.identity;
        host.platformCatalog = catalog.platform;
        host.blueprintProfiles = catalog.profiles ?? [];
        host.catalogState = "ready";
      },
      () => {
        if (!cancelled) host.catalogState = "error";
      },
    );
    return () => {
      cancelled = true;
    };
  });
}

export function recommendedStackKitValue(
  state: WizardPreviewState,
): string | undefined {
  const result =
    state.phase === "resolved"
      ? state.result
      : state.phase === "loading" || state.phase === "degraded"
        ? state.previous
        : undefined;
  return (
    result?.recommendations.find((item) => item.recommended) ??
    result?.recommendations[0]
  )?.stackkit;
}

export function followWorkers(
  listWorkers: () => Promise<Worker[]>,
  setWorkers: (workers: Worker[]) => void,
): void {
  $effect(() => {
    void listWorkers()
      .then((workers) => {
        setWorkers(workers);
      })
      .catch(() => {
        setWorkers([]);
      });
  });
}
