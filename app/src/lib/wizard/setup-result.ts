import {
  acceleratorFromGpu,
  type SetupHardwareHints,
} from "@kombiverselabs/ui/usecase";
import type {
  SetupPreview,
  WizardRecommendationRequest,
  WizardRecommendationResult,
} from "#lib/api/unifier.js";
import type { Worker } from "#lib/api/workers.js";
import {
  wizardRequestKey,
  type WizardPreviewState,
} from "./WizardPreviewController.js";

export interface SetupCatalogIdentity {
  release: string;
  digest: string;
}

export interface SetupEvidence {
  state: "waiting" | "unavailable" | "current";
  target: "none" | "cloud" | "existing" | "own";
  server:
    | "none"
    | "checking"
    | "unknown"
    | "blocked"
    | "tight"
    | "projected"
    | "observed";
  preview?: SetupPreview;
  /** Catalog refusals still apply if a different check was unavailable. */
  decisions?: readonly string[];
  /** Goals whose proposed apps omit an observed installation on this server. */
  changingApps?: readonly string[];
}

function targetOf(
  request: WizardRecommendationRequest | null,
): SetupEvidence["target"] {
  if (request?.existing_server_id) return "existing";
  const fit = request?.server_fit;
  if (fit && "server_id" in fit && fit.server_id) return "existing";
  if (request?.runtime_offering_id || (fit && "provider_id" in fit))
    return "cloud";
  if (
    request?.server_capacity ||
    (fit &&
      ((fit.source === "ssh" && fit.host) ||
        (fit.source === "substrate" && (fit.host || fit.observed_capacity))))
  )
    return "own";
  return "none";
}

function serverCheck(
  request: WizardRecommendationRequest,
  result: WizardRecommendationResult,
  target: SetupEvidence["target"],
  ready: boolean,
): SetupEvidence["server"] {
  const fit = result.server_fit;
  const choice = request.server_fit;
  const existing =
    request.existing_server_id ||
    (choice && "server_id" in choice && choice.server_id);
  const offering =
    request.runtime_offering_id ||
    (choice && "offering_id" in choice && choice.offering_id);
  const provider =
    request.provider_id ||
    (choice && "provider_id" in choice && choice.provider_id);
  if (
    (existing && fit?.server_id && existing !== fit.server_id) ||
    (offering && fit?.offering_id && offering !== fit.offering_id) ||
    (provider && fit?.provider_id && provider !== fit.provider_id)
  )
    return "unknown";
  if (fit?.status === "does_not_fit" || fit?.refusal_class) return "blocked";
  if (fit?.status === "tight" || result.capacity?.status === "warning")
    return "tight";
  if (target === "none") return "none";
  if (!ready || fit?.status !== "fits" || fit.pending_reason) return "unknown";
  if (
    (existing && fit.server_id !== existing) ||
    (target === "cloud" &&
      (!provider ||
        !offering ||
        fit.provider_id !== provider ||
        fit.offering_id !== offering))
  )
    return "unknown";
  if (
    target !== "cloud" &&
    fit.evidence === "observed" &&
    fit.capacity_origin === "observed_inventory"
  )
    return "observed";
  return target === "cloud" &&
    fit.evidence === "projected" &&
    fit.capacity_origin === "catalog_sku"
    ? "projected"
    : "unknown";
}

/**
 * A current server observation and a release's app selection are independent.
 * Never revive a previous answer while the next selection is in flight.
 * No draft, server identifiers or settings are copied into presentation state.
 */
export function setupEvidence(
  request: WizardRecommendationRequest | null,
  state: WizardPreviewState,
  catalog: SetupCatalogIdentity | undefined,
  ready: boolean,
  hasConnectedServer = false,
): SetupEvidence {
  const target = hasConnectedServer ? "existing" : targetOf(request);
  const unavailable: SetupEvidence = {
    state: "unavailable",
    target,
    server: target === "none" ? "none" : "unknown",
  };
  if (!request) return unavailable;
  if (
    state.phase === "idle" ||
    state.key !== wizardRequestKey(request) ||
    state.phase === "loading"
  )
    return {
      state: "waiting",
      target,
      server: target === "none" ? "none" : "checking",
    };
  if (state.phase !== "resolved") return unavailable;
  const preview = state.result.setup_preview;
  const sameCatalog = Boolean(
    catalog?.release &&
    /^[a-f0-9]{64}$/.test(catalog.digest) &&
    preview?.release === catalog.release &&
    preview.catalog_sha256 === catalog.digest &&
    preview.goals,
  );
  const matched = state.result.status === "ready" && sameCatalog;
  // A refusal still matters when application selection is unavailable.
  // Only a current, fully matched answer may report a successful fit.
  const server = serverCheck(request, state.result, target, ready && matched);
  if (!matched) {
    // The catalog validates the draft independently of the hardware
    // assessment. Surface only refusals, never apps or a previous answer.
    const decisions =
      sameCatalog && preview
        ? Object.keys(preview.goals).filter(
            (id) =>
              request.goals.includes(id) &&
              preview.goals[id]?.status === "decision",
          )
        : undefined;
    return { ...unavailable, server, decisions };
  }
  // An existing home alone does not imply a migration. Compare only
  // current first-class observations with this release's matched plan.
  const changingApps = new Set<string>();
  const selected = request.existing_server_id;
  if (
    selected &&
    preview &&
    Array.isArray(state.result.detected_existing_apps)
  ) {
    for (const app of state.result.detected_existing_apps) {
      const goal = app.use_case_slug;
      if (
        !goal ||
        !request.goals.includes(goal) ||
        !app.app_id ||
        app.spectrum_tier !== "first_class" ||
        app.source?.state !== "current" ||
        app.source.server_id !== selected
      )
        continue;
      const plan = preview.goals[goal];
      if (
        plan?.status === "planned" &&
        Array.isArray(plan.applications) &&
        plan.applications.length &&
        !plan.applications.includes(app.app_id)
      ) {
        changingApps.add(goal);
      }
    }
  }
  return {
    state: "current",
    ...(changingApps.size ? { changingApps: [...changingApps] } : {}),
    target,
    server,
    preview,
  };
}

/** Hardware can suggest an answer. Only the server check can assess it. */
export function setupHardware(
  workers: readonly Worker[],
  selected: string | undefined,
): SetupHardwareHints {
  const best = workers
    .filter(
      (worker) =>
        worker.approved &&
        (!selected || worker.id === selected || worker.server_id === selected),
    )
    .sort(
      (a, b) =>
        Number(Boolean(acceleratorFromGpu(b.gpu))) -
          Number(Boolean(acceleratorFromGpu(a.gpu))) ||
        (b.ram_mb ?? 0) - (a.ram_mb ?? 0),
    )[0];
  return best
    ? {
        gpu: acceleratorFromGpu(best.gpu) ? best.gpu : undefined,
        ramMb: best.ram_mb || undefined,
        server: best.hostname || undefined,
      }
    : {};
}
