import type {
  WizardRecommendationRequest,
  WizardRecommendationResult,
} from "#lib/api/unifier.js";
import {
  wizardRequestKey,
  type WizardPreviewState,
} from "#lib/wizard/WizardPreviewController.js";

// capacityfit.Assessment.storageRecommendation is optional. Homelab also
// reports measured and catalogue shortfalls as server_fit deficits.
interface StorageAssessment {
  storageRecommendation?: {
    apply_blocked: boolean;
    draft_allowed: boolean;
    reasons: string[];
    selected_target: string;
    evidence?: {
      target_refs: string[];
      free_bytes: number | null;
      required_bytes: number | null;
    }[];
  };
}

export interface StorageHold {
  reason: "checking" | "unknown" | "rental" | "space";
  draft: boolean;
  amounts?: { required: number; available: number; unit: string };
}

export function storageHold(
  request: WizardRecommendationRequest | null,
  state: WizardPreviewState,
  hardwareFitEnabled: boolean,
): StorageHold | undefined {
  if (!request) return;
  const target = request.server_fit;
  const rental = target && "provider_id" in target;
  // A package change invalidates the previous answer. Do not enable a
  // purchase during the debounce, request, or a failed managed check.
  if (
    state.phase === "idle" ||
    state.key !== wizardRequestKey(request) ||
    state.phase !== "resolved"
  ) {
    if (!rental) return;
    return {
      reason: state.phase === "degraded" ? "unknown" : "checking",
      draft: true,
    };
  }

  const result: WizardRecommendationResult &
    StorageAssessment & {
      capacity?: WizardRecommendationResult["capacity"] & StorageAssessment;
    } = state.result;
  const storage =
    result.capacity?.storageRecommendation ?? result.storageRecommendation;
  const fit = result.server_fit;
  const deficit = fit?.deficits?.find(({ code }) =>
    [
      "selection_storage",
      "storage",
      "RENTAL_STORAGE_LIMIT",
      "DATA_CAPACITY_UNSATISFIED",
    ].includes(code),
  );
  const limit = "RENTAL_STORAGE_LIMIT";
  const rentalLimit =
    storage?.reasons?.includes(limit) ||
    result.capacity?.reasons?.some(({ code }) => code === limit) ||
    deficit?.code === limit;
  if (storage?.apply_blocked || rentalLimit || deficit) {
    const evidence = storage?.evidence?.find((item) =>
      item.target_refs.includes(storage.selected_target),
    );
    const amounts =
      evidence?.free_bytes != null && evidence.required_bytes != null
        ? {
            required: evidence.required_bytes / 1e9,
            available: evidence.free_bytes / 1e9,
            unit: "GB",
          }
        : deficit?.required != null && deficit.available != null
          ? {
              required: deficit.required,
              available: deficit.available,
              unit: deficit.unit ?? "",
            }
          : undefined;
    const short =
      deficit || storage?.reasons?.includes("DATA_CAPACITY_UNSATISFIED");
    return {
      reason: rentalLimit
        ? "rental"
        : !short
          ? "unknown"
          : rental
            ? "rental"
            : "space",
      draft: storage?.draft_allowed !== false,
      amounts,
    };
  }
  // The unifier deliberately omits server_fit when the hardware feature
  // is off. An explicit storage refusal above applies in either mode.
  if (!fit && !hardwareFitEnabled) return;
  if (
    rental &&
    (!fit ||
      fit.provider_id !== target.provider_id ||
      fit.offering_id !== target.offering_id ||
      fit.status === "unknown" ||
      fit.status === "stale" ||
      fit.pending_reason === "provider_package_unavailable" ||
      fit.unknowns?.some(
        ({ code }) => code === "storage" || code === "selection_storage",
      ))
  ) {
    return { reason: "unknown", draft: true };
  }
}
